//go:build integration

package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement/sourcing"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// watchSuppliers does what the worker does once a day.
func (f *httpSuite) watchSuppliers(by int64) {
	f.t.Helper()
	repo := notifications.NewRepository(f.pool)
	notices, logger := notifications.NewDispatcher(notifications.NewService(repo), repo, nil, nil), slog.New(slog.DiscardHandler)
	require.NoError(f.t, jobs.HandleSupplierWatch(func(ctx context.Context, today time.Time) error {
		return sourcing.NewService(f.pool, nil).Watch(ctx, logger, notices, by, today)
	})(context.Background(), asynq.NewTask(jobs.TaskSupplierWatch, nil)))
}

// TestPeopleAreToldBeforeAContractEnds: once for each contract and last day, in its company, and what is over expires.
func TestPeopleAreToldBeforeAContractEnds(t *testing.T) {
	c := newContracting(t)
	other, _, _ := c.httpSuite.company("B")
	manager := c.user("manager", c.company, "procurement.contract.manage")
	c.user("reader", c.company, "procurement.contract.view")
	c.user("elsewhere", other, "procurement.contract.manage")
	told := func() string {
		return c.text(`SELECT COALESCE(STRING_AGG(u.name||' '||n.body,'; ' ORDER BY n.id),'nobody') FROM notifications n JOIN users u ON u.id=n.recipient_id WHERE n.type='contract_ends' AND u.email LIKE '%-'||$1||'@%' AND u.name NOT IN ('buyer','boss')`, c.suffix)
	}
	soon := c.active(url.Values{"effective_to": {c.day(30)}})
	c.active(url.Values{"effective_to": {c.day(31)}})
	c.active(url.Values{"effective_to": {""}})
	number := c.text(`SELECT number FROM supplier_contracts WHERE id=$1`, soon)
	c.exec(`UPDATE suppliers SET name='Other / Lain' WHERE id=$1`, c.supplier) // a page shows one side of a text in two languages
	c.watchSuppliers(manager)
	once := fmt.Sprintf("manager %s, Other/Lain: %s", number, c.day(30))
	require.Equal(t, once, told())
	page := c.text(`SELECT url FROM notifications WHERE recipient_id=$1`, manager)
	require.Equal(t, fmt.Sprintf("/procurement/contracts/%d?company=%d", soon, c.company), page)
	require.Equal(t, http.StatusOK, c.signIn("manager").do(http.MethodGet, page, nil, nil).Code)
	require.Contains(t, c.shows("/procurement/contracts?state=ENDING"), number)
	c.watchSuppliers(manager)
	require.Equal(t, once, told(), "and never again")
	// Another last day is told about again. One that another version follows is not.
	c.exec(`UPDATE supplier_contracts SET effective_to=effective_to-10 WHERE id=$1`, soon)
	c.watchSuppliers(manager)
	require.Equal(t, once+"; "+fmt.Sprintf("manager %s, Other/Lain: %s", number, c.day(20)), told())
	c.buyer.tell(fmt.Sprintf("/procurement/contracts/%d/versions", soon), nil)
	next := c.id(`SELECT id FROM supplier_contracts WHERE replaces_id=$1`, soon)
	_, saved := c.buyer.tell(fmt.Sprintf("/procurement/contracts/%d/edit", next), c.contract(url.Values{"effective_from": {c.day(15)}}))
	require.Contains(t, saved, "The contract was saved")
	c.step(c.buyer, next, "submit", nil)
	c.step(c.boss, next, "approve", nil)
	before := told()
	c.watchSuppliers(manager)
	require.Equal(t, before, told())
	require.NotContains(t, c.shows("/procurement/contracts?state=ENDING"), fmt.Sprintf(`/procurement/contracts/%d"`, soon))
	// Its last day still counts; the day after it is over.
	state := func() string { return c.text(`SELECT status FROM supplier_contracts WHERE id=$1`, soon) }
	c.exec(`UPDATE supplier_contracts SET effective_from=$2::date-5,effective_to=$2::date WHERE id=$1`, soon, c.today)
	c.watchSuppliers(manager)
	require.Equal(t, "ACTIVE", state())
	c.exec(`UPDATE supplier_contracts SET effective_to=$2::date-1 WHERE id=$1`, soon, c.today)
	c.watchSuppliers(manager)
	require.Equal(t, "EXPIRED", state())
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='supplier_contract' AND action='expire' AND entity_id=$1::text AND company_id=$2 AND actor_id=$3`, fmt.Sprint(soon), c.company, manager))
}

// TestSuppliersGetAScoreEachMonth: a scorecard comes from orders, receipts, returns, inspections and requests of the month
// before, says which, and is judged and published by people.
func TestSuppliersGetAScoreEachMonth(t *testing.T) {
	c := newContracting(t)
	month := time.Date(c.today.Year(), c.today.Month()-1, 1, 0, 0, 0, 0, time.UTC)
	product := c.id(`SELECT id FROM products WHERE sku=$1`, c.wire)
	buyer := c.id(`SELECT id FROM users WHERE email=$1`, c.email("buyer"))
	other, _, _ := c.httpSuite.company("B")
	_, stranger := c.everything("stranger", other)
	c.id(`INSERT INTO suppliers(code,name,company_id) VALUES('QUIET','Quiet',$1) RETURNING id`, c.company)
	reader := func(name string, permissions ...string) *sweepClient {
		c.user(name, c.company, permissions...)
		return c.signIn(name)
	}
	viewer, judge := reader("viewer", "procurement.supplier_rating.view"), reader("judge", "procurement.supplier_rating.view", "procurement.supplier_rating.create")

	// Orders of ten pieces: expected, approved and received on days of the month.
	ordered := func(number string, price, approved, expected int) int64 {
		id := c.id(`INSERT INTO pos(number,supplier_id,status,currency,company_id,expected_warehouse_id,approved_at,expected_date) VALUES($1,$2,'APPROVED','IDR',$3,$4,($5::date+$6::int+TIME '03:00') AT TIME ZONE 'UTC',$5::date+$7::int) RETURNING id`, number+c.suffix, c.supplier, c.company, c.warehouse, month, approved, expected)
		c.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,10,$3)`, id, product, price)
		return id
	}
	received := func(order int64, day, quantity int) int64 {
		id := c.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN'||$1::bigint||'-'||$3::int,$1,$2,$4,'POSTED',($5::date+$3::int-TIME '05:00') AT TIME ZONE 'UTC','',$6) RETURNING id`, order, c.supplier, day, c.warehouse, month, c.company)
		c.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,1)`, id, product, quantity)
		return id
	}
	sentBack := func(receipt int64, quantity int, status string) {
		id := c.id(`INSERT INTO goods_return_grns(number,company_id,supplier_id,grn_id,warehouse_id,return_date,status,reason,created_by) VALUES('RET'||$1::bigint||$5::text,$2,$3,$1,$4,CURRENT_DATE,$5::text::goods_return_grn_status,'x',$6) RETURNING id`, receipt, c.company, c.supplier, c.warehouse, status, buyer)
		c.exec(`INSERT INTO goods_return_grn_lines(goods_return_grn_id,grn_line_id,product_id,quantity_returned) SELECT $1,id,product_id,$3 FROM grn_lines WHERE grn_id=$2`, id, receipt, quantity)
	}
	ordered("BEFORE", 100, -20, -10)
	good, late, short := ordered("GOOD", 100, 0, 4), ordered("LATE", 110, 1, 9), ordered("SHORT", 110, 2, 14)
	ordered("NEXT", 100, 40, 45)
	c.exec(`UPDATE pos SET status='CANCELLED' WHERE id=$1`, ordered("CANCELLED", 900, 3, 5))
	ordered("HURRY", 100, 33, 20) // approved after the day: nobody could have kept to that
	fine := received(good, 4, 6)
	received(good, 3, 4)
	received(late, 9, 9)
	received(late, 10, 1) // in the night: in England it is still the day before
	bad := received(short, 13, 4)
	sentBack(fine, 3, "CONFIRMED")
	sentBack(fine, 3, "DRAFT")
	inspection := c.id(`INSERT INTO qms_inspections(company_id,name,reference_module,reference_id,status,created_by,updated_by) VALUES($1,'x','GRN',$2,'HOLD',$3,$3) RETURNING id`, c.company, bad, buyer)
	c.exec(`INSERT INTO qms_inspection_results(company_id,inspection_id,characteristic_name,is_conforming,created_by) VALUES($1,$2,'length',FALSE,$3)`, c.company, inspection, buyer)
	// The short one was dearer than the last time, and as dear as its contract allows.
	contract := c.active(url.Values{"price": {"100"}, "tolerance": {"10"}})
	c.exec(`UPDATE po_lines SET contract_line_id=(SELECT id FROM contract_price_lines WHERE contract_id=$2) WHERE po_id=$1`, short, contract)
	// One request was sent and not answered, one answered with a no by telephone, one with a price in the portal, one was
	// sent when it was over, and one never left.
	for number, status := range map[string][]string{"SILENT": {"SENT", "sales@supplier.test", "9"}, "NO": {"DECLINED", "", ""}, "PORTAL": {"SENT", "sales@supplier.test", "9"}, "TOOLATE": {"SENT", "sales@supplier.test", "11"}, "UNASKED": {"INVITED", "", ""}} {
		request := c.id(`INSERT INTO rfqs(company_id,number,status,currency,response_due_at,created_by) VALUES($1,$2,'ISSUED','IDR',$3::date+10,$4) RETURNING id`, c.company, number+c.suffix, month, buyer)
		c.exec(`INSERT INTO rfq_suppliers(rfq_id,supplier_id,status,sent_to,invited_at) VALUES($1,$2,$3,$4,$5::date+NULLIF($6,'')::int)`, request, c.supplier, status[0], status[1], month, status[2])
		if number == "PORTAL" {
			c.exec(`INSERT INTO portal_rfq_negotiations(company_id,rfq_id,supplier_id,proposed_price) VALUES($1,$2,$3,100)`, c.company, request, c.supplier)
		}
	}

	c.watchSuppliers(0)
	c.watchSuppliers(0)
	const list = "/procurement/scorecards"
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM supplier_scorecards WHERE company_id=$1`, c.company), "one, and none for the supplier without documents")
	id := c.id(`SELECT id FROM supplier_scorecards WHERE company_id=$1`, c.company)
	card := fmt.Sprintf("%s/%d", list, id)
	scores := func() string {
		return c.text(`SELECT CONCAT_WS(' ',status,orders,delivery_otif_score,delivery_otif_sample_size,quality_score,quality_sample_size,price_adherence_score,price_adherence_sample_size,rfq_responsiveness_score,rfq_responsiveness_sample_size,reviewer_assessment_score,overall_score) FROM supplier_scorecards WHERE id=$1`, id)
	}
	// Delivery: one of three. Quality: half of a receipt, three whole ones, and one that was refused. Price: two of three.
	// Together (33.33×35 + 70×25 + 66.67×20 + 66.67×10) / 90.
	require.Equal(t, "DRAFT 3 33.33 3 70.00 5 66.67 3 66.67 3 54.63", scores())
	page := viewer.do(http.MethodGet, card, nil, nil).Body.String()
	for _, said := range []string{"54,63", "From 3 orders", "GOOD" + c.suffix, "Complete after the expected day", "Not complete", "Not conforming at inspection", "Partly sent back", "Some lines were dearer", "SILENT" + c.suffix, "Did not answer", "None yet"} {
		require.Contains(t, page, said)
	}
	require.NotContains(t, page, "UNASKED"+c.suffix)
	require.NotContains(t, page, "TOOLATE"+c.suffix)
	require.NotContains(t, page, "HURRY"+c.suffix)
	require.NotContains(t, page, card+"/", "who may only look gets no form")
	require.Contains(t, viewer.do(http.MethodGet, list+"?month="+month.Format("2006-01"), nil, nil).Body.String(), card+`"`)
	require.NotContains(t, viewer.do(http.MethodGet, list+"?state=PUBLISHED", nil, nil).Body.String(), card+`"`)
	was := func(more url.Values) url.Values {
		form := url.Values{"was": {c.text(`SELECT (EXTRACT(EPOCH FROM updated_at)*1000000)::bigint::text FROM supplier_scorecards WHERE id=$1`, id)}}
		for name, values := range more {
			form[name] = values
		}
		return form
	}
	opinion := url.Values{"score": {"90"}, "note": {"quick to <answer> the phone"}}
	for _, action := range []string{"judge", "measure", "publish"} {
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, card+"/"+action, was(opinion), nil).Code, action)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, card+"/"+action, was(opinion), nil).Code, action)
	}
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, card, nil, nil).Code)
	require.Equal(t, http.StatusForbidden, judge.do(http.MethodPost, card+"/publish", was(nil), nil).Code)

	// A judgement counts with its weight, and needs words.
	for says, wrong := range map[string]url.Values{"between 0 and 100": {"score": {"101"}, "note": {"x"}}, "Enter the reason": {"score": {"5"}}} {
		_, page = judge.tell(card+"/judge", was(wrong))
		require.Contains(t, page, says)
	}
	_, page = judge.tell(card+"/judge", was(opinion))
	require.Contains(t, page, "quick to &lt;answer&gt; the phone")
	require.Equal(t, "DRAFT 3 33.33 3 70.00 5 66.67 3 66.67 3 90.00 58.17", scores())
	// Other weights count when it is measured again, and so does what went back since.
	_, page = c.boss.tell("/procurement/settings", url.Values{"contract_rule": {"WARN"}, "delivery": {"100"}, "quality": {"10"}, "price": {"0"}, "answers": {"0"}, "judgement": {"0"}})
	require.Contains(t, page, "The weights have to add up to 100")
	c.boss.tell("/procurement/settings", url.Values{"contract_rule": {"WARN"}, "delivery": {"50"}, "quality": {"50"}, "price": {"0"}, "answers": {"0"}, "judgement": {"0"}})
	require.Equal(t, "DRAFT 3 33.33 3 70.00 5 66.67 3 66.67 3 90.00 58.17", scores())
	sentBack(received(late, 20, 1), 1, "CONFIRMED")
	opened := was(nil)
	_, page = judge.tell(card+"/measure", opened)
	require.Contains(t, page, "It was measured again")
	require.Equal(t, "DRAFT 3 33.33 3 58.33 6 66.67 3 66.67 3 90.00 45.83", scores())
	_, page = judge.tell(card+"/judge", url.Values{"was": opened["was"], "score": {"1"}, "note": {"x"}})
	require.Contains(t, page, "Somebody else has changed or decided this meanwhile")

	// The page of the supplier shows it once it is published. Nothing changes after that.
	supplier := fmt.Sprintf("/masterdata/suppliers/%d", c.supplier)
	require.NotContains(t, c.shows(supplier), card+`"`)
	_, page = c.boss.tell(card+"/publish", was(nil))
	require.Contains(t, page, "It was published")
	require.Contains(t, c.shows(supplier), card+`"`)
	require.Contains(t, c.shows(supplier), "45,83")
	clerk := reader("clerk", "master.view")
	require.NotContains(t, clerk.do(http.MethodGet, supplier, nil, nil).Body.String(), card, "scores are not for everybody")
	for _, action := range []string{"judge", "measure", "publish"} {
		_, page = c.boss.tell(card+"/"+action, was(opinion))
		require.Contains(t, page, "Somebody else has changed or decided this meanwhile", action)
	}
	c.exec(`INSERT INTO supplier_scorecards(company_id,supplier_id,version,period_start,period_end,month,status,overall_score) SELECT company_id,supplier_id,99,period_start,period_end,month-INTERVAL '1 month','PUBLISHED',80 FROM supplier_scorecards WHERE id=$1`, id)
	require.Contains(t, c.shows(supplier), "<svg", "two months are a course")
	require.Equal(t, "judge,measure,publish", c.text(`SELECT STRING_AGG(action,',' ORDER BY id) FROM audit_logs WHERE entity='supplier_scorecard' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(id), c.company))
}
