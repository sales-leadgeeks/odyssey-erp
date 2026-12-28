//go:build integration

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/docmail"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement/sourcing"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// quoting asks suppliers for prices on the pages.
type quoting struct {
	*contracting
	bolt                 string
	near, far, silent    int64 // suppliers; the last has no email address
	asker, chooser, both *sweepClient
}

func newQuoting(t *testing.T) *quoting { return newQuotingFor(t, "full") }

func newQuotingFor(t *testing.T, profile string) *quoting {
	q := &quoting{contracting: newContractingFor(t, profile)}
	tax := q.id(`INSERT INTO taxes(code,name,rate) VALUES($1,'PPN',11) RETURNING id`, "Q"+q.suffix)
	q.bolt = q.goods(q.company, "BOLT", fmt.Sprintf("tax_id=%d", tax))
	supplier := func(name, email string) int64 {
		return q.id(`INSERT INTO suppliers(code,name,email,company_id) VALUES($1,$1,$2,$3) RETURNING id`, name, email, q.company)
	}
	q.near, q.far, q.silent = supplier("Near", "near@supplier.test"), supplier("Far", "far@supplier.test"), supplier("Silent", "")
	client := func(name string, permissions ...string) *sweepClient {
		q.user(name, q.company, permissions...)
		return q.signIn(name)
	}
	q.asker = client("asker", "procurement.rfq.view", "procurement.rfq.manage")
	q.chooser = client("chooser", "procurement.rfq.view", "procurement.rfq.award")
	q.both = client("both", "procurement.rfq.manage", "procurement.rfq.award")
	q.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	q.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,10000,'MANUAL')`)
	t.Cleanup(func() {
		_, _ = q.pool.Exec(context.Background(), `DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	})
	return q
}

func (q *quoting) request(changes url.Values) url.Values {
	form := url.Values{"until": {q.day(5)}, "commercial_terms": {"On <pallets>"}, "supplier_id": {fmt.Sprint(q.near), fmt.Sprint(q.far), ""}, "product": {q.wire, q.bolt}, "qty": {"10", "4.5"}, "line_note": {"", "zinc"}, "pr_line_id": {"", ""}, "once": {fmt.Sprint(rand.Int63())}}
	maps.Copy(form, changes)
	return form
}

func (q *quoting) was(id int64) string {
	return q.text(`SELECT (EXTRACT(EPOCH FROM updated_at)*1000000)::bigint::text FROM rfqs WHERE id=$1`, id)
}

// sent makes a request and sends it to its suppliers.
func (q *quoting) sent(changes url.Values) (int64, string) {
	q.t.Helper()
	code, page := q.asker.tell("/procurement/rfqs", q.request(changes))
	require.Equal(q.t, http.StatusSeeOther, code, page)
	id := q.id(`SELECT MAX(id) FROM rfqs WHERE company_id=$1`, q.company)
	path := fmt.Sprintf("/procurement/rfqs/%d", id)
	_, page = q.asker.tell(path+"/send", url.Values{"was": {q.was(id)}, "once": {fmt.Sprint(rand.Int63())}})
	require.Equal(q.t, "ISSUED", q.text(`SELECT status FROM rfqs WHERE id=$1`, id), page)
	return id, page
}

// line is the id of a line of a request, by its place.
func (q *quoting) line(request int64, place int) string {
	return q.text(`SELECT id::text FROM rfq_lines WHERE rfq_id=$1 ORDER BY line_order OFFSET $2 LIMIT 1`, request, place)
}

// answer enters what a supplier takes for the lines; an empty price is no offer.
func (q *quoting) answer(by *sweepClient, request, supplier int64, currency string, more url.Values, prices ...string) (int, string) {
	form := url.Values{"was": {q.was(request)}, "answered_on": {q.day(0)}, "currency": {currency}}
	for i, price := range prices {
		form.Set("price_"+q.line(request, i), price)
		if price != "" {
			form.Set("days_"+q.line(request, i), fmt.Sprint(3+i))
		}
	}
	maps.Copy(form, more)
	return by.tell(fmt.Sprintf("/procurement/rfqs/%d/suppliers/%d", request, supplier), form)
}

// offer is the id of what a supplier offers for a line, for the form of the award.
func (q *quoting) offer(request, supplier int64, place int) (string, []string) {
	return "offer_" + q.line(request, place), []string{q.text(`SELECT l.id::text FROM rfq_bid_lines l JOIN rfq_bids b ON b.id=l.bid_id WHERE b.rfq_id=$1 AND b.supplier_id=$2 AND l.rfq_line_id=$3::text::bigint`, request, supplier, q.line(request, place))}
}

func (q *quoting) award(by *sweepClient, request int64, more url.Values) (int, string) {
	form := url.Values{"was": {q.was(request)}, "once": {fmt.Sprint(rand.Int63())}, "kind": {"orders"}, "expected_warehouse_id": {fmt.Sprint(q.warehouse)}, "until": {q.day(200)}}
	maps.Copy(form, more)
	return by.tell(fmt.Sprintf("/procurement/rfqs/%d/award", request), form)
}

// TestSeveralSuppliersAreAskedAndTwoGetOrders goes from a purchase request to the draft orders of an award line by line.
func TestSeveralSuppliersAreAskedAndTwoGetOrders(t *testing.T) {
	q := newQuoting(t)
	elsewhere, _, foreign := q.httpSuite.company("B")
	_, stranger := q.everything("stranger", elsewhere)
	q.user("viewer", q.company, "procurement.rfq.view")
	viewer := q.signIn("viewer")

	// The lines come from a purchase request.
	_, wanted := q.purchasing.request(url.Values{"product": {q.wire, q.bolt}, "qty": {"10", "4.5"}, "line_note": {"", "zinc"}, "supplier_id": {fmt.Sprint(q.near)}})
	from := fmt.Sprintf("/procurement/rfqs/new?pr_id=%d", wanted)
	require.NotContains(t, q.shows("/procurement/prs"), from, "a draft is asked for by nobody")
	q.buyer.tell(fmt.Sprintf("/procurement/prs/%d/submit", wanted), nil)
	require.Contains(t, q.shows("/procurement/prs"), from)
	page := q.asker.do(http.MethodGet, from, nil, nil).Body.String()
	require.Contains(t, page, `value="4.5"`)
	require.Contains(t, page, fmt.Sprintf(`<option value="%d" selected>Near`, q.near))
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, from, nil, nil).Code)
	tied := url.Values{"pr_line_id": strings.Split(q.text(`SELECT STRING_AGG(id::text,',' ORDER BY id) FROM pr_lines WHERE pr_id=$1`, wanted), ","), "supplier_id": {fmt.Sprint(q.near), fmt.Sprint(q.far), fmt.Sprint(q.silent), fmt.Sprint(q.near)}}

	for says, wrong := range map[string]url.Values{
		"Choose at least one supplier":           {"supplier_id": {"", ""}},
		"The last day for an answer is over":     {"until": {q.day(-1)}},
		"Enter the last day for an answer":       {"until": {""}},
		"Line 2: there is no product":            {"product": {q.wire, "NO-SUCH"}},
		"Line 1: enter a quantity above zero":    {"qty": {"0", "1"}},
		"Line 1: quantity: Enter a plain number": {"qty": {"ten", "1"}},
		"Fill in at least one line":              {"product": {""}, "qty": {""}},
		"Choose a supplier that is still used":   {"supplier_id": {q.text(`WITH s AS (INSERT INTO suppliers(code,name,company_id,is_active) VALUES('GONE','Gone',$1,FALSE) RETURNING id) SELECT id::text FROM s`, q.company)}},
	} {
		code, page := q.asker.tell("/procurement/rfqs", q.request(wrong))
		require.Equal(t, http.StatusBadRequest, code, says)
		require.Contains(t, page, says)
		require.Contains(t, page, "On &lt;pallets&gt;", says)
	}
	require.Equal(t, http.StatusBadRequest, q.asker.do(http.MethodPost, "/procurement/rfqs", q.request(url.Values{"supplier_id": {fmt.Sprint(foreign)}}), nil).Code)
	require.Zero(t, q.id(`SELECT COUNT(*) FROM rfqs WHERE company_id=$1`, q.company))
	require.Equal(t, 2, q.atOnce("asker", "/procurement/rfqs", q.request(tied)), "the second is told that it was sent already")
	id := q.id(`SELECT id FROM rfqs WHERE company_id=$1`, q.company)
	path, number := fmt.Sprintf("/procurement/rfqs/%d", id), q.text(`SELECT number FROM rfqs WHERE id=$1`, id)
	require.Equal(t, "3 suppliers, 2 of 2 lines of the request", q.text(`SELECT (SELECT COUNT(*) FROM rfq_suppliers WHERE rfq_id=$1)||' suppliers, '||COUNT(pr_line_id)||' of '||COUNT(*)||' lines of the request' FROM rfq_lines WHERE rfq_id=$1`, id))
	code, page := q.asker.tell(path+"/edit", q.request(url.Values{"supplier_id": tied["supplier_id"], "pr_line_id": tied["pr_line_id"], "until": {q.day(9)}}))
	require.Equal(t, http.StatusSeeOther, code, page)

	// It is emailed to those who have an address, without prices, and does not change any more.
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: q.redis})
	t.Cleanup(func() { _ = inspector.Close() })
	mails := func() (tasks []*asynq.TaskInfo) {
		all, err := inspector.ListPendingTasks(jobs.QueueDefault, asynq.PageSize(1000))
		if err != nil {
			return nil
		}
		for _, task := range all {
			var payload jobs.DocumentEmailPayload
			if task.Type == jobs.TypeDocumentEmail && json.Unmarshal(task.Payload, &payload) == nil && payload.CompanyID == q.company {
				tasks = append(tasks, task)
			}
		}
		return tasks
	}
	send := url.Values{"was": {q.was(id)}, "once": {"b6e0a6d1-6a3f-4b57-9a8f-3f5b8a1e2c77"}}
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, path+"/send", send, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path+"/send", send, nil).Code)
	_, page = q.asker.tell(path+"/send", send)
	require.Contains(t, page, "Sent by email to 2 suppliers; without an email address: Silent")
	require.Contains(t, page, "near@supplier.test")
	require.Len(t, mails(), 2)
	printer, box := &htmlPDF{}, &mailbox{}
	renderer, err := docmail.NewRenderer(printer, letterhead.NewReader(q.pool))
	require.NoError(t, err)
	work := jobs.HandleDocumentEmailTask(slog.New(slog.NewTextHandler(io.Discard, nil)), docmail.NewReader(q.pool), renderer, box)
	task := mails()[0]
	require.NoError(t, work(t.Context(), asynq.NewTask(task.Type, task.Payload)))
	require.Equal(t, "Request for Quotation "+number, box.subject)
	require.Contains(t, []string{"near@supplier.test", "far@supplier.test"}, box.to)
	for _, said := range []string{"Kabel / Wire — zinc", "4.5 U" + q.suffix, "On &lt;pallets&gt;", "Answer by: " + q.day(9)} {
		require.Contains(t, printer.html, said)
	}
	require.NotContains(t, printer.html, "Subtotal")
	require.Contains(t, q.asker.do(http.MethodGet, "/procurement/rfqs?state=ISSUED&q=near", nil, nil).Body.String(), number)
	_, page = q.asker.tell(path+"/edit", q.request(nil))
	require.Contains(t, page, "Somebody else has changed or decided this meanwhile")
	_, page = q.asker.tell(fmt.Sprintf("%s/suppliers/%d/send", path, q.near), url.Values{"once": {"6f0e4f5c-93a0-4f7e-8d50-2a5a0a0f7d11"}})
	require.Contains(t, page, "Sent by email to 1 suppliers")
	require.Len(t, mails(), 3)

	// What the suppliers answer is entered. Whoever enters it does not award.
	for says, wrong := range map[string]url.Values{"today at the latest": {"answered_on": {q.day(1)}}, "An offer cannot end before": {"valid_until": {q.day(-1)}}, "A currency has three letters": {"currency": {"RUPIAH"}}} {
		code, page = q.answer(q.asker, id, q.near, "IDR", wrong, "1000", "")
		require.Equal(t, http.StatusBadRequest, code, says)
		require.Contains(t, page, says)
		require.Contains(t, page, `value="1000"`, "what was typed stays")
	}
	_, page = q.answer(q.asker, id, q.near, "IDR", nil, "", "")
	require.Contains(t, page, "Enter the price of at least one line")
	_, page = q.answer(q.asker, id, q.near, "EUR", nil, "1", "1")
	require.Contains(t, page, "no exchange rate")
	require.Equal(t, http.StatusNotFound, q.asker.do(http.MethodPost, fmt.Sprintf("%s/suppliers/%d", path, q.supplier), url.Values{"was": {q.was(id)}, "answered_on": {q.day(0)}, "declined": {"1"}}, nil).Code, "it was not asked")
	_, page = q.answer(q.asker, id, q.near, "IDR", url.Values{"valid_until": {q.day(20)}, "reference": {"N-77"}}, "1000", "440")
	require.Contains(t, page, "N-77")
	q.answer(q.both, id, q.far, "USD", nil, "0.11", "0.04")
	stale := q.was(id)
	_, page = q.answer(q.asker, id, q.far, "USD", nil, "0.11", "0.045")
	require.Contains(t, page, "USD = 10.000")
	require.Contains(t, page, "1.100", "eleven cents are eleven hundred rupiah")
	require.Contains(t, q.chooser.do(http.MethodGet, path, nil, nil).Body.String(), "Some suppliers can still answer")

	pick := url.Values{}
	name, value := q.offer(id, q.far, 0)
	pick[name] = value
	name, value = q.offer(id, q.far, 1)
	pick[name] = value
	require.Equal(t, http.StatusForbidden, q.asker.do(http.MethodPost, path+"/award", pick, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path+"/award", pick, nil).Code)
	_, page = q.award(q.chooser, id, pick)
	require.Contains(t, page, "Some suppliers can still answer")
	_, page = q.answer(q.asker, id, q.silent, "", url.Values{"declined": {"1"}, "note": {"no wire"}})
	require.Contains(t, page, "Menolak / Declined")
	_, page = q.award(q.both, id, pick)
	require.Contains(t, page, "somebody else awards it", "also after somebody else has changed the answer")
	_, page = q.award(q.chooser, id, url.Values{"was": {stale}})
	require.Contains(t, page, "Somebody else has changed or decided this meanwhile")
	for says, wrong := range map[string]url.Values{"Choose at least one offer": {}, "What you chose is not the cheapest; say why": pick, "Choose the warehouse": {"expected_warehouse_id": {""}}} {
		code, page = q.award(q.chooser, id, wrong)
		require.Equal(t, http.StatusBadRequest, code, says)
		require.Contains(t, page, says)
	}
	_, page = q.award(q.chooser, id, pick)
	require.Contains(t, page, fmt.Sprintf(`value="%s" checked`, value[0]), "what was chosen stays")
	require.Zero(t, q.id(`SELECT COUNT(*) FROM rfq_awards WHERE rfq_id=$1`, id))

	// The wire goes to the one who is dearer, with a reason, and the bolts to the cheapest.
	pick.Set("reason", "faster")
	pick.Set("was", q.was(id))
	pick.Set("kind", "orders")
	pick.Set("expected_warehouse_id", fmt.Sprint(q.warehouse))
	name, value = q.offer(id, q.near, 1)
	require.Contains(t, q.chooser.do(http.MethodGet, path, nil, nil).Body.String(), `value="`+value[0]+`"`)
	pick[name] = value
	q.atOnce("chooser", path+"/award", pick)
	require.Equal(t, "AWARDED faster 2", q.text(`SELECT r.status||' '||a.note||' '||(SELECT COUNT(*) FROM rfq_award_lines WHERE award_id=a.id) FROM rfqs r JOIN rfq_awards a ON a.rfq_id=r.id WHERE r.id=$1`, id))
	require.Equal(t, fmt.Sprintf("Far DRAFT USD %s 10.0000 0.1100 none; Near DRAFT IDR %s 4.5000 440.0000 11.00", q.day(3), q.day(4)),
		q.text(`SELECT STRING_AGG(CONCAT_WS(' ',s.name,o.status,o.currency,o.expected_date,l.qty,l.price,COALESCE(l.tax_rate::text,'none')),'; ' ORDER BY s.name) FROM pos o JOIN suppliers s ON s.id=o.supplier_id JOIN po_lines l ON l.po_id=o.id JOIN rfq_award_lines a ON a.po_line_id=l.id AND l.rfq_award_line_id=a.id WHERE o.company_id=$1`, q.company))
	require.Equal(t, "CLOSED", q.text(`SELECT status FROM prs WHERE id=$1`, wanted))
	page = q.shows(path)
	require.Contains(t, page, "faster")
	require.Contains(t, page, "Dipilih / Chosen")
	order := q.id(`SELECT id FROM pos WHERE company_id=$1 AND currency='USD'`, q.company)
	require.Contains(t, page, fmt.Sprintf(`/procurement/pos/%d"`, order))
	require.Contains(t, q.shows(fmt.Sprintf("/procurement/pos/%d", order)), path+`"`)
	// The rate stays that of the day of the award.
	q.exec(`UPDATE fx_daily_rates SET rate=20000 WHERE quote_currency='USD'`)
	require.Contains(t, q.shows(path), "USD = 10.000")
	require.Equal(t, "RFQ_CREATE,RFQ_CHANGE,RFQ_ISSUE,RFQ_ANSWER,RFQ_ANSWER,RFQ_ANSWER,RFQ_ANSWER,RFQ_AWARD", q.text(`SELECT STRING_AGG(action,',' ORDER BY id) FROM audit_logs WHERE entity='procurement_rfq' AND entity_id=$1::text AND company_id=$2`, fmt.Sprint(id), q.company))
}

// TestAnAwardMakesContractsOrNothing: all of a request goes to one supplier as a contract; what has ended, what was ordered
// already and what was called off is not awarded.
func TestAnAwardMakesContractsOrNothing(t *testing.T) {
	q := newQuoting(t)
	_, wanted := q.purchasing.request(url.Values{"product": {q.wire}, "qty": {"10"}})
	q.buyer.tell(fmt.Sprintf("/procurement/prs/%d/submit", wanted), nil)
	one := url.Values{"product": {q.wire}, "qty": {"10"}, "pr_line_id": {q.text(`SELECT id::text FROM pr_lines WHERE pr_id=$1`, wanted)}}
	id, _ := q.sent(one)
	path := fmt.Sprintf("/procurement/rfqs/%d", id)
	q.answer(q.asker, id, q.near, "IDR", url.Values{"valid_until": {q.day(0)}, "payment_terms": {"30 days"}}, "1000")
	q.answer(q.asker, id, q.far, "IDR", nil, "1000")
	all := url.Values{"supplier_id": {fmt.Sprint(q.near)}, "kind": {"contracts"}}
	// An offer that has ended counts no more.
	q.exec(`UPDATE rfq_bids SET valid_until=$3::date-1 WHERE rfq_id=$1 AND supplier_id=$2`, id, q.near, q.today)
	_, page := q.award(q.chooser, id, all)
	require.Contains(t, page, "The offer of Near has ended")
	q.exec(`UPDATE rfq_bids SET valid_until=$3::date WHERE rfq_id=$1 AND supplier_id=$2`, id, q.near, q.today)
	_, page = q.award(q.chooser, id, url.Values{"supplier_id": all["supplier_id"], "kind": all["kind"], "until": {""}})
	require.Contains(t, page, "Enter the last day of the contract")
	_, page = q.award(q.chooser, id, all) // as cheap as the other one: no reason is needed
	require.Contains(t, page, "The request was awarded")
	require.Equal(t, fmt.Sprintf("Near DRAFT IDR 30 days %s 1000.0000 3 10.0000", q.day(200)),
		q.text(`SELECT CONCAT_WS(' ',s.name,c.status,c.currency,c.payment_terms,c.effective_to,l.unit_price,l.lead_time_days,l.agreed_quantity) FROM supplier_contracts c JOIN suppliers s ON s.id=c.supplier_id JOIN contract_price_lines l ON l.contract_id=c.id JOIN rfq_awards a ON a.id=c.rfq_award_id WHERE a.rfq_id=$1`, id))
	require.Equal(t, "SUBMITTED", q.text(`SELECT status FROM prs WHERE id=$1`, wanted), "the goods are not ordered yet")
	require.Zero(t, q.id(`SELECT COUNT(*) FROM pos WHERE company_id=$1`, q.company))
	contract := q.id(`SELECT id FROM supplier_contracts WHERE company_id=$1`, q.company)
	require.Contains(t, q.shows(path), fmt.Sprintf(`/procurement/contracts/%d"`, contract))

	// Somebody orders the goods while the suppliers are asked: the award would order them a second time.
	id, _ = q.sent(one)
	q.answer(q.asker, id, q.near, "IDR", nil, "1000")
	q.answer(q.asker, id, q.far, "IDR", url.Values{"declined": {"1"}})
	q.buyer.tell("/procurement/pos", url.Values{"pr_id": {fmt.Sprint(wanted)}, "supplier_id": {fmt.Sprint(q.near)}, "expected_warehouse_id": {fmt.Sprint(q.warehouse)}, "currency": {"IDR"}, "product": {q.wire}, "qty": {"10"}, "price": {"1000"}})
	require.EqualValues(t, 1, q.id(`SELECT COUNT(*) FROM pos WHERE company_id=$1`, q.company))
	_, page = q.award(q.chooser, id, url.Values{"supplier_id": {fmt.Sprint(q.near)}})
	require.Contains(t, page, "has been ordered already")
	require.Equal(t, "1 order, 0 awards, ISSUED", q.text(`SELECT (SELECT COUNT(*) FROM pos WHERE company_id=$2)||' order, '||(SELECT COUNT(*) FROM rfq_awards WHERE rfq_id=$1)||' awards, '||status FROM rfqs WHERE id=$1`, id, q.company))
	path = fmt.Sprintf("/procurement/rfqs/%d", id)
	_, page = q.asker.tell(path+"/cancel", url.Values{"was": {q.was(id)}})
	require.Contains(t, page, "Enter the reason")
	_, page = q.asker.tell(path+"/cancel", url.Values{"was": {q.was(id)}, "reason": {"was ordered"}})
	require.Contains(t, page, "was ordered")
	_, page = q.award(q.chooser, id, url.Values{"supplier_id": {fmt.Sprint(q.near)}})
	require.Contains(t, page, "Somebody else has changed or decided this meanwhile")

	// After the last day those who did not answer are not waited for. Without a rate nothing is compared.
	id, _ = q.sent(url.Values{"product": {q.wire}, "qty": {"1"}, "pr_line_id": {""}})
	q.answer(q.asker, id, q.near, "USD", nil, "1")
	q.exec(`UPDATE rfqs SET response_due_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, id)
	q.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	path = fmt.Sprintf("/procurement/rfqs/%d", id)
	require.Contains(t, q.shows(path), "The offers cannot be compared yet")
	_, page = q.award(q.chooser, id, url.Values{"supplier_id": {fmt.Sprint(q.near)}})
	require.Contains(t, page, "no exchange rate")
	q.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',CURRENT_DATE,10000,'MANUAL')`)
	_, page = q.award(q.chooser, id, url.Values{"supplier_id": {fmt.Sprint(q.near)}})
	require.Contains(t, page, "The request was awarded")
}

// TestGoodsAreNotOrderedTwice: a purchase request that somebody has ordered is not asked for again by a form that was
// opened before, and a draft that asks for it stays tied to it.
func TestGoodsAreNotOrderedTwice(t *testing.T) {
	q := newQuoting(t)
	_, wanted := q.purchasing.request(url.Values{"product": {q.wire}, "qty": {"10"}})
	q.buyer.tell(fmt.Sprintf("/procurement/prs/%d/submit", wanted), nil)
	number, line := q.text(`SELECT number FROM prs WHERE id=$1`, wanted), q.text(`SELECT id::text FROM pr_lines WHERE pr_id=$1`, wanted)
	form := func(terms string) url.Values {
		return q.request(url.Values{"product": {q.wire}, "qty": {"10"}, "line_note": {""}, "pr_line_id": {line}, "commercial_terms": {terms}})
	}
	code, page := q.asker.tell("/procurement/rfqs", form("before"))
	require.Equal(t, http.StatusSeeOther, code, page)
	id := q.id(`SELECT MAX(id) FROM rfqs WHERE company_id=$1`, q.company)
	path := fmt.Sprintf("/procurement/rfqs/%d", id)
	page = q.asker.do(http.MethodGet, path+"/edit", nil, nil).Body.String()
	require.Contains(t, page, "Note for the suppliers")
	require.Contains(t, q.shows("/procurement/prs"), "suppliers read it too")
	q.buyer.tell("/procurement/pos", url.Values{"pr_id": {fmt.Sprint(wanted)}, "supplier_id": {fmt.Sprint(q.near)}, "expected_warehouse_id": {fmt.Sprint(q.warehouse)}, "currency": {"IDR"}, "product": {q.wire}, "qty": {"10"}, "price": {"1000"}})
	require.Equal(t, "CLOSED", q.text(`SELECT status FROM prs WHERE id=$1`, wanted))

	for _, address := range []string{path + "/edit", "/procurement/rfqs"} {
		code, page = q.asker.tell(address, form("after"))
		require.Equal(t, http.StatusBadRequest, code, address)
		require.Contains(t, page, "Line 1: purchase request "+number+" has been ordered already", address)
	}
	require.Equal(t, "before "+line, q.text(`SELECT r.commercial_terms||' '||l.pr_line_id FROM rfqs r JOIN rfq_lines l ON l.rfq_id=r.id WHERE r.company_id=$1`, q.company), "one draft, as it was")
	_, page = q.asker.tell(path+"/send", url.Values{"was": {q.was(id)}, "once": {fmt.Sprint(rand.Int63())}})
	require.Contains(t, page, number+" has been ordered already", "and no supplier is asked for nothing")
	require.Equal(t, "DRAFT", q.text(`SELECT status FROM rfqs WHERE id=$1`, id))
	// It was sent before the goods were ordered.
	q.exec(`UPDATE prs SET status='SUBMITTED' WHERE id=$1`, wanted)
	q.asker.tell(path+"/send", url.Values{"was": {q.was(id)}, "once": {fmt.Sprint(rand.Int63())}})
	q.exec(`UPDATE prs SET status='CLOSED' WHERE id=$1`, wanted)
	q.answer(q.asker, id, q.near, "IDR", nil, "1000")
	q.answer(q.asker, id, q.far, "IDR", url.Values{"declined": {"1"}})
	_, page = q.award(q.chooser, id, url.Values{"supplier_id": {fmt.Sprint(q.near)}})
	require.Contains(t, page, number+" has been ordered already")
	require.EqualValues(t, 1, q.id(`SELECT COUNT(*) FROM pos WHERE company_id=$1`, q.company))
}

// TestAnAwardedOrderSaysWhatWasChanged: the draft of an award can be changed, and then it is not what was chosen.
func TestAnAwardedOrderSaysWhatWasChanged(t *testing.T) {
	q := newQuoting(t)
	id, _ := q.sent(nil)
	q.answer(q.asker, id, q.near, "IDR", nil, "1000", "440")
	q.answer(q.asker, id, q.far, "IDR", url.Values{"declined": {"1"}})
	// An award that was made in an earlier release and never submitted there is in nobody's way.
	q.exec(`INSERT INTO rfq_awards(rfq_id,company_id,status,expected_warehouse_id,created_by) SELECT id,company_id,'DRAFT',$2,created_by FROM rfqs WHERE id=$1`, id, q.warehouse)
	path := fmt.Sprintf("/procurement/rfqs/%d", id)
	require.NotContains(t, q.shows(path), "Awarded by")
	_, page := q.award(q.chooser, id, url.Values{"supplier_id": {fmt.Sprint(q.near)}})
	require.Contains(t, page, "The request was awarded")
	require.EqualValues(t, 1, q.id(`SELECT COUNT(*) FROM rfq_awards WHERE rfq_id=$1`, id))

	order := fmt.Sprintf("/procurement/pos/%d", q.id(`SELECT id FROM pos WHERE company_id=$1`, q.company))
	saved := func(supplier int64, wire, bolt string) string {
		t.Helper()
		code, page := q.buyer.tell(order+"/edit", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "expected_warehouse_id": {fmt.Sprint(q.warehouse)}, "currency": {"IDR"}, "product": {q.wire, q.bolt}, "qty": {"10", "4.5"}, "price": {wire, bolt}})
		require.Equal(t, http.StatusSeeOther, code, page)
		require.Contains(t, page, path+`"`)
		return page
	}
	page = saved(q.near, "1000", "440")
	require.NotContains(t, page, "Changed since the award")
	page = saved(q.near, "1000", "441")
	require.Contains(t, page, "Changed since the award")
	require.Contains(t, page, "<span data-verbatim>"+q.bolt+"</span>", "and not the wire")
	require.NotContains(t, page, "The supplier is not the one that was chosen")
	page = saved(q.far, "1000", "440")
	require.Contains(t, page, "The supplier is not the one that was chosen")
	require.NotContains(t, page, "goods are not those")
	code, page := q.buyer.tell(order+"/edit", url.Values{"supplier_id": {fmt.Sprint(q.near)}, "expected_warehouse_id": {fmt.Sprint(q.warehouse)}, "currency": {"IDR"}, "product": {q.wire}, "qty": {"10"}, "price": {"1000"}})
	require.Equal(t, http.StatusSeeOther, code, page)
	require.Contains(t, page, "or are missing:</span> <span data-verbatim>"+q.bolt+"</span>")
}

// TestSuppliersSeeWhatWasSentToThem: in the portal, neither a draft nor one that was called off before it was sent.
func TestSuppliersSeeWhatWasSentToThem(t *testing.T) {
	q := newQuoting(t)
	member := q.user("guest", q.company)
	q.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) VALUES($1,$2,'SUPPLIER',$3)`, q.company, member, q.near)
	guest := q.signIn("guest")
	callOff := func(id int64) string {
		_, page := q.asker.tell(fmt.Sprintf("/procurement/rfqs/%d/cancel", id), url.Values{"was": {q.was(id)}, "reason": {"no money"}})
		require.Contains(t, page, "The request was called off")
		return q.text(`SELECT number FROM rfqs WHERE id=$1`, id)
	}
	q.asker.tell("/procurement/rfqs", q.request(nil))
	draft := q.id(`SELECT MAX(id) FROM rfqs WHERE company_id=$1`, q.company)
	require.NotContains(t, guest.portal(t, "requests"), q.text(`SELECT number FROM rfqs WHERE id=$1`, draft))
	never := callOff(draft)
	sent, _ := q.sent(nil)
	known := callOff(sent)
	page := guest.portal(t, "requests")
	require.Contains(t, page, known)
	require.NotContains(t, page, never)
}

// TestRatesAreKnownBeforeATransaction: with a single connection to the database an order in dollars is awarded and
// submitted. Looking up its rate on another connection would wait for ever.
func TestRatesAreKnownBeforeATransaction(t *testing.T) {
	q := newQuoting(t)
	contract := q.active(nil)
	id, _ := q.sent(nil)
	q.answer(q.asker, id, q.near, "USD", nil, "0.1", "0.04")
	q.answer(q.asker, id, q.far, "IDR", url.Values{"declined": {"1"}})
	config := q.pool.Config().Copy()
	config.MaxConns = 1
	narrow, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	defer narrow.Close()
	rates := fx.Resolver{Repo: fx.NewRepository(narrow)}
	orders, suppliers := procurement.NewService(nil, procurement.NewRepository(narrow), nil, nil, nil, nil, nil), sourcing.NewService(narrow, rates)
	orders.SetRateResolver(rates)
	orders.SetContracts(suppliers)
	suppliers.SetOrders(orders)
	chooser, session := q.id(`SELECT id FROM users WHERE email=$1`, q.email("chooser")), &shared.Session{}
	session.SetUser(fmt.Sprint(chooser))
	session.Set("company_id", fmt.Sprint(q.company))
	ctx, cancel := context.WithTimeout(shared.ContextWithSession(t.Context(), session), 20*time.Second)
	defer cancel()
	require.NoError(t, suppliers.AwardRequest(ctx, sourcing.Actor{UserID: chooser, CompanyID: q.company}, id, q.was(id), sourcing.AwardInput{All: q.near, Warehouse: q.warehouse}))
	order := q.id(`SELECT id FROM pos WHERE company_id=$1`, q.company)
	q.exec(`UPDATE pos SET supplier_id=$2 WHERE id=$1`, order, q.supplier) // the one with the contract
	q.exec(`UPDATE po_lines SET price=0.12 WHERE po_id=$1`, order)
	require.NoError(t, orders.SubmitPurchaseOrder(ctx, q.company, order, chooser))
	require.Equal(t, fmt.Sprintf("APPROVAL %d 20.00", contract), q.text(`SELECT o.status||' '||v.contract_id||' '||v.variance_percentage FROM pos o JOIN po_contract_variances v ON v.po_id=o.id WHERE o.id=$1`, order))
}

// TestCoreAwardsThroughItsRoutes: the requests for quotation of v0.10-core go through JSON and the approvals, as before.
func TestCoreAwardsThroughItsRoutes(t *testing.T) {
	p := newPurchasing(t, "v0.10-core")
	wire := p.id(`SELECT id FROM products WHERE sku=$1`, p.goods(p.company, "WIRE", ""))
	call := func(path string, form url.Values) map[string]any {
		t.Helper()
		w := p.buyer.do(http.MethodPost, path, form, nil)
		require.Less(t, w.Code, 300, "%s: %s", path, w.Body.String())
		var answer map[string]any
		if json.Unmarshal(w.Body.Bytes(), &answer) != nil {
			return nil // a list
		}
		return answer
	}
	request := call("/procurement/rfqs", url.Values{"currency": {"IDR"}, "response_due_at": {time.Now().Add(time.Hour).Format(time.RFC3339)}, "product_id": {fmt.Sprint(wire)}, "quantity": {"3"}, "supplier_id": {fmt.Sprint(p.supplier)}})
	id := int64(request["ID"].(float64))
	line := p.text(`SELECT id::text FROM rfq_lines WHERE rfq_id=$1`, id)
	path := fmt.Sprintf("/procurement/rfqs/%d", id)
	require.Equal(t, "ISSUED", call(path+"/issue", nil)["status"])
	bid := call("/procurement/rfq-bids", url.Values{"rfq_id": {fmt.Sprint(id)}, "supplier_id": {fmt.Sprint(p.supplier)}, "currency": {"IDR"}, "fx_rate": {"1"}, "fx_rate_date": {"2026-01-01"}, "rfq_line_id": {line}, "quantity": {"3"}, "unit_price": {"70"}})
	call(fmt.Sprintf("/procurement/rfq-bids/%.0f/submit", bid["id"]), nil)
	call(path+"/close", nil)
	call(path+"/comparison", nil)
	award := call("/procurement/rfq-awards", url.Values{"rfq_id": {fmt.Sprint(id)}, "expected_warehouse_id": {fmt.Sprint(p.warehouse)}, "rfq_line_id": {line}, "bid_line_id": {p.text(`SELECT l.id::text FROM rfq_bid_lines l JOIN rfq_bids b ON b.id=l.bid_id WHERE b.rfq_id=$1`, id)}, "quantity": {"3"}})
	boss, decider := p.everything("boss", p.company)
	policy := p.id(`INSERT INTO approval_policies(name,module,company_id,min_amount,created_by) VALUES('any','RFQ_AWARD',$1,0,$2) RETURNING id`, p.company, boss)
	p.exec(`INSERT INTO approval_policy_steps(policy_id,step_order,name,approver_user_id) VALUES($1,1,'one',$2)`, policy, boss)
	call(fmt.Sprintf("/procurement/rfq-awards/%.0f/submit", award["ID"]), nil)
	decider.tell(fmt.Sprintf("/approvals/%d/approve", p.id(`SELECT id FROM approval_requests WHERE module='RFQ_AWARD' AND company_id=$1`, p.company)), nil)
	require.Equal(t, "AWARDED DRAFT 3.0000 70.0000", p.text(`SELECT CONCAT_WS(' ',r.status,o.status,l.qty,l.price) FROM rfqs r JOIN rfq_awards a ON a.rfq_id=r.id JOIN pos o ON o.rfq_award_id=a.id JOIN po_lines l ON l.po_id=o.id WHERE r.id=$1`, id))
	require.Equal(t, http.StatusNotFound, p.buyer.do(http.MethodGet, "/procurement/rfqs/new", nil, nil).Code)
}
