//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/duties"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// desk is where the worker tells people what waits for them, and where a test looks at what they heard.
type desk struct {
	*httpSuite
	teller *duties.Teller
	mails  []notifications.Email
	heard  map[string]int64 // the last notice that the test has looked at
	people map[string]*sweepClient
}

func newDesk(f *httpSuite, profile app.ReleaseProfile) *desk {
	d := &desk{httpSuite: f, heard: map[string]int64{}, people: map[string]*sweepClient{}}
	// The database of an installation can have any time zone.
	config, err := pgxpool.ParseConfig(os.Getenv("PG_DSN"))
	require.NoError(f.t, err)
	config.ConnConfig.RuntimeParams["timezone"] = "America/Los_Angeles"
	pool, err := pgxpool.NewWithConfig(f.t.Context(), config)
	require.NoError(f.t, err)
	f.t.Cleanup(pool.Close)
	told := notifications.NewRepository(pool)
	d.teller = duties.NewTeller(pool, notifications.NewDispatcher(notifications.NewService(told), told, d, nil), profile.Offers)
	return d
}

// EnqueueEmail keeps what would go out.
func (d *desk) EnqueueEmail(_ context.Context, email notifications.Email) error {
	d.mails = append(d.mails, email)
	return nil
}

var nowhere = slog.New(slog.DiscardHandler)

func (d *desk) soon() {
	d.t.Helper()
	require.NoError(d.t, jobs.HandleNoticesSoon(nowhere, d.teller)(d.t.Context(), asynq.NewTask(jobs.TaskNoticesSoon, nil)))
}

func (d *desk) daily(now time.Time) {
	d.t.Helper()
	_, err := d.teller.TellDaily(d.t.Context(), now)
	require.NoError(d.t, err)
}

// hears says what somebody has heard since the test asked last: a part of each notice, in order. They can open the page of
// each.
func (d *desk) hears(who string, want ...string) {
	d.t.Helper()
	rows, err := d.pool.Query(d.t.Context(), `SELECT n.id,n.type||': '||n.title||' | '||REPLACE(n.body,E'\n',' | '),n.url FROM notifications n JOIN users u ON u.id=n.recipient_id WHERE u.email=$1 AND n.id>$2 ORDER BY n.id`, d.email(who), d.heard[who])
	require.NoError(d.t, err)
	var got, pages []string
	for rows.Next() {
		var id int64
		var text, page string
		require.NoError(d.t, rows.Scan(&id, &text, &page))
		d.heard[who], got, pages = id, append(got, text), append(pages, page)
	}
	require.NoError(d.t, rows.Err())
	require.Len(d.t, got, len(want), "%s heard %q", who, got)
	for i := range want {
		require.Contains(d.t, got[i], want[i], who)
	}
	for _, page := range pages {
		if d.people[who] == nil {
			d.people[who] = d.signIn(who)
		}
		w := d.people[who].do(http.MethodGet, page, nil, http.Header{"Accept": {"text/html"}})
		if w.Code == http.StatusSeeOther {
			w = d.people[who].do(http.MethodGet, w.Header().Get("Location"), nil, http.Header{"Accept": {"text/html"}})
		}
		require.Equal(d.t, http.StatusOK, w.Code, "%s opens %s", who, page)
	}
}

func (d *desk) tells(who, path string, form url.Values, want string) {
	d.t.Helper()
	if d.people[who] == nil {
		d.people[who] = d.signIn(who)
	}
	_, said := d.people[who].tell(path, form)
	require.Contains(d.t, said, want, path)
}

// TestMaintenanceFindsItsPeople: whoever has a work order, those who manage them if nobody has it or can open it, never
// whoever made it, and each once.
func TestMaintenanceFindsItsPeople(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, _, _ := d.company("A")
	other, _, _ := d.company("B")
	lead := []string{"cmms.work_order.view", "cmms.work_order.close", "cmms.work_order.execute", "cmms.request.create", "cmms.asset.view"}
	d.user("chief", company, lead...)
	d.user("deputy", company, lead...)
	d.user("stranger", other, lead...)
	mechanic := d.user("mechanic", company, "cmms.work_order.view", "cmms.request.create")
	idle := d.user("idle", company, "sales.customer.view")
	d.user("closer", company, "cmms.work_order.close") // but not the right to open one
	d.user("clerk", company, "cmms.work_order.view", "cmms.request.create")
	order := func(by, title string, assignee int64) {
		t.Helper()
		d.tells(by, "/cmms/work-orders", url.Values{"title": {title}, "priority": {"HIGH"}, "category": {"CORRECTIVE"}, "assignee_id": {fmt.Sprint(assignee)}}, "created")
	}
	everybody := []string{"chief", "deputy", "mechanic", "clerk", "idle", "closer", "stranger"}
	silence := func() {
		t.Helper()
		for _, who := range everybody {
			d.hears(who)
		}
	}
	order("clerk", "Pompa bocor", mechanic)
	order("mechanic", "Untuk saya sendiri", mechanic)
	d.soon()
	d.hears("mechanic", "work_order_assigned: Perintah kerja pemeliharaan / A maintenance work order | WO")
	silence()
	d.soon()
	silence()

	order("chief", "Belum ada orang", 0)
	d.soon()
	d.hears("deputy", "Belum ada orang | Belum ada yang ditugaskan / Nobody is assigned")
	silence()
	order("clerk", "Orang yang salah", idle)
	d.soon()
	d.hears("chief", "Orang yang salah | Pemegangnya tidak dapat membukanya lagi / Whoever has it cannot open it any more")
	d.hears("deputy", "Orang yang salah")
	silence()

	// A role in one branch is enough for what somebody has in person, but not to look after the work of the company.
	branch := d.id(`INSERT INTO branches(company_id,code,name) VALUES($1,'U','Utara') RETURNING id`, company)
	local := d.id(`INSERT INTO users(email,password_hash,name) SELECT $1,password_hash,'local' FROM users WHERE email=$2 RETURNING id`, d.email("local"), d.email("chief"))
	d.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id) SELECT $1,$2,id,$3 FROM roles WHERE name=$4`, company, local, branch, "chief-"+d.suffix)
	d.people["local"] = d.signIn("local")
	require.Equal(t, http.StatusSeeOther, d.people["local"].do(http.MethodPost, "/branch/select", url.Values{"branch_id": {fmt.Sprint(branch)}}, nil).Code)
	d.soon()
	d.hears("local")
	order("clerk", "Di Utara", local)
	d.soon()
	d.hears("local", "Di Utara | Ditugaskan kepada Anda")
	silence()

	// Somebody leaves with their work, and finished work waits for nobody.
	d.exec(`UPDATE work_orders SET status='COMPLETED' WHERE title='Untuk saya sendiri' AND company_id=$1`, company)
	d.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, mechanic)
	d.soon()
	d.hears("chief", "Pompa bocor | Pemegangnya")
	d.hears("deputy", "Pompa bocor | Pemegangnya")
	everybody = []string{"chief", "deputy", "clerk", "idle", "closer", "stranger"}
	silence()

	// An alert of a sensor is for those who can deal with it, again when it gets worse, and not once it has a work order.
	asset := d.id(`INSERT INTO assets(company_id,code,name) VALUES($1,'P-1','Pompa') RETURNING id`, company)
	d.exec(`INSERT INTO cmms_iot_sensors(company_id,asset_id,sensor_code,sensor_type,unit,warning_high,alarm_high) VALUES($1,$2,'T-1','suhu','°C',60,80)`, company, asset)
	probe := d.device(company, "probe", "cmms.readings.write")
	reads := func(key, value string) {
		t.Helper()
		status, _, body := probe.send(readings, list("readings", measured("T-1", key, time.Now().Format(time.RFC3339), value)))
		require.Equal(t, http.StatusOK, status, body)
	}
	reads("1", "20")
	d.soon()
	silence()
	reads("2", "70")
	d.soon()
	d.hears("chief", "sensor_alert: Peringatan sensor / A sensor raised an alert | P-1 · Pompa | T-1: 70 °C")
	d.hears("deputy", "above the warning limit 60 °C")
	silence()
	reads("3", "90")
	d.soon()
	d.hears("chief", "above the alarm limit 80 °C")
	d.tells("chief", "/cmms/sensors/alerts/"+d.text(`SELECT id::text FROM cmms_predictive_alerts WHERE company_id=$1`, company)+"/resolve", url.Values{"work_order": {"true"}}, "The work order was made")
	d.hears("deputy", "above the alarm limit")
	d.soon()
	d.hears("deputy", "Periksa Pompa | Belum ada yang ditugaskan")
	silence()
}

// TestQualityFindsItsPeople through each state of a nonconformity and of an action. Whoever moved it knows, and whoever may
// not decide is not asked.
func TestQualityFindsItsPeople(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, customer, _ := d.company("A")
	other, _, _ := d.company("B")
	boss := []string{"qms.complaint.view", "qms.complaint.manage", "qms.ncr.view", "qms.ncr.create", "qms.ncr.manage", "qms.capa.view", "qms.capa.create", "qms.capa.manage", "qms.capa.verify", "qms.inspection.view", "qms.inspection.execute", "qms.hold.view", "qms.hold.manage"}
	d.user("chief", company, boss...)
	d.user("deputy", company, boss...)
	d.user("stranger", other, boss...)
	worker := d.user("worker", company, "qms.ncr.view", "qms.ncr.create", "qms.capa.view", "qms.capa.create", "qms.capa.manage", "qms.inspection.view")
	silence := func() {
		t.Helper()
		for _, who := range []string{"chief", "deputy", "worker", "stranger"} {
			d.hears(who)
		}
	}
	latest := func(table string) string {
		return d.text(`SELECT MAX(id)::text FROM `+table+` WHERE company_id=$1`, company)
	}
	d.tells("chief", "/qms/ncrs", url.Values{"title": {"Retak"}, "description": {"x"}, "source_type": {"INTERNAL"}, "category": {"PRODUCT"}, "severity": {"MAJOR"}, "assigned_to": {fmt.Sprint(worker)}}, "created")
	ncr := "/qms/ncrs/" + latest("ncrs")
	d.soon()
	d.hears("worker", "nonconformity: Ketidaksesuaian / A nonconformity | NCR")
	silence()
	// The chief has found it and does not decide about it.
	d.tells("chief", ncr+"/status", url.Values{"status": {"UNDER_REVIEW"}}, "updated")
	d.soon()
	d.hears("deputy", "Retak | Menunggu keputusan Anda / Waits for your decision")
	silence()
	d.tells("deputy", ncr+"/status", url.Values{"status": {"OPEN"}}, "updated")
	d.soon()
	d.hears("worker", "Retak | Ditugaskan kepada Anda / Assigned to you")
	d.tells("chief", ncr+"/status", url.Values{"status": {"UNDER_REVIEW"}}, "updated")
	d.soon()
	d.hears("deputy", "Retak | Menunggu keputusan Anda")
	silence()
	d.soon()
	silence()

	// An action goes to its owner, to somebody else for verification, and back.
	d.tells("worker", "/qms/capas", url.Values{"title": {"Ganti cetakan"}, "description": {"x"}, "source_type": {"INTERNAL"}, "priority": {"LOW"}, "root_cause_method": {"FIVE_WHYS"}}, "created")
	action := "/qms/capas/" + latest("capas")
	d.soon()
	silence() // it is their own
	d.exec(`UPDATE capas SET created_by=(SELECT id FROM users WHERE email=$2) WHERE company_id=$1`, company, d.email("chief"))
	d.soon()
	d.hears("worker", "corrective_action: Tindakan perbaikan / A corrective action | CAPA")
	d.tells("worker", action+"/status", url.Values{"status": {"IN_PROGRESS"}}, "updated")
	d.soon()
	silence()
	d.tells("chief", action+"/status", url.Values{"status": {"VERIFYING"}}, "updated")
	d.soon()
	d.hears("deputy", "Ganti cetakan | Menunggu verifikasi Anda / Waits for you to verify it")
	silence()
	d.tells("deputy", action+"/status", url.Values{"status": {"IN_PROGRESS"}}, "updated")
	d.soon()
	d.hears("worker", "Ganti cetakan | Belum efektif, dikembalikan kepada Anda / Not effective yet")
	silence()

	inspect := func(name, inspector string) {
		t.Helper()
		d.tells("chief", "/qms/inspections", url.Values{"name": {name}, "inspector_id": {inspector}}, name)
	}
	inspect("Cek akhir", fmt.Sprint(worker))
	inspect("Cek awal", "")
	d.soon()
	d.hears("worker", "inspection_assigned: Pemeriksaan mutu / A quality inspection | Cek akhir | Ditugaskan kepada Anda")
	d.hears("deputy", "Cek awal | Belum ada yang ditugaskan")
	silence()

	// A complaint goes to those who manage them until one of them has it, and hears so.
	complain := func(who, title, assignee string) string {
		t.Helper()
		d.tells(who, "/qms/complaints", url.Values{"customer_id": {fmt.Sprint(customer)}, "title": {title}, "description": {"x"}, "severity": {"LOW"}, "assigned_to": {assignee}}, "recorded")
		return "/qms/complaints/" + latest("customer_complaints")
	}
	complaint := complain("chief", "Bocor / Rusak", "")
	d.soon()
	d.hears("deputy", "complaint: Keluhan pelanggan / A complaint of a customer | CMPL-")
	silence()
	d.tells("chief", complaint+"/status", url.Values{"status": {"TRIAGED"}, "assigned_to": {d.text(`SELECT id::text FROM users WHERE email=$1`, d.email("deputy"))}}, "Saved")
	d.soon()
	d.hears("deputy", "Bocor/Rusak | Ditugaskan kepada Anda / Assigned to you")
	complain("chief", "Lecet", fmt.Sprint(worker))
	d.soon()
	d.hears("deputy", "Lecet | Pemegangnya tidak dapat membukanya lagi") // the worker cannot open it
	silence()
	// One that somebody took themselves is no news to them, whoever moves it on.
	own := complain("deputy", "Penyok", d.text(`SELECT id::text FROM users WHERE email=$1`, d.email("deputy")))
	d.tells("chief", own+"/status", url.Values{"status": {"TRIAGED"}, "assigned_to": {""}}, "Saved")
	d.soon()
	silence()

	product := d.product(company, "Baut")
	d.tells("deputy", "/qms/holds", url.Values{"product": {d.text(`SELECT sku FROM products WHERE id=$1`, product)}, "reason": {"Diduga cacat"}}, "")
	require.EqualValues(t, 1, d.id(`SELECT COUNT(*) FROM qms_holds WHERE company_id=$1`, company))
	d.soon()
	d.hears("chief", "quality_hold: Barang ditahan / Something was put on hold | ")
	silence()

	// Goods that wait for an inspection are news for whoever inspects. When it has failed, whoever did it does not let them go.
	store := d.warehouse(company, "W")
	d.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,9,1)`, store, product)
	plan := d.id(`INSERT INTO qms_inspection_plans(company_id,name,created_by) VALUES($1,'x',$2) RETURNING id`, company, worker)
	d.exec(`INSERT INTO qms_inspection_plan_versions(company_id,plan_id,version,sample_kind,written_by) VALUES($1,$2,1,'ALL',$3)`, company, plan, worker)
	asks := d.id(`INSERT INTO qms_inspection_plan_steps(company_id,plan_id,version,step_sequence,name) VALUES($1,$2,1,1,'Bersih') RETURNING id`, company, plan)
	d.exec(`UPDATE qms_inspection_plans SET version=1,product_id=$2,occasion='STOCK' WHERE id=$1`, plan, product)
	d.exec(`UPDATE qms_holds SET status='RELEASED' WHERE company_id=$1`, company)
	d.tells("chief", "/qms/inspections", url.Values{"reference_module": {"INVENTORY"}, "product": {d.text(`SELECT sku FROM products WHERE id=$1`, product)}, "warehouse_id": {fmt.Sprint(store)}, "quantity": {"4"}, "name": {"Cek gudang"}}, "Inspection planned")
	d.soon()
	d.hears("deputy", "inspection_assigned: Pemeriksaan mutu / A quality inspection | Cek gudang")
	silence()
	d.tells("deputy", "/qms/inspections/"+latest("qms_inspections")+"/results", url.Values{fmt.Sprint("value-", asks): {"no"}}, "Inspection failed")
	d.soon()
	silence() // the chief may release a hold, but not decide about goods
	d.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT a.role_id,p.id FROM rbac_user_role_assignments a JOIN users u ON u.id=a.user_id CROSS JOIN permissions p WHERE a.company_id=$1 AND u.email IN ($2,$3) AND p.name='qms.goods.decide' ON CONFLICT DO NOTHING`, company, d.email("chief"), d.email("deputy"))
	d.soon()
	d.hears("chief", "quality_hold: Barang gagal diperiksa / Goods failed their inspection | Cek gudang | Menunggu keputusan Anda / Waits for your decision")
	silence()
}

// TestDocumentsFindTheirReviewers, but nobody who may not read them, and tell their author what became of them.
func TestDocumentsFindTheirReviewers(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, _, _ := d.company("A")
	author := d.user("author", company, append([]string{"documents.admin"}, writer...)...)
	first, second := d.user("first", company, writer...), d.user("second", company, writer...)
	d.user("reader", company, "documents.view")
	l := library{d.httpSuite, company}
	a := d.signIn("author")
	submits := func(document int64) (at, step string) {
		t.Helper()
		version := l.version(a, document)
		at = fmt.Sprintf("/documents/library/%d/versions/%d", document, version)
		a.do(http.MethodPost, at+"/submit-review", nil, nil)
		return at, d.text(`SELECT id::text FROM document_review_steps WHERE document_version_id=$1`, version)
	}
	open := l.document(a, "Terbuka", 0)
	at, step := submits(open)
	d.soon()
	d.hears("first", "document_review: Dokumen menunggu tinjauan / A document waits for your review | ")
	d.hears("second", "Terbuka | Menunggu keputusan Anda")
	d.hears("reader")
	d.hears("author")
	d.tells("first", at+"/review", url.Values{"step_id": {step}, "decision": {"REJECTED"}, "comments": {"Halaman 2 kosong"}}, "recorded")
	d.soon()
	d.hears("author", "Terbuka | Perlu diubah / Needs changes")
	require.Zero(t, d.id(`SELECT COUNT(*) FROM notifications WHERE body LIKE '%Halaman 2%'`), "what somebody wrote stays on the page")
	for _, who := range []string{"first", "second", "reader"} {
		d.hears(who)
	}

	// Only one of them may read the next one.
	secret := l.document(a, "Rahasia", 0)
	d.exec(`INSERT INTO document_acls(company_id,document_id,principal_type,principal_id,permission,effect,granted_by) SELECT $1,$2,'USER',u,w,'ALLOW',$3 FROM UNNEST(ARRAY[$3::bigint,$4::bigint]) u,UNNEST(ARRAY['READ','APPROVE']) w`, company, secret, author, second)
	at, step = submits(secret)
	d.soon()
	d.hears("second", "Rahasia | Menunggu keputusan Anda")
	d.hears("first")
	d.daily(time.Now())
	d.hears("second", "document_reviews_due: Tinjauan dokumen menunggu / Document reviews wait | ")
	d.hears("first")
	d.tells("second", at+"/review", url.Values{"step_id": {step}, "decision": {"APPROVED"}}, "recorded")
	d.soon()
	d.hears("author", "Rahasia | Disetujui / Approved")
	d.hears("second")
	d.soon()
	d.hears("author")

	// In turn: each hears when it is theirs, and the author once, at the end. Nobody hears what somebody wrote.
	d.user("archivist", company, "documents.view", "documents.admin")
	d.user("boss", company, append(slices.Clone(administrator), writer...)...)
	third, fourth := d.user("third", company, writer...), d.user("fourth", company, writer...)
	turns := l.document(a, "Bergiliran", 0)
	version := l.version(a, turns)
	at = fmt.Sprintf("/documents/library/%d/versions/%d", turns, version)
	pass := func(who string, from, to int64) {
		t.Helper()
		d.tells(who, fmt.Sprintf("/documents/control/%d/versions/%d/pass-on", turns, version), url.Values{"step_id": {d.text(`SELECT MAX(id)::text FROM document_review_steps WHERE document_version_id=$1 AND reviewer_user_id=$2`, version, from)}, "reviewer": {fmt.Sprint(to)}, "reason": {"Sakit gigi"}}, "passed on")
	}
	decide := func(who string, person int64) {
		t.Helper()
		d.tells(who, at+"/review", url.Values{"step_id": {d.text(`SELECT MAX(id)::text FROM document_review_steps WHERE document_version_id=$1 AND reviewer_user_id=$2`, version, person)}, "decision": {"APPROVED"}, "comments": {"Halaman 3 baik"}}, "recorded")
	}
	require.Equal(t, http.StatusSeeOther, a.do(http.MethodPost, at+"/submit-review", url.Values{"reviewer": {fmt.Sprint(first), fmt.Sprint(second)}, "order": {"turn"}}, nil).Code)
	d.soon()
	d.hears("first", "Bergiliran | Menunggu keputusan Anda")
	d.hears("second")
	decide("first", first)
	d.soon()
	d.hears("second", "Bergiliran | Menunggu keputusan Anda")
	d.hears("author")
	pass("second", second, third)
	d.soon()
	d.hears("third", "Bergiliran | Menunggu keputusan Anda")
	d.hears("archivist")
	// The third leaves before they have decided. Those who can give their place away hear of it.
	d.tells("boss", fmt.Sprintf("/access/assignments/%d/end", d.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1`, third)), url.Values{"person": {fmt.Sprint(third)}}, "Role ended")
	d.soon()
	d.hears("archivist", "Bergiliran | Pemegangnya tidak dapat membukanya lagi")
	pass("archivist", third, fourth)
	d.soon()
	d.hears("fourth", "Bergiliran | Menunggu keputusan Anda")
	decide("fourth", fourth)
	d.soon()
	d.hears("author", "Bergiliran | Disetujui / Approved")
	for _, who := range []string{"first", "second", "archivist", "reader"} {
		d.hears(who)
	}
	require.Zero(t, d.id(`SELECT COUNT(*) FROM notifications WHERE body ~ 'Halaman 3|Sakit gigi'`))
	for _, mail := range d.mails {
		require.NotRegexp(t, "Halaman [23]|Sakit gigi", mail.Subject+mail.Body)
	}

	// Whoever proposed to dispose of something does not decide. Nobody is asked about what a legal hold keeps.
	old := l.document(a, "Lama", 0)
	d.tells("author", fmt.Sprintf("/documents/control/%d/versions/%d/dispose", old, l.version(a, old)), url.Values{"reason": {"over"}}, "Disposal proposed")
	d.exec(`INSERT INTO legal_holds(company_id,name,scope_type,scope_id,issued_by) VALUES($1,'Case','COMPANY',$1,$2)`, company, author)
	d.soon()
	d.hears("archivist")
	d.exec(`UPDATE legal_holds SET status='RELEASED' WHERE company_id=$1`, company)
	d.soon()
	d.hears("archivist", "document_disposal: Pemusnahan dokumen menunggu keputusan / The disposal of a document waits for a decision | ")
	d.exec(`UPDATE disposition_requests SET error_message='Put on hold after the approval; decide again' WHERE company_id=$1`, company)
	d.soon()
	d.hears("archivist", "Lama | Menunggu keputusan Anda")
	for _, who := range []string{"author", "first", "second", "reader"} {
		d.hears(who)
	}
}

// TestProductionFindsItsPeople: a decision goes from step to step, and whoever planned an order hears what became of the
// work of a supplier, and that it was put on hold.
func TestProductionFindsItsPeople(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	f.user("substitute", f.company, "mrp.view", "mrp.quality.approve")
	f.wants("ORDER_RELEASE", "timeout_hours", "24", "on_timeout", "OTHERS", "other_role", f.named("substitute"))
	d := newDesk(f.httpSuite, app.ReleaseProfileFull)
	silence := func() {
		t.Helper()
		for _, who := range []string{"boss", "lead", "deputy", "quality", "substitute", "reader", "stranger", "keeper"} {
			d.hears(who)
		}
	}
	d.soon()
	silence()
	_, number, _ := f.draft()
	at := f.asks(f.c, "ORDER_RELEASE", number)
	d.soon()
	d.hears("lead", "production_decision: Keputusan produksi / A decision about production | "+number+" · Pintu ORDER_RELEASE | Menunggu keputusan Anda: Produksi / Waits for your decision: Produksi")
	d.hears("deputy", number)
	silence()
	vote := f.voteFor("1", "approve", "")
	vote.Set("reference", "REP-1")
	f.tells(f.leader, at+"/vote", vote, "the next one waits")
	d.soon()
	d.hears("quality", "Waits for your decision: Mutu")
	silence()
	d.soon()
	silence()
	// Nobody answers. After a day others may decide as well.
	f.exec(`UPDATE mrp_decisions SET step_since=NOW()-INTERVAL '25 hours' WHERE company_id=$1`, f.company)
	d.soon()
	d.hears("substitute", "Waits for your decision: Mutu")
	silence()
	// One that has lapsed waits for nobody, also before the night in which it is written down.
	f.wants("ORDER_RELEASE", "timeout_hours", "24", "on_timeout", "LAPSE")
	_, number, _ = f.draft()
	f.asks(f.c, "ORDER_RELEASE", number)
	f.exec(`UPDATE mrp_decisions SET step_since=NOW()-INTERVAL '25 hours' WHERE company_id=$1 AND step=1`, f.company)
	d.soon()
	silence()

	f.exec(`UPDATE mrp_decision_policies SET active=FALSE WHERE company_id=$1`, f.company)
	order, _ := f.order("10")
	f.user("second", f.company, "mrp.manage")
	step := fmt.Sprint(f.id(`SELECT id FROM mrp_work_order_operations WHERE work_order_id=$1 AND name='Rakit'`, order))
	f.tells(f.c, "/mrp/subcontract-operations", url.Values{"operation_id": {step}, "supplier_id": {fmt.Sprint(f.id(`SELECT id FROM suppliers WHERE company_id=$1`, f.company))}, "quantity": {"10"}, "cost": {"100"}}, "Sent to the supplier")
	sent := fmt.Sprintf("/mrp/subcontract-operations/%d", f.id(`SELECT id FROM mrp_subcontract_operations WHERE company_id=$1`, f.company))
	d.tells("second", sent+"/receive", url.Values{"quantity": {"4"}}, "Received")
	d.tells("second", sent+"/receive", url.Values{"quantity": {"6"}, "inspect": {"true"}}, "Received")
	d.soon()
	d.hears("boss", "supplier_work: Pekerjaan pemasok / Work of a supplier | ")
	d.tells("second", sent+"/judge", url.Values{"accepted": {"5"}, "refused": {"1"}}, "The outcome of the inspection was saved")
	d.soon()
	d.hears("boss", "Diterima 5, kembali 0, ditolak 1 / Accepted 5, back 0, refused 1")
	d.hears("second")
	f.tells(f.c, sent+"/receive", url.Values{"quantity": {"1"}}, "No open delivery")
	f.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) SELECT $1,'WORK_ORDER',$2,'Retak',id FROM users WHERE email=$3`, f.company, order, f.email("quality"))
	d.soon()
	d.hears("boss", "quality_hold: Perintah produksi ditahan / A production order was put on hold | "+f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, order)+" | Retak")
	silence()
}

// TestEveryMorningPeopleHearWhatIsDue: one notice for each kind and person, for the day that it is in Jakarta.
func TestEveryMorningPeopleHearWhatIsDue(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, _, supplier := d.company("A")
	other, _, _ := d.company("B")
	everything := []string{"cmms.work_order.view", "cmms.work_order.close", "cmms.plan.view", "cmms.plan.manage", "cmms.asset.view", "cmms.asset.manage", "qms.ncr.view", "qms.ncr.manage", "qms.capa.view", "qms.capa.manage", "qms.inspection.view", "qms.inspection.execute", "mrp.manage", "finance.bank_feed.manage", "org.edit"}
	chief := d.user("chief", company, everything...)
	d.user("stranger", other, everything...)
	mechanic := d.user("mechanic", company, "cmms.work_order.view", "qms.capa.view", "qms.inspection.view")
	d.user("visitor", company, "cmms.work_order.view", "cmms.plan.view", "cmms.asset.view", "qms.ncr.view", "qms.capa.view", "qms.inspection.view", "mrp.view")
	// The worker runs at 23:50 on the clock of the server, when the next day has begun in Jakarta.
	today := shared.BusinessToday().AddDate(0, 0, 10)
	day := func(days int) string { return today.AddDate(0, 0, days).Format(time.DateOnly) }
	morning := time.Date(today.Year(), today.Month(), today.Day()-1, 23, 50, 0, 0, time.UTC)
	jakarta := func(days int, clock string) string { return day(days) + " " + clock + "+07" }
	order := func(title string, assignee any, end string) {
		d.exec(`INSERT INTO work_orders(company_id,number,title,requester_id,created_by,assignee_id,planned_end,status) VALUES($1,$2,$2,$3,$3,$4,$5,'PLANNED')`, company, title, chief, assignee, end)
	}
	silence := func() {
		t.Helper()
		for _, who := range []string{"chief", "mechanic", "visitor", "stranger"} {
			d.hears(who)
		}
	}
	order("Late", mechanic, jakarta(-5, "08:00"))
	order("Today", mechanic, jakarta(0, "00:00")) // still yesterday in London
	order("Edge", mechanic, jakarta(3, "23:59"))
	order("Beyond", mechanic, jakarta(4, "00:00")) // still the third day in London
	order("Nobody", nil, jakarta(1, "08:00"))
	d.exec(`INSERT INTO work_orders(company_id,number,title,requester_id,created_by,assignee_id,planned_end,status) VALUES($1,'Done','Done',$2,$2,$3,NOW(),'COMPLETED')`, company, chief, mechanic)
	d.daily(morning)
	d.hears("mechanic", fmt.Sprintf("work_orders_due: Perintah kerja jatuh tempo / Maintenance work orders due | Late · Late (%s) | Today · Today (%s) | Edge · Edge (%s)", day(-5), day(0), day(3)))
	d.hears("chief", fmt.Sprintf("Nobody · Nobody (%s)", day(1)))
	silence()
	d.daily(morning.Add(time.Hour))
	silence()
	// Midnight is in Jakarta. The next morning they hear of it again, and of one more.
	d.daily(time.Date(today.Year(), today.Month(), today.Day(), 16, 59, 0, 0, time.UTC))
	silence()
	d.daily(time.Date(today.Year(), today.Month(), today.Day(), 17, 0, 0, 0, time.UTC))
	d.hears("mechanic", "Beyond · Beyond")
	d.hears("chief", "Nobody")
	silence()
	d.exec(`DELETE FROM work_orders WHERE company_id=$1`, company)
	d.mails = nil

	// Each of the others once, with what has no owner for those who manage it.
	asset := d.id(`INSERT INTO assets(company_id,code,name,warranty_expiry) VALUES($1,'P-1','Pompa',$2) RETURNING id`, company, day(2))
	d.exec(`INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active) VALUES($1,$2,'Oli','MONTHLY',1,$3,TRUE),($1,$2,'Filter','MONTHLY',1,$4,TRUE),($1,$2,'Nanti','MONTHLY',1,$5,TRUE)`, company, asset, day(-1), day(1), day(9))
	d.exec(`INSERT INTO ncrs(company_id,number,title,detected_by,created_by,target_closure_date) VALUES($1,'N-1','Retak',$2,$2,$3)`, company, chief, day(0))
	d.exec(`INSERT INTO capas(company_id,number,title,owner_id,created_by,target_date) VALUES($1,'C-1','Cetakan',$2,$2,$3)`, company, mechanic, day(-2))
	d.exec(`INSERT INTO qms_inspections(company_id,name,status,inspector_id,scheduled_at,created_by,updated_by) VALUES($1,'Cek','PLANNED',$2,$3,$2,$2)`, company, mechanic, jakarta(1, "09:00"))
	store := d.warehouse(company, "S")
	product := d.product(company, "Baut")
	d.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,3,1)`, store, product)
	d.exec(`INSERT INTO spare_parts(company_id,code,name,unit_of_measure,reorder_point,product_id,warehouse_id) VALUES($1,'S-1','Baut','PCS',3,$2,$3),($1,'S-2','Banyak','PCS',2,$2,$3)`, company, product, store)
	bank := d.id(`INSERT INTO bank_connections(company_id,provider_id,connection_ref) VALUES($1,'snapbank','x') RETURNING id`, company)
	d.exec(`INSERT INTO bank_feed_sync_runs(connection_id,status,started_at) VALUES($1,'SUCCESS',$2),($1,'FAILED',$3)`, bank, jakarta(-1, "07:00"), jakarta(-1, "08:00"))
	made := d.id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,status,created_by,planned_due_date) VALUES($1,'MO-1',$2,5,'IN_PROGRESS',$3,$4) RETURNING id`, company, product, chief, day(-1))
	center := d.id(`INSERT INTO mrp_work_centers(company_id,code,name,capacity_hours_per_day,created_by) VALUES($1,'c','c',8,$2) RETURNING id`, company, chief)
	step := d.id(`INSERT INTO mrp_work_order_operations(company_id,work_order_id,work_center_id,sequence,code,name) VALUES($1,$2,$3,1,'10','Cat') RETURNING id`, company, made, center)
	d.exec(`INSERT INTO mrp_subcontract_operations(company_id,operation_id,supplier_id,sent_quantity) VALUES($1,$2,$3,5)`, company, step, supplier)
	d.daily(morning)
	d.hears("chief",
		fmt.Sprintf("maintenance_due: Perawatan berkala jatuh tempo / Regular maintenance due | Oli · Pompa: tidak menjadi perintah kerja (%[1]s) / Oli · Pompa: did not become a work order (%[1]s) | Filter · Pompa (%[2]s)", day(-1), day(1)),
		fmt.Sprintf("warranty_ends: Garansi aset berakhir / The warranty of assets ends | P-1 · Pompa (%s)", day(2)),
		"spare_parts_low: Suku cadang hampir habis / Spare parts run low | S-1 · Baut: 3 PCS",
		fmt.Sprintf("nonconformities_due: Ketidaksesuaian jatuh tempo / Nonconformities due | N-1 · Retak (%s)", day(0)),
		fmt.Sprintf("production_late: Perintah produksi terlambat / Production orders are late | MO-1 · %s (%s)", d.text(`SELECT name FROM products WHERE id=$1`, product), day(-1)),
		"supplier_work_late: Pekerjaan pemasok belum kembali / Work of suppliers is not back | MO-1 · Cat · ",
		fmt.Sprintf("bank_feed_failed: Mutasi bank gagal diambil / Transactions could not be fetched from the bank | snapbank (%s)", day(-1)))
	d.hears("mechanic", fmt.Sprintf("corrective_actions_due: Tindakan perbaikan jatuh tempo / Corrective actions due | C-1 · Cetakan (%s)", day(-2)), fmt.Sprintf("inspections_due: Pemeriksaan mutu jatuh tempo / Quality inspections due | Cek (%s)", day(1)))
	silence()

	// They have had their email this morning. The next one has all of it, and is one.
	require.Empty(t, d.mails)
	d.daily(morning.AddDate(0, 0, 2))
	mails := map[string][]string{}
	for _, mail := range d.mails {
		mails[mail.To] = append(mails[mail.To], mail.Subject+"\n"+mail.Body)
	}
	require.Len(t, mails[d.email("chief")], 1)
	for _, part := range []string{"Jatuh tempo dan terlambat hari ini / Due and late today", "<h3>Perawatan berkala", "<h3>Garansi aset", "<h3>Suku cadang", "<h3>Ketidaksesuaian", "<h3>Perintah produksi", "<h3>Pekerjaan pemasok", "S-1 · Baut: 3 PCS"} {
		require.Contains(t, mails[d.email("chief")][0], part)
	}
	require.Len(t, mails[d.email("mechanic")], 1)
	d.hears("chief", "maintenance_due", "warranty_ends", "spare_parts_low", "nonconformities_due", "production_late", "supplier_work_late")
	d.hears("mechanic", "corrective_actions_due", "inspections_due")
	silence()

	// The company wants to hear of it earlier.
	const choices = "/settings/notices"
	require.Equal(t, http.StatusForbidden, d.people["mechanic"].do(http.MethodPost, choices+"/company", url.Values{"days": {"9"}}, nil).Code)
	d.tells("chief", choices+"/company", url.Values{"days": {"61"}}, "Enter 0 to 60 days")
	d.tells("chief", choices+"/company", url.Values{"days": {"9"}}, "due within 9 days")
	require.Equal(t, "9", d.text(`SELECT meta->>'days' FROM audit_logs WHERE entity='notice_settings' AND entity_id=$1`, fmt.Sprint(company)))
	d.exec(`DELETE FROM notices_told WHERE type='maintenance_due'`)
	d.exec(`DELETE FROM notifications WHERE type='maintenance_due'`)
	d.daily(morning)
	d.hears("chief", fmt.Sprintf("Nanti · Pompa (%s)", day(9)))

	// Whoever works in another company as well reads which one it is about.
	d.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE user_id=$2`, other, mechanic)
	d.exec(`UPDATE companies SET name='PT '||name WHERE id=$1`, company)
	order("Two", mechanic, jakarta(1, "08:00"))
	d.soon()
	d.hears("mechanic", "work_order_assigned: Perintah kerja pemeliharaan · PT A / A maintenance work order · PT A | Two · Two")
	d.mails = nil
	d.daily(morning.AddDate(0, 0, 3))
	d.hears("mechanic", "work_orders_due: Perintah kerja jatuh tempo · PT A / Maintenance work orders due · PT A | Two · Two", "corrective_actions_due: Tindakan perbaikan jatuh tempo · PT A", "inspections_due: ")
	for _, mail := range d.mails {
		require.Equal(t, mail.To == d.email("mechanic"), strings.Contains(mail.Body, "PT A"), "only for whoever works in several")
	}
}

// TestPeopleChooseTheirNotices for each kind: in the app, by email, both or not at all.
func TestPeopleChooseTheirNotices(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, _, _ := d.company("A")
	boss, mechanic := d.user("boss", company, "org.edit"), d.user("mechanic", company, "cmms.work_order.view")
	d.people["mechanic"] = d.signIn("mechanic")
	const page = "/settings/notices"
	shown := d.people["mechanic"].do(http.MethodGet, page, nil, nil).Body.String()
	kinds := url.Values{}
	for _, group := range notifications.Kinds {
		for _, kind := range group.Kinds {
			require.Contains(t, shown, kind.Name)
			if !kind.Always {
				kinds.Add("kind", kind.Type)
				require.Contains(t, shown, `name="email" value="`+kind.Type+`" aria-labelledby="kind-`+kind.Type+` email-`+kind.Type+`" checked`, "without a choice both ways")
				require.Contains(t, shown, `id="kind-`+kind.Type+`">`, "whoever hears the box hears of which kind it is")
			}
		}
	}
	require.NotContains(t, shown, page+"/company", "that is not theirs to say")
	require.Contains(t, shown, "due within 3 days")
	require.Contains(t, d.people["mechanic"].do(http.MethodGet, "/settings", nil, nil).Body.String(), `href="`+page+`"`)

	comes := 0
	order := func() {
		comes++
		d.exec(`INSERT INTO work_orders(company_id,number,title,requester_id,created_by,assignee_id) VALUES($1,$2,$2,$3,$3,$4)`, company, fmt.Sprint("W-", comes), boss, mechanic)
		d.soon()
	}
	mailed := func(subject ...string) {
		t.Helper()
		var got []string
		for _, mail := range d.mails {
			if mail.To == d.email("mechanic") {
				got = append(got, mail.Subject)
			}
		}
		require.Equal(t, subject, got)
		d.mails = nil
	}
	choose := func(inApp, email []string) {
		t.Helper()
		d.tells("mechanic", page, url.Values{"kind": kinds["kind"], "in_app": inApp, "email": email}, "Your choices were saved")
	}
	const kind, title = notifications.TypeWorkOrderAssigned, "Perintah kerja pemeliharaan / A maintenance work order"
	order()
	d.hears("mechanic", "W-1")
	mailed(title)
	d.exec(`INSERT INTO notification_preferences(user_id,notification_type,sms_enabled) VALUES($1,$2,FALSE)`, mechanic, notifications.TypeQualityHold)
	choose([]string{kind}, nil)
	order()
	d.hears("mechanic", "W-2")
	mailed()
	choose(nil, []string{kind})
	require.Regexp(t, `name="in_app" value="`+kind+`" aria-labelledby="[^"]*">(?s:.*)name="email" value="`+kind+`" aria-labelledby="[^"]*" checked>`, d.people["mechanic"].do(http.MethodGet, page, nil, nil).Body.String())
	order()
	d.hears("mechanic")
	mailed(title)
	choose(nil, nil)
	order()
	d.hears("mechanic")
	mailed()
	// Whoever wants to hear of it again hears of what is new.
	choose([]string{kind}, nil)
	order()
	d.hears("mechanic", "W-5")
	require.Zero(t, d.id(`SELECT COUNT(*) FROM notification_preferences WHERE user_id=$1 AND notification_type=$2`, mechanic, notifications.TypePasswordReset), "it comes always")
	require.Zero(t, d.id(`SELECT COUNT(*) FROM notification_preferences WHERE user_id=$1`, boss))

	// Also when a choice is stored that the page does not offer.
	d.exec(`INSERT INTO notification_preferences(user_id,notification_type,in_app_enabled,email_enabled) VALUES($1,$2,FALSE,FALSE)`, mechanic, notifications.TypePasswordReset)
	d.people["mechanic"].do(http.MethodPost, "/settings/security/password", url.Values{"current_password": {suitePassword}, "new_password": {"another-one-8"}, "confirm_password": {"another-one-8"}}, nil)
	d.hears("mechanic", "password_reset: Password changed")

	// A release shows the kinds that it sends, and v0.10-core has no such page.
	f := newHTTPSuiteFor(t, "v0.11-finance")
	f.user("clerk", company, "org.edit")
	c := f.signIn("clerk")
	shown = c.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, shown, notifications.TypeBankFeedFailed)
	require.Contains(t, shown, notifications.TypeWorkOrderAssigned)
	require.NotContains(t, shown, notifications.TypeNonconformity)
	require.NotContains(t, shown, notifications.TypeSensorAlert)
	require.Contains(t, shown, page+"/company")
	f = newHTTPSuiteFor(t, "v0.10-core")
	f.user("clerk", company, "org.edit")
	c = f.signIn("clerk")
	require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, page, nil, nil).Code)
	require.NotContains(t, c.do(http.MethodGet, "/settings", nil, nil).Body.String(), page)
	require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, notifications.Inbox, nil, nil).Code)
	require.NotContains(t, c.do(http.MethodGet, "/settings", nil, nil).Body.String(), `href="`+notifications.Inbox+`"`)
}

// TestAllNoticesOfSomebody are on a page: those that they have not read, those that they have, and the older ones.
func TestAllNoticesOfSomebody(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	reader, other := f.user("reader", company, "cmms.work_order.view"), f.user("other", company, "cmms.work_order.view")
	f.exec(`INSERT INTO notifications(recipient_id,type,title,body,url,created_at) SELECT $1,'work_orders_due','N-'||LPAD(g::text,2,'0'),'','/cmms/work-orders',NOW()-g*INTERVAL '1 hour' FROM generate_series(1,60) g`, reader)
	secret := f.id(`INSERT INTO notifications(recipient_id,type,title,body,url) VALUES($1,'x','Rahasia','','/x') RETURNING id`, other)
	first := f.id(`INSERT INTO notifications(recipient_id,type,title,body,url) VALUES($1,'x','Judul / Title',$2,'javascript:alert(1)') RETURNING id`, reader, "W-1 <b>\nDitugaskan / Assigned")
	c := f.signIn("reader")
	shows := func(path string, want ...string) string {
		t.Helper()
		w := c.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		body := w.Body.String()
		for _, text := range want {
			require.Contains(t, body, text)
		}
		require.NotContains(t, body, "Rahasia")
		require.NotContains(t, body, "javascript:")
		return body
	}
	page := shows("/notices", "61 not read yet", "Judul / Title", "<p>W-1 &lt;b&gt;</p><p>Ditugaskan / Assigned</p>", ">N-49<", `href="/cmms/work-orders" data-notification-id="`)
	require.NotContains(t, page, ">N-50<")
	require.Contains(t, page, `href="/notices">Semua notifikasi / All notices`, "the bell leads there")
	older := fmt.Sprintf("/notices?show=&amp;before=%d", f.id(`SELECT id FROM notifications WHERE recipient_id=$1 AND title='N-49'`, reader))
	require.Contains(t, page, older)
	page = shows(strings.ReplaceAll(older, "&amp;", "&"), ">N-50<", ">N-60<", "Newest")
	require.NotContains(t, page, ">N-49<")
	require.NotContains(t, page, "Older")
	require.NotContains(t, shows(fmt.Sprintf("/notices?before=%d", secret)), ">N-", "a place among those of somebody else is none")

	w := c.do(http.MethodPost, "/notices/read", url.Values{"id": {fmt.Sprint(first)}, "show": {"UNREAD"}}, nil)
	require.Equal(t, "/notices?show=UNREAD", w.Header().Get("Location"))
	require.NotContains(t, shows("/notices?show=UNREAD", "60 not read yet", ">N-01<"), "Judul")
	require.NotContains(t, shows("/notices?show=READ", "Judul"), ">N-01<")
	c.do(http.MethodPost, "/notices/read", url.Values{"id": {fmt.Sprint(secret)}}, nil)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM notifications WHERE id=$1 AND read_at IS NOT NULL`, secret))
	for _, wrong := range []url.Values{nil, {"id": {"abc"}}, {"id": {"abc"}, "all": {"yes"}}, {"id": {"-1"}}, {"all": {"no"}}} {
		require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/notices/read", wrong, nil).Code, wrong)
	}
	shows("/notices?show=UNREAD", "60 not read yet")
	form, ok := formTo(t, shows("/notices"), "/notices/read")
	require.True(t, ok)
	require.Equal(t, "yes", form.Get("all"), "the button of the page")
	c.do(http.MethodPost, "/notices/read", form, nil)
	shows("/notices?show=UNREAD", "Everything has been read", "No notices")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM notifications WHERE id=$1 AND read_at IS NOT NULL`, secret))
}

// TestTheWorkerSaysWhoIsLeftOut: whoever manages something for one branch only does not hear of what nobody has.
func TestTheWorkerSaysWhoIsLeftOut(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, _, _ := d.company("A")
	before, err := d.teller.InOneBranch(t.Context())
	require.NoError(t, err)
	d.user("chief", company, "qms.ncr.view", "qms.ncr.manage")
	branch := d.user("branch", company, "qms.ncr.view", "qms.ncr.manage")
	d.exec(`UPDATE rbac_user_role_assignments SET branch_id=$1 WHERE user_id=$2`, d.id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, company, "B"+d.suffix), branch)
	after, err := d.teller.InOneBranch(t.Context())
	require.NoError(t, err)
	require.Equal(t, before+1, after)
	var log strings.Builder
	require.NoError(t, jobs.HandleNoticesDaily(slog.New(slog.NewTextHandler(&log, nil)), d.teller)(t.Context(), asynq.NewTask(jobs.TaskNoticesDaily, nil)))
	require.Contains(t, log.String(), "one branch only")
}

// TestTenThousandThingsAreOneNotice: on the first day, or after an import, nobody gets thousands of them, and the worker is
// done within seconds.
func TestTenThousandThingsAreOneNotice(t *testing.T) {
	d := newDesk(newHTTPSuiteFor(t, "full"), app.ReleaseProfileFull)
	company, _, _ := d.company("A")
	boss := d.user("boss", company, "org.edit")
	mechanic := d.user("mechanic", company, "cmms.work_order.view")
	for i := range 10 {
		d.user(fmt.Sprint("chief", i), company, "cmms.work_order.view", "cmms.work_order.close", "qms.ncr.view", "qms.ncr.manage")
	}
	d.exec(`INSERT INTO work_orders(company_id,number,title,requester_id,created_by,assignee_id,planned_end,created_at) SELECT $1,'W-'||LPAD(g::text,5,'0'),'x',$2,$2,CASE WHEN g%2=0 THEN $3::bigint END,NOW(),NOW()-g*INTERVAL '1 second' FROM generate_series(1,10000) g`, company, boss, mechanic)
	d.exec(`INSERT INTO ncrs(company_id,number,title,detected_by,created_by,status,updated_at,target_closure_date) SELECT $1,'N-'||g,'x',$2,$2,CASE WHEN g%2=0 THEN 'OPEN' ELSE 'UNDER_REVIEW' END,NOW()-INTERVAL '1 day',CURRENT_DATE FROM generate_series(1,10000) g`, company, boss)
	began := time.Now()
	d.soon()
	d.daily(time.Now())
	require.Less(t, time.Since(began), time.Minute, "a few seconds on a machine that has nothing else to do; not one that grows with the square")
	t.Logf("first run %s", time.Since(began))
	d.hears("mechanic", "W-00002 · x | W-00004 · x | W-00006 · x | W-00008 · x | W-00010 · x | (+4995)", "work_orders_due: ")
	d.hears("chief0", "(+4995)", "(+9995)", "work_orders_due: ", "nonconformities_due: ")
	d.hears("chief9", "(+4995)", "(+9995)", "work_orders_due: ", "nonconformities_due: ")
	d.exec(`INSERT INTO work_orders(company_id,number,title,requester_id,created_by,assignee_id) VALUES($1,'New','x',$2,$2,$3)`, company, boss, mechanic)
	began = time.Now()
	d.soon()
	d.daily(time.Now())
	t.Logf("second run %s", time.Since(began))
	d.hears("mechanic", "New · x | Ditugaskan kepada Anda")
	d.hears("chief0")
	d.hears("boss")
}
