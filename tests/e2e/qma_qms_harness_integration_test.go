//go:build integration

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	qmshttp "github.com/odyssey-erp/odyssey-erp/internal/qms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// The TestQMAQMS* suites drive the QMS HTTP routes in process for the
// quality/maintenance audit fixes (.plans/quality-maintenance-audit-fixes.md).
// The harness logs in as any fixture-company user (the admin by default, or
// another user through as(userID) for the separation-of-duties tests), keeps
// one session per user, and offers a second company whose rows are inserted
// directly by SQL so cross-company reads and writes can be asserted.
//
// The foreign inserters touch only the columns of the schema at 000137;
// later migrations add columns with defaults or NULLs, so they stay valid.

// qmaQMSPerms grants every seeded qms.* permission to the listed users.
type qmaQMSPerms struct{ users map[int64]bool }

func (p qmaQMSPerms) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	if !p.users[userID] {
		return nil, nil
	}
	var perms []string
	for _, spec := range shared.CMMSQMSDocumentsPermissions {
		if strings.HasPrefix(spec.Name, "qms.") {
			perms = append(perms, spec.Name)
		}
	}
	return perms, nil
}

// qmaForeign is the second company created on first use.
type qmaForeign struct {
	CompanyID  int64
	BranchID   int64
	UserID     int64
	CustomerID int64
	SupplierID int64
}

type qmaUserKey struct{}

type qmaQMSHarness struct {
	t        *testing.T
	pool     *pgxpool.Pool
	f        rc11Fixture
	router   http.Handler
	svc      *qms.Service
	csrf     *shared.CSRFManager
	sessions *shared.SessionManager
	sess     map[int64]*shared.Session
	foreign  *qmaForeign
	seq      int
	// ncrActor records the user who detected/created each NCR the harness
	// created, so a test can pick the other user as approver or verifier.
	ncrActor map[int64]int64
}

// qmaQMSClient sends requests as one user of the fixture company.
type qmaQMSClient struct {
	h      *qmaQMSHarness
	userID int64
}

// newQMAQMSHarness mounts the QMS handler under /qms behind the session and
// CSRF checks the app router applies (form field or X-CSRF-Token header),
// with the fixture company active for every session.
func newQMAQMSHarness(t *testing.T, p *pgxpool.Pool, f rc11Fixture) *qmaQMSHarness {
	t.Helper()
	templates, err := view.NewEngine()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(rc11LogWriter{t}, nil))
	csrf := shared.NewCSRFManager("qma-secret")

	h := &qmaQMSHarness{
		t: t, pool: p, f: f, csrf: csrf,
		sessions: shared.NewSessionManager(nil, "odyssey_session", "qma-secret", time.Hour, false),
		sess:     map[int64]*shared.Session{},
		ncrActor: map[int64]int64{},
	}
	h.svc = qms.NewService(qms.NewRepository(p))
	perms := qmaQMSPerms{users: map[int64]bool{f.AdminID: true, f.OtherUserID: true}}
	handler := qmshttp.NewHandler(logger, h.svc, templates, csrf, rbac.Middleware{Service: perms, Logger: logger}, p, outbox.NewRepository(p))

	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(middleware.RealIP)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			userID, _ := req.Context().Value(qmaUserKey{}).(int64)
			next.ServeHTTP(w, req.WithContext(shared.ContextWithSession(req.Context(), h.session(userID))))
		})
	})
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.Method == http.MethodGet || req.Method == http.MethodHead {
				next.ServeHTTP(w, req)
				return
			}
			token := req.PostFormValue(shared.CSRFFormField)
			if token == "" {
				token = req.Header.Get("X-CSRF-Token")
			}
			if err := csrf.VerifyToken(req.Context(), shared.SessionFromContext(req.Context()), token); err != nil {
				http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, req)
		})
	})
	r.Route("/qms", handler.MountRoutes)
	h.router = r
	return h
}

// session returns the session of userID with the fixture company active,
// creating it on first use.
func (h *qmaQMSHarness) session(userID int64) *shared.Session {
	h.t.Helper()
	if s, ok := h.sess[userID]; ok {
		return s
	}
	s, err := h.sessions.Load(context.Background(), httptest.NewRequest(http.MethodGet, "/", nil))
	require.NoError(h.t, err)
	s.SetUser(strconv.FormatInt(userID, 10))
	s.Set("company_id", strconv.FormatInt(h.f.CompanyID, 10))
	h.sess[userID] = s
	return s
}

// as returns a client acting as userID (same company, same qms.* grants when
// the user belongs to the fixture company).
func (h *qmaQMSHarness) as(userID int64) qmaQMSClient { return qmaQMSClient{h: h, userID: userID} }

// secondUser is the fixture's other user of the same company.
func (h *qmaQMSHarness) secondUser() int64 { return h.f.OtherUserID }

// otherUser returns the fixture user that did not act as userID.
func (h *qmaQMSHarness) otherUser(userID int64) int64 {
	if userID == h.f.AdminID {
		return h.f.OtherUserID
	}
	return h.f.AdminID
}

func (h *qmaQMSHarness) admin() qmaQMSClient { return h.as(h.f.AdminID) }

func (h *qmaQMSHarness) get(path string) rc11Result { return h.admin().get(path) }
func (h *qmaQMSHarness) postForm(path string, values url.Values) rc11Result {
	return h.admin().postForm(path, values)
}
func (h *qmaQMSHarness) postJSON(path string, body any) rc11Result {
	return h.admin().postJSON(path, body)
}

func (c qmaQMSClient) do(req *http.Request) rc11Result {
	c.h.t.Helper()
	req = req.WithContext(context.WithValue(req.Context(), qmaUserKey{}, c.userID))
	rec := httptest.NewRecorder()
	c.h.router.ServeHTTP(rec, req)
	res := rc11Result{status: rec.Code, location: rec.Header().Get("Location"), body: rec.Body.Bytes(), header: rec.Header()}
	if rec.Code == http.StatusSeeOther {
		res.flash = c.h.session(c.userID).PopFlash()
	}
	return res
}

func (c qmaQMSClient) token() string {
	c.h.t.Helper()
	tok, err := c.h.csrf.EnsureToken(context.Background(), c.h.session(c.userID))
	require.NoError(c.h.t, err)
	return tok
}

func (c qmaQMSClient) get(path string) rc11Result {
	return c.do(httptest.NewRequest(http.MethodGet, path, nil))
}

// postForm sends a form with this user's CSRF token added.
func (c qmaQMSClient) postForm(path string, values url.Values) rc11Result {
	c.h.t.Helper()
	if values == nil {
		values = url.Values{}
	}
	values.Set(shared.CSRFFormField, c.token())
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return c.do(req)
}

// postJSON sends body as JSON with the CSRF token in X-CSRF-Token.
func (c qmaQMSClient) postJSON(path string, body any) rc11Result {
	c.h.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(c.h.t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", c.token())
	return c.do(req)
}

func (h *qmaQMSHarness) count(sql string, args ...any) int {
	h.t.Helper()
	var n int
	require.NoError(h.t, h.pool.QueryRow(context.Background(), sql, args...).Scan(&n), sql)
	return n
}

func (h *qmaQMSHarness) str(sql string, args ...any) string {
	h.t.Helper()
	var s string
	require.NoError(h.t, h.pool.QueryRow(context.Background(), sql, args...).Scan(&s), sql)
	return s
}

func (h *qmaQMSHarness) id(sql string, args ...any) int64 {
	h.t.Helper()
	var id int64
	require.NoError(h.t, h.pool.QueryRow(context.Background(), sql, args...).Scan(&id), sql)
	return id
}

// uniq returns a per-harness unique token for numbers and names.
func (h *qmaQMSHarness) uniq(prefix string) string {
	h.seq++
	return fmt.Sprintf("%s-%s-%d", prefix, h.f.Suffix, h.seq)
}

func (h *qmaQMSHarness) requireFlash(res rc11Result, kind string) {
	h.t.Helper()
	require.Equal(h.t, http.StatusSeeOther, res.status)
	require.NotNil(h.t, res.flash, "no flash on %s", res.location)
	require.Equal(h.t, kind, res.flash.Kind, "flash: %s", res.flash.Message)
}

// redirectID parses the id from a "<prefix><id>" success redirect.
func (h *qmaQMSHarness) redirectID(res rc11Result, prefix string) int64 {
	h.t.Helper()
	require.Equal(h.t, http.StatusSeeOther, res.status, "body %s", res.body)
	id, err := strconv.ParseInt(strings.TrimPrefix(res.location, prefix), 10, 64)
	require.NoError(h.t, err, "redirect %q flash %+v", res.location, res.flash)
	return id
}

// jsonID decodes the ID field of a 201 JSON response.
func (h *qmaQMSHarness) jsonID(res rc11Result) int64 {
	h.t.Helper()
	require.Equal(h.t, http.StatusCreated, res.status, "body %s", res.body)
	var out struct{ ID int64 }
	require.NoError(h.t, json.Unmarshal(res.body, &out))
	require.Positive(h.t, out.ID)
	return out.ID
}

// ---------------------------------------------------------------------------
// Own-company creators (through the HTTP routes where one exists).
// ---------------------------------------------------------------------------

// createNCR posts the NCR form as the admin.
func (h *qmaQMSHarness) createNCR(title string) int64 { return h.createNCRAs(h.f.AdminID, title) }

// createNCRAs posts the NCR form as userID, who becomes detected_by and
// created_by; ncrActor remembers it.
func (h *qmaQMSHarness) createNCRAs(userID int64, title string) int64 {
	h.t.Helper()
	res := h.as(userID).postForm("/qms/ncrs", url.Values{
		"title": {title}, "description": {"qma ncr"}, "source_type": {"INTERNAL"},
		"category": {"MATERIAL"}, "severity": {"MAJOR"},
	})
	id := h.redirectID(res, "/qms/ncrs/")
	h.ncrActor[id] = userID
	return id
}

func (h *qmaQMSHarness) createCAPA(title string) int64 { return h.createCAPAAs(h.f.AdminID, title) }

// createCAPAAs posts the CAPA form as userID, who becomes owner and creator.
func (h *qmaQMSHarness) createCAPAAs(userID int64, title string) int64 {
	h.t.Helper()
	res := h.as(userID).postForm("/qms/capas", url.Values{
		"title": {title}, "description": {"qma capa"}, "source_type": {"INTERNAL"}, "priority": {"MEDIUM"},
	})
	return h.redirectID(res, "/qms/capas/")
}

func (h *qmaQMSHarness) createAudit(title string) int64 {
	h.t.Helper()
	res := h.postForm("/qms/audits", url.Values{
		"title": {title}, "audit_type": {"INTERNAL"}, "standard": {"ISO9001"}, "scope": {"qma"},
	})
	return h.redirectID(res, "/qms/audits/")
}

// createSupplierQuality records the fixture supplier.
func (h *qmaQMSHarness) createSupplierQuality() int64 {
	h.t.Helper()
	res := h.postForm("/qms/supplier-quality", url.Values{
		"supplier_id": {strconv.FormatInt(h.f.SupplierID, 10)}, "status": {"APPROVED"},
		"quality_rating": {"90"}, "risk_level": {"LOW"}, "notes": {"qma"},
	})
	return h.redirectID(res, "/qms/supplier-quality/")
}

// createInspection inserts an own-company inspection by SQL. POST
// /qms/inspections cannot be used yet: InsertQMSInspection (sql/queries/qms.sql)
// omits the NOT NULL updated_by column, so every create through the route,
// the service or the outbox fails with SQLSTATE 23502. Switch this helper to
// the route once that is fixed.
func (h *qmaQMSHarness) createInspection() int64 {
	h.t.Helper()
	return h.id(`INSERT INTO qms_inspections(company_id,name,description,reference_module,reference_id,created_by,updated_by)
		VALUES($1,$2,'qma','PRODUCT',$3,$4,$4) RETURNING id`, h.f.CompanyID, h.uniq("QMA-INSP"), h.f.ProductID, h.f.AdminID)
}

// createComplaint inserts an own-company complaint for the fixture customer
// by SQL. QMS mounts no complaint create route, and qms.Service.CreateComplaint
// cannot be used yet: InsertCustomerComplaint (sql/queries/qms.sql) omits the
// NOT NULL updated_by column (SQLSTATE 23502). Switch to the service once that
// is fixed.
func (h *qmaQMSHarness) createComplaint() int64 {
	h.t.Helper()
	return h.id(`INSERT INTO customer_complaints(company_id,complaint_number,customer_id,title,description,created_by,updated_by)
		VALUES($1,$2,$3,$4,'qma',$5,$5) RETURNING id`,
		h.f.CompanyID, h.uniq("CC"), h.f.CustomerID, h.uniq("QMA complaint"), h.f.AdminID)
}

func (h *qmaQMSHarness) createSPCChart() int64 {
	h.t.Helper()
	return h.jsonID(h.postJSON("/qms/spc/charts", map[string]any{
		"Name": h.uniq("QMA SPC"), "Characteristic": "diameter",
		"UCL": 10.5, "LCL": 9.5, "UWL": 10.3, "LWL": 9.7, "TargetValue": 10, "SampleIntervalMin": 30,
	}))
}

// createATE goes through the service: QMS mounts no ATE registration route.
func (h *qmaQMSHarness) createATE() int64 {
	h.t.Helper()
	ate, err := h.svc.RegisterATEIntegration(context.Background(), qms.ATEIntegration{
		CompanyID: h.f.CompanyID, EquipmentName: h.uniq("QMA ATE"), IPAddress: "127.0.0.1", Protocol: "REST",
	})
	require.NoError(h.t, err)
	return ate.ID
}

func (h *qmaQMSHarness) createLabSample() int64 {
	h.t.Helper()
	return h.jsonID(h.postJSON("/qms/lims/samples", map[string]any{
		"SampleNumber": h.uniq("QMA-LS"), "SourceType": "INCOMING_MATERIAL", "SourceID": h.f.ProductID,
		"Priority": "ROUTINE", "AssignedLab": "QC", "CollectedBy": h.f.AdminID,
	}))
}

// ---------------------------------------------------------------------------
// Foreign company and its rows (direct SQL).
// ---------------------------------------------------------------------------

// foreignCompany returns a second company with one user (created on first
// use, o2c_fixture_integration_test.go pattern) plus a customer and supplier.
// The foreign user has no qms grants in this harness.
func (h *qmaQMSHarness) foreignCompany() (companyID, userID int64) {
	h.t.Helper()
	if h.foreign == nil {
		s := h.f.Suffix
		fc := &qmaForeign{}
		fc.CompanyID = h.id(`INSERT INTO companies(code,name,base_currency) VALUES($1,'QMA QMS other','IDR') RETURNING id`, "QMACO-"+s)
		fc.BranchID = h.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'QMA other branch') RETURNING id`, fc.CompanyID, "QMABR-"+s)
		fc.UserID = h.id(`INSERT INTO users(email,password_hash) VALUES($1,'integration') RETURNING id`, "qma-other-"+s+"@example.test")
		fc.CustomerID = h.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,'QMA other customer',$2,$3) RETURNING id`, "QMAC-"+s, fc.CompanyID, fc.UserID)
		fc.SupplierID = h.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,'QMA other supplier',$2) RETURNING id`, "QMAS-"+s, fc.CompanyID)
		h.foreign = fc
	}
	return h.foreign.CompanyID, h.foreign.UserID
}

func (h *qmaQMSHarness) foreignNCR() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO ncrs(company_id,number,title,detected_by,created_by) VALUES($1,$2,'QMA foreign NCR',$3,$3) RETURNING id`,
		co, h.uniq("NCR-F"), user)
}

func (h *qmaQMSHarness) foreignCAPA() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO capas(company_id,number,title,owner_id,created_by) VALUES($1,$2,'QMA foreign CAPA',$3,$3) RETURNING id`,
		co, h.uniq("CAPA-F"), user)
}

func (h *qmaQMSHarness) foreignAudit() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO audits(company_id,number,title,lead_auditor_id,created_by) VALUES($1,$2,'QMA foreign audit',$3,$3) RETURNING id`,
		co, h.uniq("AUD-F"), user)
}

func (h *qmaQMSHarness) foreignSupplierQuality() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO supplier_quality(company_id,supplier_id,created_by) VALUES($1,$2,$3) RETURNING id`,
		co, h.foreign.SupplierID, user)
}

func (h *qmaQMSHarness) foreignInspection() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO qms_inspections(company_id,name,created_by,updated_by) VALUES($1,$2,$3,$3) RETURNING id`,
		co, h.uniq("QMA foreign inspection"), user)
}

func (h *qmaQMSHarness) foreignComplaint() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO customer_complaints(company_id,complaint_number,customer_id,title,description,created_by,updated_by)
		VALUES($1,$2,$3,'QMA foreign complaint','qma',$4,$4) RETURNING id`,
		co, h.uniq("CC-F"), h.foreign.CustomerID, user)
}

func (h *qmaQMSHarness) foreignSPCChart() int64 {
	h.t.Helper()
	co, _ := h.foreignCompany()
	return h.id(`INSERT INTO qms_spc_charts(company_id,name,characteristic,ucl,lcl,uwl,lwl,target_value,sample_interval_min)
		VALUES($1,$2,'diameter',10.5,9.5,10.3,9.7,10,30) RETURNING id`, co, h.uniq("QMA foreign SPC"))
}

func (h *qmaQMSHarness) foreignATE() int64 {
	h.t.Helper()
	co, _ := h.foreignCompany()
	return h.id(`INSERT INTO qms_ate_integrations(company_id,equipment_name,ip_address,protocol,status)
		VALUES($1,$2,'127.0.0.1','REST','ONLINE') RETURNING id`, co, h.uniq("QMA foreign ATE"))
}

func (h *qmaQMSHarness) foreignLabSample() int64 {
	h.t.Helper()
	co, user := h.foreignCompany()
	return h.id(`INSERT INTO qms_lab_samples(company_id,sample_number,source_type,source_id,status,priority,assigned_lab,collected_by,collected_at)
		VALUES($1,$2,'INCOMING_MATERIAL',1,'LOGGED','ROUTINE','QC',$3,NOW()) RETURNING id`, co, h.uniq("LS-F"), user)
}

func TestQMAQMSHarnessSmoke(t *testing.T) {
	p, f := newRC11Fixture(t)
	h := newQMAQMSHarness(t, p, f)

	title := "QMA smoke NCR " + f.Suffix
	id := h.createNCR(title)
	require.Equal(t, f.AdminID, h.ncrActor[id])
	require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM ncrs WHERE id=$1 AND company_id=$2 AND detected_by=$3 AND created_by=$3`, id, f.CompanyID, f.AdminID))

	page := h.get(fmt.Sprintf("/qms/ncrs/%d", id))
	require.Equal(t, http.StatusOK, page.status)
	require.Contains(t, string(page.body), title)

	// The second user of the same company reads it with its own session.
	require.Equal(t, http.StatusOK, h.as(h.secondUser()).get(fmt.Sprintf("/qms/ncrs/%d", id)).status)
	second := h.createNCRAs(h.secondUser(), "QMA smoke NCR second "+f.Suffix)
	require.Equal(t, f.AdminID, h.otherUser(h.ncrActor[second]))

	// Every creator and foreign inserter works against the current schema.
	own := map[string]struct {
		id    int64
		table string
	}{
		"capa":             {h.createCAPA("QMA smoke CAPA " + f.Suffix), "capas"},
		"audit":            {h.createAudit("QMA smoke audit " + f.Suffix), "audits"},
		"supplier_quality": {h.createSupplierQuality(), "supplier_quality"},
		"inspection":       {h.createInspection(), "qms_inspections"},
		"complaint":        {h.createComplaint(), "customer_complaints"},
		"spc":              {h.createSPCChart(), "qms_spc_charts"},
		"ate":              {h.createATE(), "qms_ate_integrations"},
		"lab_sample":       {h.createLabSample(), "qms_lab_samples"},
	}
	for name, row := range own {
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM `+row.table+` WHERE id=$1 AND company_id=$2`, row.id, f.CompanyID), name)
	}

	foreignCo, _ := h.foreignCompany()
	require.NotEqual(t, f.CompanyID, foreignCo)
	foreign := map[string]struct {
		id    int64
		table string
	}{
		"ncr":              {h.foreignNCR(), "ncrs"},
		"capa":             {h.foreignCAPA(), "capas"},
		"audit":            {h.foreignAudit(), "audits"},
		"supplier_quality": {h.foreignSupplierQuality(), "supplier_quality"},
		"inspection":       {h.foreignInspection(), "qms_inspections"},
		"complaint":        {h.foreignComplaint(), "customer_complaints"},
		"spc":              {h.foreignSPCChart(), "qms_spc_charts"},
		"ate":              {h.foreignATE(), "qms_ate_integrations"},
		"lab_sample":       {h.foreignLabSample(), "qms_lab_samples"},
	}
	for name, row := range foreign {
		require.Equal(t, 1, h.count(`SELECT COUNT(*) FROM `+row.table+` WHERE id=$1 AND company_id=$2`, row.id, foreignCo), name)
	}
}
