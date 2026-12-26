//go:build integration

package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// council is a factory with people who decide: a lead and a deputy for the first step, and quality for the second.
type council struct {
	*factory
	leader, deputy, quality, keeper *sweepClient
	leaderID                        int64
}

func newCouncil(t *testing.T, profile string) *council {
	f := &council{factory: newFactory(t, profile)}
	f.setUp()
	const decide = "mrp.quality.approve"
	f.leaderID = f.user("lead", f.company, "mrp.view", decide)
	f.works(f.user("deputy", f.company, "mrp.view", decide), f.company, f.id(`SELECT id FROM roles WHERE name=$1`, f.named("lead")))
	f.user("quality", f.company, "mrp.view", decide)
	f.user("keeper", f.company, "mrp.policy.manage")
	f.leader, f.deputy, f.quality, f.keeper = f.signIn("lead"), f.signIn("deputy"), f.signIn("quality"), f.signIn("keeper")
	return f
}

// named is the name of the role that a person of the suite has.
func (f *council) named(who string) string { return who + "-" + f.suffix }

// policy wants an event decided by a lead, with a file or a reference, and then by quality, with a file.
func (f *council) policy(event string) url.Values {
	return url.Values{"event": {event}, "name": {"Pintu " + event}, "active": {"true"}, "timeout_hours": {"0"}, "on_timeout": {"WAIT"}, "retention_days": {"0"}, "seen": {f.seen(event)},
		"step_name": {"Produksi", "Mutu", "", "", ""}, "step_evidence": {"ANY", "FILE", "NONE", "NONE", "NONE"}, "step_role_1": {f.named("lead")}, "step_role_2": {f.named("quality")}}
}

func (f *council) seen(event string) string {
	return f.text(`SELECT COALESCE((SELECT MD5(p::text) FROM mrp_decision_policies p WHERE company_id=$1 AND event=$2),'')`, f.company, event)
}

func (f *council) wants(event string, change ...string) {
	f.t.Helper()
	form := f.policy(event)
	for i := 0; i < len(change); i += 2 {
		form.Set(change[i], change[i+1])
	}
	f.tells(f.keeper, "/mrp/decision-policies", form, "The policy was saved")
}

// sends posts a form with a file, as a browser does.
func (f *council) sends(c *sweepClient, path string, fields url.Values, name, content string) (int, string) {
	f.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	fields.Set("csrf_token", c.csrf)
	for field, values := range fields {
		for _, value := range values {
			require.NoError(f.t, form.WriteField(field, value))
		}
	}
	part, err := form.CreateFormFile("file", name)
	require.NoError(f.t, err)
	_, _ = part.Write([]byte(content))
	require.NoError(f.t, form.Close())
	w := c.sendAs(form.FormDataContentType(), http.MethodPost, path, body.String())
	if to := w.Header().Get("Location"); w.Code == http.StatusSeeOther {
		return w.Code, f.page(c, to)
	}
	return w.Code, w.Body.String()
}

// asks for a decision and returns its address.
func (f *council) asks(c *sweepClient, event, record string) string {
	f.t.Helper()
	f.tells(c, "/mrp/decisions/ask", url.Values{"event": {event}, "record": {record}, "note": {"please"}}, "The decision was asked for")
	return fmt.Sprintf("/mrp/decisions/%d", f.id(`SELECT MAX(id) FROM mrp_decisions WHERE company_id=$1`, f.company))
}

func (f *council) voteFor(step, outcome, reason string) url.Values {
	return url.Values{"step": {step}, "outcome": {outcome}, "reason": {reason}, "reauth_token": {suitePassword}}
}

// approved takes both steps of a decision.
func (f *council) approved(at string) {
	f.t.Helper()
	first := f.voteFor("1", "approve", "")
	first.Set("reference", "REP-1")
	f.tells(f.leader, at+"/vote", first, "the next one waits")
	code, said := f.sends(f.quality, at+"/vote", f.voteFor("2", "approve", "measured"), "report.txt", "0.4 mm")
	require.Equal(f.t, http.StatusSeeOther, code, said)
	require.Contains(f.t, said, "production can go on")
}

func (f *council) draft() (id int64, number, path string) {
	f.t.Helper()
	f.tells(f.c, "/mrp/work-orders", url.Values{"product_id": {fmt.Sprint(f.table)}, "planned_qty": {"3"}, "warehouse_id": {fmt.Sprint(f.store)}}, "The production order was created")
	id = f.id(`SELECT MAX(id) FROM mrp_work_orders WHERE company_id=$1`, f.company)
	return id, f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, id), fmt.Sprintf("/mrp/work-orders/%d", id)
}

// TestAnOrderWaitsForItsDecision goes from the policy to the released order, and past a refusal.
func TestAnOrderWaitsForItsDecision(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	require.Contains(t, f.page(f.c, "/mrp/decisions"), "asks for no decisions")

	// The page of the policies.
	require.Equal(t, http.StatusForbidden, f.c.do(http.MethodGet, "/mrp/decision-policies", nil, nil).Code, "who manages production does not say who decides")
	require.Equal(t, http.StatusForbidden, f.c.do(http.MethodPost, "/mrp/decision-policies", f.policy("ORDER_RELEASE"), nil).Code)
	require.Contains(t, f.page(f.keeper, "/mrp/decision-policies?event=ORDER_RELEASE"), "Step 5")
	for want, change := range map[string][2]string{"There is no such role": {"step_role_2", "nobody"}, "Choose who decides the step Mutu": {"step_role_2", ""}, "Enter after how many hours": {"on_timeout", "LAPSE"}, "Give the decision a name": {"name", " "}, "Write hours and days as whole numbers": {"retention_days", "1.5"}, "Choose the event": {"event", "LUNCH"}} {
		form := f.policy("ORDER_RELEASE")
		if form.Set(change[0], change[1]); change[1] == "" {
			form.Del(change[0])
		}
		code, said := f.keeper.tell("/mrp/decision-policies", form)
		require.Equal(t, http.StatusBadRequest, code, want)
		require.Contains(t, said, want)
		if change[0] != "event" {
			require.Contains(t, said, `value="Produksi"`, "what was typed stays")
		}
	}
	require.Zero(t, f.id(`SELECT COUNT(*) FROM mrp_decision_policies WHERE company_id=$1`, f.company))
	f.wants("ORDER_RELEASE")
	stale := f.policy("ORDER_RELEASE")
	stale.Set("seen", "")
	f.tells(f.keeper, "/mrp/decision-policies", stale, "Somebody else has just changed this policy")
	overview := f.page(f.keeper, "/mrp/decision-policies")
	require.Contains(t, overview, "Pintu ORDER_RELEASE")
	require.Contains(t, overview, "2 people", "the lead and the deputy")

	// Nothing is released before the decision, and whoever may release asks for it, by the number of the order.
	order, number, path := f.draft()
	f.tells(f.c, path+"/release", nil, "This needs the decision Pintu ORDER_RELEASE")
	require.Equal(t, http.StatusBadRequest, f.c.sendJSON(http.MethodPost, path+"/release", "{}").Code, "programs wait, too")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Ask for the decision")
	require.NotContains(t, f.page(f.reader, path+"/dispatch"), "Ask for the decision")
	ask := url.Values{"event": {"ORDER_RELEASE"}, "record": {number}}
	require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, "/mrp/decisions/ask", ask, nil).Code)
	require.Equal(t, http.StatusForbidden, f.reader.do(http.MethodPost, "/mrp/decisions/ask", ask, nil).Code)
	f.tells(f.stranger, "/mrp/decisions/ask", ask, "That number was not found")
	code, said := f.c.tell("/mrp/decisions/ask", url.Values{"event": {"ORDER_RELEASE"}, "record": {fmt.Sprint(order)}, "note": {"in a hurry"}})
	require.Equal(t, http.StatusBadRequest, code, "the id of a row is no number")
	require.Contains(t, said, "in a hurry")
	at := f.asks(f.c, "ORDER_RELEASE", strings.ToLower(number))
	f.tells(f.c, "/mrp/decisions/ask", ask, "is still waiting")
	f.tells(f.c, path+"/release", nil, "The decision Pintu ORDER_RELEASE is still waiting: Produksi")

	// Whoever asked takes no part, whatever roles they have; a step belongs to its role.
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r,permissions p WHERE r.name=$1 AND p.name='mrp.quality.approve'`, f.named("boss"))
	for _, role := range []string{"lead", "quality"} {
		f.works(f.boss, f.company, f.id(`SELECT id FROM roles WHERE name=$1`, f.named(role)))
	}
	f.tells(f.c, at+"/vote", f.voteFor("1", "approve", ""), "Whoever asks for a decision does not take part in it")
	require.NotContains(t, f.page(f.c, at), `name="reauth_token"`)
	require.Contains(t, f.page(f.leader, "/mrp/decisions"), "Waits for you")
	require.NotContains(t, f.page(f.quality, "/mrp/decisions"), "Waits for you")
	f.tells(f.quality, at+"/vote", f.voteFor("1", "approve", ""), "This step is decided by the role "+f.named("lead"))
	require.Equal(t, http.StatusForbidden, f.operator.do(http.MethodPost, at+"/vote", f.voteFor("1", "approve", ""), nil).Code)
	for _, address := range []string{at, at + "/evidence/1"} {
		require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodGet, address, nil, nil).Code)
	}
	require.Equal(t, http.StatusNotFound, f.stranger.do(http.MethodPost, at+"/withdraw", nil, nil).Code)

	f.tells(f.leader, at+"/vote", f.voteFor("1", "approve", ""), "This step needs a file or a reference")
	wrong := f.voteFor("1", "approve", "")
	wrong.Set("reference", "REP-7")
	wrong.Set("reauth_token", "something else")
	f.tells(f.leader, at+"/vote", wrong, "reauthentication failed")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM mrp_decision_evidence WHERE company_id=$1`, f.company), "nothing of a vote that failed")
	wrong.Set("reauth_token", suitePassword)
	f.tells(f.leader, at+"/vote", wrong, "This step was approved; the next one waits")
	f.tells(f.c, path+"/release", nil, "is still waiting: Mutu")
	f.works(f.leaderID, f.company, f.id(`SELECT id FROM roles WHERE name=$1`, f.named("quality")))
	f.tells(f.leader, at+"/vote", f.voteFor("2", "approve", ""), "One person decides one step only")

	// The second step takes a file, which cannot be changed. It is refused, and that has a way out.
	f.tells(f.c, at+"/evidence", url.Values{}, "Choose a file or write a reference")
	f.tells(f.reader, at+"/evidence", url.Values{"reference": {"mine"}}, "Forbidden")
	f.tells(f.c, at+"/evidence", url.Values{"reference": {"REP-8"}}, "The evidence was saved")
	f.tells(f.quality, at+"/vote", f.voteFor("2", "approve", ""), "This step needs a file")
	code, said = f.sends(f.c, at+"/evidence", url.Values{}, "Ukuran & cat.txt", "too thin")
	require.Equal(t, http.StatusSeeOther, code, said)
	file := f.quality.do(http.MethodGet, fmt.Sprintf("%s/evidence/%d", at, f.id(`SELECT MAX(id) FROM mrp_decision_evidence WHERE company_id=$1`, f.company)), nil, nil)
	require.Equal(t, "too thin", file.Body.String())
	require.Contains(t, file.Header().Get("Content-Disposition"), "attachment")
	f.tells(f.quality, at+"/vote", f.voteFor("2", "refuse", ""), "Write why it is refused")
	f.tells(f.quality, at+"/vote", f.voteFor("2", "refuse", "too thin"), "It was refused")
	f.tells(f.c, path+"/release", nil, "was refused: too thin")
	f.tells(f.leader, at+"/vote", f.voteFor("2", "approve", ""), "This decision is closed")
	require.Contains(t, f.page(f.c, at), "Ask again")

	at = f.asks(f.c, "ORDER_RELEASE", number)
	f.approved(at)
	f.tells(f.c, "/mrp/decisions/ask", ask, "This decision has been approved")

	// It was about three tables. For four somebody has to decide again, and so if that changes while they do.
	change := func(quantity int) {
		f.exec(`UPDATE mrp_work_orders SET planned_qty=$2,updated_at=CLOCK_TIMESTAMP() WHERE id=$1`, order, quantity)
	}
	change(4)
	f.tells(f.c, path+"/release", nil, "It has changed since the decision Pintu ORDER_RELEASE")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Changed since it was approved")
	at = f.asks(f.c, "ORDER_RELEASE", number)
	change(5)
	late := f.voteFor("1", "approve", "")
	late.Set("reference", "REP-9")
	f.tells(f.leader, at+"/vote", late, "It has changed since the decision was asked for")
	f.tells(f.leader, at+"/vote", f.voteFor("1", "refuse", "five?"), "It was refused")
	f.approved(f.asks(f.c, "ORDER_RELEASE", number))
	f.tells(f.c, path+"/release", nil, "The production order was released")
	require.Equal(t, "RELEASED", f.text(`SELECT status FROM mrp_work_orders WHERE id=$1`, order))

	// Every vote is a signature over the order, and in the log.
	const yes = "Approve: Pintu ORDER_RELEASE, 1/2 Produksi | Approve: Pintu ORDER_RELEASE, 2/2 Mutu: measured"
	require.Equal(t, "Approve: Pintu ORDER_RELEASE, 1/2 Produksi | Reject: Pintu ORDER_RELEASE, 2/2 Mutu: too thin | "+yes+" | Reject: Pintu ORDER_RELEASE, 1/2 Produksi: five? | "+yes,
		f.text(`SELECT STRING_AGG(s.meaning,' | ' ORDER BY s.id) FROM mrp_electronic_signatures s JOIN mrp_decision_votes v ON v.signature_id=s.id WHERE s.company_id=$1 AND s.record_type='WORK_ORDER' AND s.record_id=$2`, f.company, order))
	log := f.page(f.c, "/mrp/decisions/audit?record="+number)
	for _, event := range []string{"DECISION_ASKED", "DECISION_EVIDENCE", "DECISION_STEP_REFUSED", "too thin"} {
		require.Contains(t, log, event)
	}
	for _, change := range []string{`UPDATE mrp_decision_evidence SET reference='other' WHERE company_id=$1 AND reference<>''`, `DELETE FROM mrp_decision_evidence WHERE company_id=$1`, `UPDATE mrp_decision_votes SET reason='' WHERE company_id=$1`, `DELETE FROM mrp_decision_votes WHERE company_id=$1`,
		`INSERT INTO mrp_decision_evidence(decision_id,company_id,step,reference,added_by) SELECT id,company_id,step,'late',asked_by FROM mrp_decisions WHERE company_id=$1`} {
		_, err := f.pool.Exec(t.Context(), change, f.company)
		require.Error(t, err, change)
	}
	// An open one goes on only with its votes, whoever writes to the table.
	_, other, _ := f.draft()
	f.asks(f.c, "ORDER_RELEASE", other)
	for _, change := range []string{`UPDATE mrp_decisions SET status='APPROVED',closed_at=NOW() WHERE company_id=$1 AND status='OPEN'`, `UPDATE mrp_decisions SET status='REFUSED',closed_at=NOW() WHERE company_id=$1 AND status='OPEN'`, `UPDATE mrp_decisions SET step=2 WHERE company_id=$1 AND status='OPEN'`,
		`INSERT INTO mrp_decisions(company_id,event,work_order_id,record_hash,rule,asked_by,status,closed_at) SELECT company_id,'ORDER_CLOSE',work_order_id,'x',rule,asked_by,'APPROVED',NOW() FROM mrp_decisions WHERE company_id=$1 AND status='OPEN'`,
		`UPDATE mrp_decisions SET status='OPEN',closed_at=NULL WHERE company_id=$1`, `DELETE FROM mrp_decisions WHERE company_id=$1`} {
		_, err := f.pool.Exec(t.Context(), change, f.company)
		require.ErrorContains(t, err, "a decision about production", change)
	}
}

// TestRecipesReceiptsAndClosingWait: each event waits for its own decision.
func TestRecipesReceiptsAndClosingWait(t *testing.T) {
	f := newCouncil(t, "v0.11-finance")
	for _, event := range []string{"BOM_APPROVE", "ORDER_RECEIVE", "ORDER_CLOSE"} {
		f.wants(event)
	}
	recipe := f.id(`SELECT id FROM mrp_boms WHERE company_id=$1`, f.company)
	approve, name := fmt.Sprintf("/mrp/boms/%d/approve", recipe), "TABLE"+f.suffix+" v1"
	reason := url.Values{"change_reason": {"agreed"}}
	f.tells(f.c, approve, reason, "This needs the decision Pintu BOM_APPROVE")
	require.Contains(t, f.page(f.c, fmt.Sprintf("/mrp/boms?product_id=%d", f.table)), "Ask for the decision")
	f.approved(f.asks(f.c, "BOM_APPROVE", name))
	f.tells(f.c, approve, reason, "The recipe was approved")

	f.receives(f.leg, "", 0, 20, 10)
	f.receives(f.paint, "P", 90, 1, 10)
	order, path := f.order("3") // nobody has to decide about its release
	number := f.text(`SELECT number FROM mrp_work_orders WHERE id=$1`, order)
	f.tells(f.operator, path+"/materials/issue", f.issues(path, "6", "0.3", ""), "The material was issued")
	receipt := func(quantity string) url.Values {
		return url.Values{"quantity": {quantity}, "idempotency_key": {key()}}
	}
	f.tells(f.operator, path+"/complete", receipt("1"), "This needs the decision Pintu ORDER_RECEIVE")
	at := f.asks(f.operator, "ORDER_RECEIVE", number)

	// Two people decide the same step at the same moment: one of them does.
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(t.Context(), `SELECT 1 FROM mrp_work_orders WHERE id=$1 FOR UPDATE`, order)
	require.NoError(t, err)
	codes := make(chan int, 2)
	for _, c := range []*sweepClient{f.leader, f.deputy} {
		vote := f.voteFor("1", "approve", "")
		vote.Set("reference", "REP-1")
		go func() { codes <- c.do(http.MethodPost, at+"/vote", vote, nil).Code }()
	}
	f.waitForLock()
	require.NoError(t, tx.Rollback(t.Context()))
	require.ElementsMatch(t, []int{http.StatusSeeOther, http.StatusBadRequest}, []int{<-codes, <-codes})
	require.Equal(t, "2 1 1", f.text(`SELECT d.step||' '||(SELECT COUNT(*) FROM mrp_decision_votes v WHERE v.decision_id=d.id)||' '||(SELECT COUNT(*) FROM mrp_decision_evidence e WHERE e.decision_id=d.id) FROM mrp_decisions d WHERE d.company_id=$1 ORDER BY id DESC LIMIT 1`, f.company))
	_, said := f.sends(f.quality, at+"/vote", f.voteFor("2", "approve", ""), "report.txt", "fine")
	require.Contains(t, said, "production can go on")

	// It holds for all goods of the order, though the order changes with each of them.
	f.tells(f.operator, path+"/complete", receipt("1"), "Saved")
	f.tells(f.operator, path+"/complete", receipt("1"), "Saved")
	closing := url.Values{"close": {"true"}, "leftover": {"returned"}}
	f.tells(f.c, path+"/complete", closing, "This needs the decision Pintu ORDER_CLOSE")
	at = f.asks(f.c, "ORDER_CLOSE", number)
	f.tells(f.operator, at+"/withdraw", nil, "Only whoever asked")
	f.tells(f.c, at+"/withdraw", nil, "The request was taken back")
	f.approved(f.asks(f.c, "ORDER_CLOSE", number))
	f.tells(f.c, path+"/complete", closing, "Saved")
	require.Equal(t, "CLOSED 2", f.text(`SELECT status||' '||TRIM_SCALE(completed_qty) FROM mrp_work_orders WHERE id=$1`, order))
	f.tells(f.c, "/mrp/decisions/ask", url.Values{"event": {"ORDER_CLOSE"}, "record": {number}}, "This cannot happen to it as it is now")

	// A draft that nobody wants is cancelled without a decision.
	_, _, unwanted := f.draft()
	f.tells(f.c, unwanted+"/complete", closing, "Saved")

	// A policy that is not in force any more keeps nothing waiting.
	f.wants("ORDER_RECEIVE", "active", "")
	_, next := f.order("1")
	f.tells(f.operator, next+"/materials/issue", f.issues(next, "2", "0.1", ""), "The material was issued")
	f.tells(f.operator, next+"/complete", receipt("1"), "Saved")
}

// TestTimeRunsOutForADecision: never into an approval.
func TestTimeRunsOutForADecision(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	ages := func(at string) {
		f.exec(`UPDATE mrp_decisions SET step_since=NOW()-INTERVAL '25 hours' WHERE id=$1`, strings.TrimPrefix(at, "/mrp/decisions/"))
	}
	f.wants("ORDER_RELEASE", "timeout_hours", "24", "on_timeout", "OTHERS", "other_role", f.named("quality"))
	_, number, path := f.draft()
	at := f.asks(f.c, "ORDER_RELEASE", number)
	vote := f.voteFor("1", "approve", "")
	vote.Set("reference", "REP-1")
	f.tells(f.quality, at+"/vote", vote, "This step is decided by the role")
	ages(at)
	f.tells(f.c, path+"/release", nil, "is still waiting")
	require.Contains(t, f.page(f.quality, at), "the other roles in the policy may decide as well")
	f.tells(f.quality, at+"/vote", vote, "the next one waits")
	f.tells(f.quality, at+"/vote", f.voteFor("2", "approve", ""), "One person decides one step only")

	f.wants("ORDER_RELEASE", "timeout_hours", "24", "on_timeout", "LAPSE")
	ages(at)
	f.tells(f.c, path+"/release", nil, "is still waiting") // by the policy of the time when it was asked for
	f.tells(f.c, at+"/withdraw", nil, "The request was taken back")
	at = f.asks(f.c, "ORDER_RELEASE", number)
	ages(at)
	f.tells(f.leader, at+"/vote", vote, "Its time has run out")
	f.tells(f.c, path+"/release", nil, "This needs the decision")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "out of time")
	again := f.asks(f.c, "ORDER_RELEASE", number)
	require.Equal(t, "LAPSED OPEN", f.text(`SELECT STRING_AGG(status,' ' ORDER BY id) FROM (SELECT * FROM mrp_decisions WHERE company_id=$1 ORDER BY id DESC LIMIT 2) d`, f.company))
	f.approved(again)
	f.tells(f.c, path+"/release", nil, "The production order was released")
}

// TestDecisionsAreKeptAsLongAsTheirPolicySays: and signatures and the log for ever.
func TestDecisionsAreKeptAsLongAsTheirPolicySays(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	tidy := func() {
		t.Helper()
		handle := jobs.HandleProductionDecisions(slog.New(slog.DiscardHandler), mrp.NewDecisionService(f.pool, nil), mrp.NewPlanningRunService(f.pool), f.boss)
		require.NoError(t, handle(t.Context(), asynq.NewTask(jobs.TaskProductionDecisions, nil)))
	}
	// ended has a decision that was asked for under a policy, and was taken so many days ago.
	ended := func(kept, outcome, days string) (decision, order int64) {
		t.Helper()
		f.wants("ORDER_RELEASE", "retention_days", kept)
		order, number, _ := f.draft()
		at := f.asks(f.c, "ORDER_RELEASE", number)
		if outcome == "approve" {
			f.approved(at)
		} else {
			vote := f.voteFor("1", outcome, "no")
			vote.Set("reference", "REP-1")
			f.tells(f.leader, at+"/vote", vote, "It was refused")
		}
		decision = f.id(`SELECT MAX(id) FROM mrp_decisions WHERE company_id=$1`, f.company)
		// Nobody can change it any more. Only time goes by.
		require.NoError(t, pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), `ALTER TABLE mrp_decisions DISABLE TRIGGER keep_mrp_decision; UPDATE mrp_decisions SET closed_at=NOW()-INTERVAL '`+days+` days' WHERE id=`+fmt.Sprint(decision)+`; ALTER TABLE mrp_decisions ENABLE TRIGGER keep_mrp_decision`)
			return err
		}))
		return decision, order
	}
	there := func(id int64) string {
		return f.text(`SELECT (SELECT COUNT(*) FROM mrp_decisions WHERE id=$1)||' '||(SELECT COUNT(*) FROM mrp_decision_votes WHERE decision_id=$1)||' '||(SELECT COUNT(*) FROM mrp_decision_evidence WHERE decision_id=$1)`, id)
	}
	const whole, gone = "1 1 1", "0 0 0"
	always, _ := ended("0", "refuse", "400")
	promised, _ := ended("365", "refuse", "40")
	old, _ := ended("30", "refuse", "40")
	recent, _ := ended("30", "refuse", "20")
	protects, order := ended("30", "approve", "40")
	f.wants("ORDER_RELEASE", "active", "", "retention_days", "30")
	signatures := func() int64 {
		return f.id(`SELECT COUNT(*) FROM mrp_electronic_signatures WHERE company_id=$1`, f.company)
	}
	events := func() int64 { return f.id(`SELECT COUNT(*) FROM mrp_audit_events WHERE company_id=$1`, f.company) }
	signed, logged := signatures(), events()
	tidy()
	require.Equal(t, whole, there(old), "no policy is in force")

	f.wants("ORDER_RELEASE", "retention_days", "0")
	tidy()
	require.Equal(t, whole, there(old), "for ever")

	f.wants("ORDER_RELEASE", "retention_days", "30")
	tidy()
	require.Equal(t, gone, there(old))
	require.Equal(t, whole+", 1 2 2, "+whole+", "+whole, there(recent)+", "+there(protects)+", "+there(promised)+", "+there(always), "too early, still in use, promised for longer, and for ever")
	require.Equal(t, signed, signatures())
	require.Equal(t, logged+3, events(), "two changes of the policy and one removal")
	require.Equal(t, "1", f.text(`SELECT detail->>'evidence' FROM mrp_audit_events WHERE company_id=$1 AND event_type='DECISION_REMOVED'`, f.company))

	// What an approval protects is over: the days begin with the end of the order.
	f.exec(`UPDATE mrp_work_orders SET status='CANCELLED',updated_at=NOW()-INTERVAL '10 days' WHERE id=$1`, order)
	tidy()
	require.Equal(t, "1 2 2", there(protects))
	f.exec(`UPDATE mrp_work_orders SET updated_at=NOW()-INTERVAL '31 days' WHERE id=$1`, order)
	tidy()
	require.Equal(t, gone, there(protects))
	tidy()
	require.Equal(t, signed, signatures())
	require.Equal(t, whole, there(always))
}

// TestWhatIsReleasedIsWhatWasDecided: a draft gets its recipe and its steps when it is released. The decision is about
// them, too.
func TestWhatIsReleasedIsWhatWasDecided(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	f.wants("ORDER_RELEASE")
	revise := func(version, legs string) {
		t.Helper()
		f.tells(f.c, fmt.Sprintf("/mrp/boms/%d/revisions", f.id(`SELECT MAX(id) FROM mrp_boms WHERE company_id=$1`, f.company)), url.Values{"version": {version}, "effective_from": {shared.BusinessToday().Format(time.DateOnly)}, "change_reason": {"because"}, "scrap_pct": {"0"},
			"line_product": {f.label(f.leg)}, "line_quantity": {legs}, "line_scrap_pct": {"0"}}, "The revision was saved as a draft")
		f.approve(version)
	}
	released := func(order int64) string {
		return f.text(`SELECT o.status||' '||b.version||' '||r.version FROM mrp_work_orders o JOIN mrp_boms b ON b.id=o.bom_id JOIN mrp_routings r ON r.id=o.routing_id WHERE o.id=$1`, order)
	}
	order, number, path := f.draft()
	at := f.asks(f.c, "ORDER_RELEASE", number)
	require.Contains(t, f.page(f.leader, at), ">v1, v1<")
	f.approved(at)
	revise("v2", "3")
	f.tells(f.c, path+"/release", nil, "or its recipe or steps have")
	require.Contains(t, f.page(f.c, path+"/dispatch"), "Changed since it was approved")
	at = f.asks(f.c, "ORDER_RELEASE", number)
	require.Contains(t, f.page(f.leader, at), ">v2, v1<")

	// It changes while they decide.
	steps := url.Values{"product_id": {fmt.Sprint(f.table)}, "code": {f.text(`SELECT code FROM mrp_routings WHERE company_id=$1`, f.company)}, "version": {"w2"}, "step_name": {"Semua"}, "step_work_center_id": {f.text(`SELECT id::text FROM mrp_work_centers WHERE company_id=$1`, f.company)}, "step_setup_minutes": {"0"}, "step_run_minutes": {"5"}, "step_per_piece": {"true"}, "step_yield_pct": {"100"}}
	f.tells(f.c, "/mrp/routings", steps, "The steps were saved")
	vote := f.voteFor("1", "approve", "")
	vote.Set("reference", "REP-1")
	f.tells(f.leader, at+"/vote", vote, "or its recipe or steps have")
	f.tells(f.leader, at+"/vote", f.voteFor("1", "refuse", "other steps"), "It was refused")
	f.approved(f.asks(f.c, "ORDER_RELEASE", number))
	f.tells(f.c, path+"/release", nil, "The production order was released")
	require.Equal(t, "RELEASED v2 w2", released(order))
	require.Equal(t, "v2 w2 3", f.text(`SELECT x.snapshot#>>'{release,recipe,version}'||' '||(x.snapshot#>>'{release,steps,version}')||' '||TRIM_SCALE((x.snapshot#>>'{release,recipe,lines,0,quantity}')::numeric) FROM mrp_electronic_signatures s JOIN mrp_record_snapshots x ON x.id=s.snapshot_id WHERE s.company_id=$1 ORDER BY s.id DESC LIMIT 1`, f.company), "and people have signed them")

	// A recipe that begins later changes nothing about an order that starts before.
	order, number, path = f.draft()
	f.approved(f.asks(f.c, "ORDER_RELEASE", number))
	f.tells(f.c, fmt.Sprintf("/mrp/boms/%d/revisions", f.id(`SELECT MAX(id) FROM mrp_boms WHERE company_id=$1`, f.company)), url.Values{"version": {"v3"}, "effective_from": {shared.BusinessToday().AddDate(0, 0, 9).Format(time.DateOnly)}, "change_reason": {"because"}, "scrap_pct": {"0"},
		"line_product": {f.label(f.leg)}, "line_quantity": {"5"}, "line_scrap_pct": {"0"}}, "The revision was saved as a draft")
	f.approve("v3")
	f.tells(f.c, path+"/release", nil, "The production order was released")
	require.Equal(t, "RELEASED v2 w2", released(order))
}

// TestWhoMadeItDoesNotDecide, also if a colleague asks.
func TestWhoMadeItDoesNotDecide(t *testing.T) {
	f := newCouncil(t, "full")
	f.wants("BOM_APPROVE")
	f.wants("ORDER_RELEASE")
	f.user("colleague", f.company, "mrp.manage")
	colleague := f.signIn("colleague")
	f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r,permissions p WHERE r.name=$1 AND p.name='mrp.quality.approve'`, f.named("boss"))
	f.works(f.boss, f.company, f.id(`SELECT id FROM roles WHERE name=$1`, f.named("lead")))
	vote := f.voteFor("1", "approve", "")
	vote.Set("reference", "REP-1")
	at := f.asks(colleague, "BOM_APPROVE", "TABLE"+f.suffix+" v1")
	f.tells(f.c, at+"/vote", vote, "Whoever made this order or recipe does not take part")
	f.approved(at)
	f.approve("v1")
	_, number, _ := f.draft()
	at = f.asks(colleague, "ORDER_RELEASE", number)
	f.tells(f.c, at+"/vote", vote, "Whoever made this order or recipe does not take part")
	require.NotContains(t, f.page(f.c, "/mrp/decisions"), "Waits for you")
	f.approved(at)
}

// TestADecisionThatNobodyNeedsEnds: what has been cancelled, or has happened without it, waits for nobody.
func TestADecisionThatNobodyNeedsEnds(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	f.wants("ORDER_RELEASE")
	_, number, path := f.draft()
	at := f.asks(f.c, "ORDER_RELEASE", number)
	require.Contains(t, f.page(f.leader, "/mrp/decisions"), "Waits for you")
	f.tells(f.c, path+"/complete", url.Values{"close": {"true"}}, "Saved")
	require.NotContains(t, f.page(f.leader, "/mrp/decisions"), number)
	require.Contains(t, f.page(f.leader, at), "Taken back")
	require.Equal(t, "CANCELLED", f.text(`SELECT detail->>'because' FROM mrp_audit_events WHERE company_id=$1 AND event_type='DECISION_WITHDRAWN'`, f.company))

	_, number, path = f.draft()
	f.asks(f.c, "ORDER_RELEASE", number)
	f.wants("ORDER_RELEASE", "active", "")
	f.tells(f.c, path+"/release", nil, "The production order was released")
	require.NotContains(t, f.page(f.leader, "/mrp/decisions"), number)
}

// TestCoreDoesNotWaitForDecisions, as nobody could take them there.
func TestCoreDoesNotWaitForDecisions(t *testing.T) {
	f := newFactory(t, "v0.10-core")
	f.setUp()
	for _, event := range []string{"BOM_APPROVE", "ORDER_RELEASE"} {
		f.exec(`INSERT INTO mrp_decision_policies(company_id,event,name,active,steps,updated_by) VALUES($1,$2,'Pintu',TRUE,'[{"name":"x","roles":["admin"],"evidence":"NONE"}]',$3)`, f.company, event, f.boss)
	}
	f.approve("v1")
	_, path := f.order("1")
	require.NotContains(t, f.page(f.c, path+"/dispatch"), "Pintu")
	require.Equal(t, http.StatusNotFound, f.c.do(http.MethodGet, "/mrp/decisions", nil, nil).Code)
	require.Equal(t, http.StatusNotFound, f.c.do(http.MethodPost, "/mrp/decisions/ask", nil, nil).Code)
}

// TestRecordsHaveTheirNumbers: the pages about signatures take and show what people call a record.
func TestRecordsHaveTheirNumbers(t *testing.T) {
	f := newCouncil(t, "full")
	f.approve("v1")
	order, number, _ := f.draft()
	f.exec(`INSERT INTO mrp_controlled_record_policies(company_id,record_type,requires_signature,active,approver_roles) SELECT $1,x,TRUE,TRUE,ARRAY[$2] FROM unnest(ARRAY['WORK_ORDER','BOM']) x`, f.company, f.named("lead"))
	gate := f.page(f.leader, "/mrp/gates/WORK_ORDER/status?record="+number)
	require.Contains(t, gate, ">"+number+"<")
	require.NotContains(t, gate, `name="record_id"`)
	require.Contains(t, f.page(f.leader, "/mrp/gates/BOM/status?record=table"+f.suffix+"+v1"), "v1:APPROVED")
	require.Contains(t, f.page(f.leader, fmt.Sprintf("/mrp/gates/WORK_ORDER/status?record=%d", order)), "Record not found")
	require.NotContains(t, f.page(f.stranger, "/mrp/gates/WORK_ORDER/status?record="+number), "Current record version")
	form := url.Values{"record_type": {"WORK_ORDER"}, "record": {"MO-0"}, "meaning": {"Approve"}, "reason": {"seen"}, "reauth_token": {suitePassword}}
	f.tells(f.leader, "/mrp/decisions", form, "That number was not found")
	form.Set("record", number)
	f.tells(f.leader, "/mrp/decisions", form, "Signature recorded for WORK_ORDER "+number)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM mrp_electronic_signatures WHERE company_id=$1 AND record_id=$2 AND record_type='WORK_ORDER'`, f.company, order))
	require.Contains(t, f.page(f.leader, "/mrp/decisions/audit"), ">"+number+"<")
}
