//go:build integration

package e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/audit"
	audithttp "github.com/odyssey-erp/odyssey-erp/internal/audit/http"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Company scope of the audit timeline (page, CSV export, PDF export) against a
// real PostgreSQL, through the real handler, service and repository.
//
// A record is shown to its company alone. The fixture writes records as releases before
// 000178 did, without one, and migration 000179 finds it: in the journal, directly or via
// source_links, or in the details. What leads to none was shown to every company; now it is
// for administrators of the installation.
//
// Like the balances scope suite it uses a loopback-only scratch database
// (newRC11ScratchDB), must not call t.Parallel(), and CI runs it with -p 1.
// Dates are fixed in 2031.

type atsSuite struct {
	t         *testing.T
	pool      *pgxpool.Pool
	companies map[string]int64
	actor     int64
}

// Each audit row's action is a unique token, so a substring check on the
// rendered page, CSV or PDF HTML shows whether the row was included.
var atsVisibility = []struct {
	action  string
	visible map[string]bool // company -> visible
}{
	{"SCOPE_META_A", map[string]bool{"A": true, "B": false}},
	{"SCOPE_META_B", map[string]bool{"A": false, "B": true}},
	{"SCOPE_JE_A", map[string]bool{"A": true, "B": false}},
	{"SCOPE_JE_B", map[string]bool{"A": false, "B": true}},
	{"SCOPE_SL_B", map[string]bool{"A": false, "B": true}},
	{"SCOPE_JE_MIXED", map[string]bool{"A": false, "B": false}},
	{"SCOPE_SHARED", map[string]bool{"A": false, "B": false}},
	{"SCOPE_META_ZERO", map[string]bool{"A": false, "B": false}},
}

func newATSSuite(t *testing.T) *atsSuite {
	t.Helper()
	dsn := os.Getenv("PG_DSN")
	if dsn == "" {
		t.Skip("PG_DSN is required for the RC11 integration suites")
	}
	// Guard first: newRC11ScratchDB creates and force-drops databases on the
	// PG_DSN server.
	if err := requireLoopbackDSN(dsn); err != nil {
		t.Skipf("refusing to create a scratch database: %v", err)
	}
	dbDSN, _, _ := newRC11ScratchDB(t)
	p, err := pgxpool.New(context.Background(), dbDSN)
	require.NoError(t, err)
	t.Cleanup(p.Close)
	s := &atsSuite{t: t, pool: p, companies: map[string]int64{}}
	s.build()
	return s
}

func (s *atsSuite) scan(dst any, sql string, args ...any) {
	s.t.Helper()
	require.NoError(s.t, s.pool.QueryRow(context.Background(), sql, args...).Scan(dst), sql)
}

func (s *atsSuite) build() {
	ctx := context.Background()
	for _, c := range []string{"A", "B"} {
		var id int64
		s.scan(&id, `INSERT INTO companies(code,name,base_currency) VALUES($1,$2,'IDR') RETURNING id`, "ATS-"+c, "Audit scope company "+c)
		s.companies[c] = id
	}
	s.scan(&s.actor, `INSERT INTO users(email,password_hash) VALUES('ats@example.test','integration') RETURNING id`)

	accts := map[string]int64{}
	for _, a := range []struct{ code, typ string }{{"ATS1", "ASSET"}, {"ATS2", "REVENUE"}} {
		var id int64
		s.scan(&id, `INSERT INTO accounts(code,name,type) VALUES($1,$2,$3::account_type) RETURNING id`, a.code, "Audit scope "+a.code, a.typ)
		accts[a.code] = id
	}
	var periodID int64
	s.scan(&periodID, `INSERT INTO periods(code,start_date,end_date,status) VALUES('ATS203101','2031-01-01'::date,'2031-01-31'::date,'OPEN'::period_status) RETURNING id`)

	svc := journals.NewService(journals.NewRepository(s.pool), nil, nil)
	post := func(memo, debitCo, creditCo string) int64 {
		line := func(code string, debit, credit float64, co string) journals.PostingLineInput {
			id := s.companies[co]
			return journals.PostingLineInput{AccountID: accts[code], Debit: debit, Credit: credit, CompanyID: &id}
		}
		company := s.companies[debitCo]
		if debitCo != creditCo { // between companies
			company = 0
		}
		entry, err := svc.PostJournal(ctx, journals.PostingInput{
			CompanyID:    company,
			Group:        company == 0,
			PeriodID:     periodID,
			Date:         time.Date(2031, 1, 5, 0, 0, 0, 0, time.UTC),
			SourceModule: "MANUAL",
			SourceID:     uuid.New(),
			Memo:         memo,
			PostedBy:     s.actor,
			Lines:        []journals.PostingLineInput{line("ATS1", 10, 0, debitCo), line("ATS2", 0, 10, creditCo)},
		})
		require.NoError(s.t, err, memo)
		return entry.ID
	}
	jeA := post("audit scope A", "A", "A")
	jeB := post("audit scope B", "B", "B")
	jeMixed := post("audit scope mixed", "A", "B")
	jeLinkedB := post("audit scope linked B", "B", "B")
	ref := uuid.New()
	_, err := s.pool.Exec(ctx, `INSERT INTO source_links(module,ref_id,je_id) VALUES('ats_module',$1,$2)`, ref, jeLinkedB)
	require.NoError(s.t, err)

	at := time.Date(2031, 1, 10, 12, 0, 0, 0, time.UTC)
	insert := func(action, entity, entityID string, meta map[string]any) {
		raw, err := json.Marshal(meta)
		require.NoError(s.t, err)
		at = at.Add(time.Minute)
		_, err = s.pool.Exec(ctx, `INSERT INTO audit_logs(actor_id,action,entity,entity_id,meta,occurred_at) VALUES($1,$2,$3,$4,$5::jsonb,$6)`,
			s.actor, action, entity, entityID, raw, at)
		require.NoError(s.t, err, action)
	}
	insert("SCOPE_META_A", "qms_ncr", "1", map[string]any{"company_id": s.companies["A"]})
	insert("SCOPE_META_B", "qms_ncr", "2", map[string]any{"company_id": s.companies["B"]})
	insert("SCOPE_JE_A", "journal_entries", strconv.FormatInt(jeA, 10), map[string]any{})
	insert("SCOPE_JE_B", "journal_entries", strconv.FormatInt(jeB, 10), map[string]any{})
	insert("SCOPE_SL_B", "ats_module", ref.String(), map[string]any{})
	insert("SCOPE_JE_MIXED", "journal_entries", strconv.FormatInt(jeMixed, 10), map[string]any{})
	insert("SCOPE_SHARED", "inventory_tx", "IN:1", map[string]any{"qty": 1})
	insert("SCOPE_META_ZERO", "hr_report", "x", map[string]any{"company_id": 0})
	migration, err := os.ReadFile("../../migrations/000179_audit_company_backfill.up.sql")
	require.NoError(s.t, err)
	backfill, _, found := strings.Cut(string(migration), "CREATE INDEX")
	require.True(s.t, found)
	// It reads a table that 000258 has removed since.
	_, err = s.pool.Exec(ctx, `CREATE TEMP TABLE supplier_audits(id BIGINT, company_id BIGINT) ON COMMIT DROP;`+backfill)
	require.NoError(s.t, err)
}

type atsRBAC struct{}

func (atsRBAC) EffectivePermissions(context.Context, int64) ([]string, error) {
	return []string{shared.PermFinanceAuditView, shared.PermFinanceInsightsExport}, nil
}

type atsPDFClient struct{ html *string }

func (c atsPDFClient) RenderHTML(_ context.Context, html string) ([]byte, error) {
	*c.html = html
	return []byte("%PDF-ats"), nil
}

// get serves target for the given session company through the real routes and
// returns the response body; for the PDF path it returns the HTML sent to the
// PDF client.
func (s *atsSuite) get(company, target string) (int, string) {
	s.t.Helper()
	return s.getAs(company, target, false)
}

// getAs is get for an administrator of the installation, too.
func (s *atsSuite) getAs(company, target string, administrator bool) (int, string) {
	s.t.Helper()
	templates, err := view.NewEngine()
	require.NoError(s.t, err)
	var pdfHTML string
	exporter := audit.NewExporter(templates)
	exporter.SetPDFClient(atsPDFClient{html: &pdfHTML})
	handler := audithttp.NewHandler(nil, audit.NewService(audit.NewRepository(s.pool)), templates, exporter, atsRBAC{})
	router := chi.NewRouter()
	handler.MountRoutes(router)

	req := httptest.NewRequest(http.MethodGet, target, nil)
	sess := &shared.Session{}
	sess.SetUser(strconv.FormatInt(s.actor, 10))
	if company != "" {
		sess.Set("company_id", strconv.FormatInt(s.companies[company], 10))
	}
	req = req.WithContext(mdshared.WithScope(shared.ContextWithSession(req.Context(), sess), mdshared.Scope{Shared: administrator}))
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if strings.HasPrefix(target, "/audit/pdf") && rr.Code == http.StatusOK {
		require.Equal(s.t, "%PDF-ats", rr.Body.String())
		return rr.Code, pdfHTML
	}
	return rr.Code, rr.Body.String()
}

// TestAuditTimelineScope: rows of company A are invisible to company B (and
// vice versa) on the page, CSV and PDF paths; a forged company_id query
// parameter changes nothing; no session company is 403.
func TestAuditTimelineScope(t *testing.T) {
	s := newATSSuite(t)
	const window = "from=2031-01-01&to=2031-01-31"
	paths := map[string]string{
		"page": "/audit?" + window + "&page_size=50",
		"csv":  "/audit/export.csv?" + window,
		"pdf":  "/audit/pdf?" + window,
	}
	for name, base := range paths {
		for _, company := range []string{"A", "B"} {
			other := "B"
			if company == "B" {
				other = "A"
			}
			// The forged parameter names the other company; it must be ignored.
			forged := base + "&company_id=" + strconv.FormatInt(s.companies[other], 10)
			for _, target := range []string{base, forged} {
				code, body := s.get(company, target)
				require.Equal(t, http.StatusOK, code, "%s %s %s", name, company, target)
				for _, row := range atsVisibility {
					if row.visible[company] {
						require.Contains(t, body, row.action, "%s: company %s must see %s (%s)", name, company, row.action, target)
					} else {
						require.NotContains(t, body, row.action, "%s: company %s must not see %s (%s)", name, company, row.action, target)
					}
				}
			}
		}
		code, _ := s.get("A", base+"&records=installation")
		require.Equal(t, http.StatusForbidden, code, "%s: the records of no company are for administrators", name)
		code, body := s.getAs("A", base+"&records=installation", true)
		require.Equal(t, http.StatusOK, code)
		for _, row := range atsVisibility {
			require.Equal(t, !row.visible["A"] && !row.visible["B"], strings.Contains(body, row.action), "%s: %s", name, row.action)
		}
		t.Run(name+" without company is 403", func(t *testing.T) {
			code, _ := s.get("", base)
			require.Equal(t, http.StatusForbidden, code)
		})
	}
}

// TestAuditTimelineScopeLimitedQuery: the PDF query applies the limit in SQL
// after the company filter, newest first.
func TestAuditTimelineScopeLimitedQuery(t *testing.T) {
	s := newATSSuite(t)
	svc := audit.NewService(audit.NewRepository(s.pool))
	filters := audit.TimelineFilters{
		CompanyID: s.companies["B"],
		From:      time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC),
		To:        time.Date(2031, 1, 31, 0, 0, 0, 0, time.UTC),
	}
	all, err := svc.Export(context.Background(), filters, 100)
	require.NoError(t, err)
	// B sees META_B, JE_B, SL_B.
	require.Len(t, all, 3)
	limited, err := svc.Export(context.Background(), filters, 2)
	require.NoError(t, err)
	require.Len(t, limited, 2)
	require.Equal(t, all[0].Action, limited[0].Action)
	require.Equal(t, all[1].Action, limited[1].Action)
	require.Equal(t, "SCOPE_SL_B", limited[0].Action)
}

// TestAuditTimelineFilters: the last day counts whole, an actor is found by a part of
// the address, and rows of one moment keep their order over the pages.
func TestAuditTimelineFilters(t *testing.T) {
	s := newATSSuite(t)
	noon := time.Date(2031, 2, 3, 12, 0, 0, 0, time.Local)
	other := int64(0)
	s.scan(&other, `INSERT INTO users(email,password_hash) VALUES('Budi.Santoso@example.test','integration') RETURNING id`)
	add := func(actor int64, action string, at time.Time) {
		_, err := s.pool.Exec(context.Background(), `INSERT INTO audit_logs(actor_id,action,entity,entity_id,meta,occurred_at,company_id) VALUES($1,$2,'filter','1','{}',$3,$4)`, actor, action, at, s.companies["A"])
		require.NoError(t, err)
	}
	add(s.actor, "LAST_DAY", noon)
	add(other, "LAST_SECOND", noon.Add(12*time.Hour-time.Second))
	add(other, "NEXT_DAY", noon.Add(12*time.Hour))
	for i := range 7 {
		add(other, "SAME_"+strconv.Itoa(i), noon.AddDate(0, 0, -1))
	}
	const days = "from=2031-02-01&to=2031-02-03"
	_, body := s.get("A", "/audit/export.csv?"+days)
	require.Contains(t, body, "LAST_DAY")
	require.Contains(t, body, "LAST_SECOND")
	require.NotContains(t, body, "NEXT_DAY")
	_, body = s.get("A", "/audit/export.csv?"+days+"&actor=budi")
	require.Contains(t, body, "SAME_0")
	require.NotContains(t, body, "LAST_DAY")
	_, body = s.get("A", "/audit/export.csv?"+days+"&actor=%25")
	require.NotContains(t, body, "SAME_0", "a percent sign is a character, not a pattern")
	_, body = s.get("A", "/audit/export.csv?"+days+"&actor="+strconv.FormatInt(other, 10))
	require.Contains(t, body, "SAME_0")
	var seen []string
	for page := 1; page <= 4; page++ {
		_, body = s.get("A", "/audit?"+days+"&actor=budi&action=&page_size=2&page="+strconv.Itoa(page))
		for i := 6; i >= 0; i-- {
			if name := "SAME_" + strconv.Itoa(i); strings.Contains(body, name) {
				seen = append(seen, name)
			}
		}
	}
	require.Equal(t, []string{"SAME_6", "SAME_5", "SAME_4", "SAME_3", "SAME_2", "SAME_1", "SAME_0"}, seen)
}
