//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/dashboard"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// transferSuite is a company with two warehouses in branches of their own, accounts of its own for stock, and people who
// each do one thing with transfer orders.
type transferSuite struct {
	*httpSuite
	company, from, to, milk, bolts int64
	stock, transit, loss, gain     int64
	people                         map[string]*sweepClient
	goods                          *inventory.Service
}

func newTransferSuite(t *testing.T) *transferSuite {
	f := &transferSuite{httpSuite: newHTTPSuiteFor(t, "full"), people: map[string]*sweepClient{}}
	f.company, _, _ = f.httpSuite.company("A")
	f.from, f.to = f.warehouse(f.company, "F"), f.warehouse(f.company, "T")
	f.milk, f.bolts = f.product(f.company, "MILK"), f.product(f.company, "BOLT")
	f.exec(`UPDATE products SET track_batch=TRUE WHERE id=$1`, f.milk)
	account := func(code, kind string, keys ...string) int64 {
		id := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,$2) RETURNING id`, code+f.suffix[8:], kind)
		for _, key := range keys {
			f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('INVENTORY',$1,$2,$3)`, key, id, f.company)
		}
		return id
	}
	f.stock = account("STOCK", "ASSET", "inventory.adjustment.inventory")
	f.transit = account("WAY", "ASSET", "inventory.transfer.in_transit")
	f.loss, f.gain = account("LOSS", "EXPENSE", "inventory.adjustment.loss"), account("GAIN", "REVENUE", "inventory.adjustment.gain")
	for name, may := range map[string][]string{
		"creator": {shared.PermDistributionTransfersCreate}, "approver": {shared.PermDistributionTransfersApprove}, "sender": {shared.PermDistributionTransfersDispatch},
		"receiver": {shared.PermDistributionTransfersReceive}, "closer": {shared.PermDistributionTransfersClose, shared.PermInventoryView, shared.PermFinanceGLView}, "viewer": {shared.PermDistributionTransfersView},
	} {
		f.user(name, f.company, may...)
		f.people[name] = f.signIn(name)
	}
	f.goods = inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool)))
	return f
}

// arrive brings goods into a warehouse at a cost, and their value into the ledger.
func (f *transferSuite) arrive(warehouse, product int64, lot string, days int, quantity, cost float64) {
	f.t.Helper()
	in := inventory.AdjustmentInput{Code: fmt.Sprintf("IN-%d-%d-%s%s", warehouse, product, lot, f.suffix), WarehouseID: warehouse, ProductID: product, Qty: quantity, UnitCost: cost, ActorID: f.staff(), LotNumber: lot}
	if lot != "" {
		expiry := shared.BusinessToday().AddDate(0, 0, days)
		in.ExpiryDate = &expiry
	}
	_, err := f.goods.PostAdjustment(f.t.Context(), in)
	require.NoError(f.t, err)
}

func (f *transferSuite) staff() int64 {
	return f.id(`SELECT id FROM users WHERE LOWER(email)=LOWER($1)`, f.email("staffA"))
}

// here is what a warehouse has of a product, at what cost and in which lots.
func (f *transferSuite) here(warehouse, product int64) string {
	return f.text(`SELECT COALESCE((SELECT TRIM_SCALE(qty)||'@'||TRIM_SCALE(avg_cost) FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),'0')
		||COALESCE((SELECT ' '||STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand)||' '||(expiry_date-$3::date),', ' ORDER BY expiry_date) FROM inventory_lots WHERE warehouse_id=$1 AND product_id=$2 AND qty_on_hand>0),'')`, warehouse, product, shared.BusinessToday())
}

// ledger is the balance of the accounts for stock, goods on their way, and losses.
func (f *transferSuite) ledger() string {
	return f.text(`SELECT STRING_AGG(TRIM_SCALE(COALESCE((SELECT SUM(l.debit-l.credit) FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id AND e.status='POSTED' WHERE l.account_id=a.id),0))::text,' ' ORDER BY a.n) FROM UNNEST($1::bigint[]) WITH ORDINALITY a(id,n)`, []int64{f.stock, f.transit, f.loss})
}

// agrees sees that the ledger is worth what the warehouses hold and what is on its way, and that nothing about the stock
// is reported as a difference.
func (f *transferSuite) agrees() {
	f.t.Helper()
	require.Equal(f.t, f.text(`SELECT TRIM_SCALE(COALESCE((SELECT SUM(ROUND(v.qty*v.avg_cost,2)) FROM inventory_balances v JOIN warehouses w ON w.id=v.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE b.company_id=$1),0))||' '||TRIM_SCALE(COALESCE((SELECT SUM(value) FROM v_goods_in_transit WHERE company_id=$1),0))`, f.company),
		f.ledger()[:strings.LastIndex(f.ledger(), " ")])
	found, err := inventory.Differences(f.t.Context(), f.pool, f.company)
	require.NoError(f.t, err)
	require.Empty(f.t, found)
}

func (f *transferSuite) status(transfer int64) string {
	return f.text(`SELECT status FROM transfer_orders WHERE id=$1`, transfer)
}

func transferPath(transfer int64) string { return fmt.Sprintf("/distribution/transfers/%d", transfer) }

// draft writes a transfer down on the page. goods are a product, with a lot after it if one is named, and a quantity in turn.
func (f *transferSuite) draft(goods ...string) int64 {
	f.t.Helper()
	form := url.Values{"from_warehouse_id": {fmt.Sprint(f.from)}, "to_warehouse_id": {fmt.Sprint(f.to)}, "notes": {"for the shop"}, "planned_arrival_date": {shared.BusinessToday().AddDate(0, 0, 2).Format(time.DateOnly)}}
	for i := 0; i < len(goods); i += 2 {
		product, lot, _ := strings.Cut(goods[i], " ")
		form.Add("product", product+f.suffix)
		form.Add("qty", goods[i+1])
		form.Add("lot_number", lot)
	}
	code, page := f.people["creator"].tell("/distribution/transfers", form)
	require.Equal(f.t, http.StatusSeeOther, code, messages(page))
	return f.id(`SELECT MAX(id) FROM transfer_orders WHERE company_id=$1`, f.company)
}

func (f *transferSuite) approved(goods ...string) int64 {
	f.t.Helper()
	transfer := f.draft(goods...)
	f.people["approver"].tell(transferPath(transfer)+"/approve", nil)
	require.Equal(f.t, "APPROVED", f.status(transfer))
	return transfer
}

// step opens the page of a transfer as somebody, fills the quantities in where the form asks for them, and sends it.
func (f *transferSuite) step(who string, transfer int64, name string, change url.Values) string {
	f.t.Helper()
	page := f.people[who].do(http.MethodGet, transferPath(transfer), nil, nil)
	require.Equal(f.t, http.StatusOK, page.Code)
	form, found := formTo(f.t, page.Body.String(), transferPath(transfer)+"/"+name)
	require.True(f.t, found, "%s finds no way to %s", who, name)
	for field, values := range change {
		form[field] = values
	}
	_, said := f.people[who].tell(transferPath(transfer)+"/"+name, form)
	return said
}

// TestATransferMovesStockAndValue: what leaves one warehouse is on the way until it arrives in the other, with its lots and
// at its cost, and the ledger says the same as the stock at any time.
func TestATransferMovesStockAndValue(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.milk, "SOON", 5, 4, 100)
	f.arrive(f.from, f.milk, "LATE", 50, 6, 200) // together at 160
	f.arrive(f.from, f.bolts, "", 0, 9, 3.3333)
	f.arrive(f.to, f.bolts, "", 0, 1, 5)
	require.Equal(t, "1635 0 0", f.ledger())
	f.agrees()

	transfer := f.draft("MILK", "8", "BOLT", "3")
	number := f.text(`SELECT transfer_number FROM transfer_orders WHERE id=$1`, transfer)
	require.Regexp(t, `^TO-\d{4}-\d{5}$`, number)
	require.NotContains(t, f.people["creator"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String(), transferPath(transfer)+"/approve", "not their own")
	require.Contains(t, f.step("approver", transfer, "approve", nil), "The transfer is approved")
	require.Equal(t, "10@160 SOON 4 5, LATE 6 50", f.here(f.from, f.milk), "nothing has moved yet")
	require.Equal(t, "1635 0 0", f.ledger())

	page := f.step("sender", transfer, "dispatch", url.Values{"quantity": {"7", "3"}, "planned_arrival_date": {shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)}})
	require.Contains(t, page, "The goods are on their way")
	require.Contains(t, page, "Late", "it was expected yesterday")
	require.Equal(t, "3@160 LATE 3 50", f.here(f.from, f.milk), "what expires first left first")
	require.Equal(t, "6@3.3333", f.here(f.from, f.bolts))
	require.Equal(t, "0", f.here(f.to, f.milk), "nobody can sell it there")
	require.Equal(t, "505 1130 0", f.ledger(), "7 at 160 and 3 at 3.3333")
	f.agrees()

	require.Contains(t, f.step("receiver", transfer, "receive", url.Values{"quantity": {"8", ""}}), "at most 7 are still on the way")
	require.Equal(t, "505 1130 0", f.ledger())
	require.Contains(t, f.step("receiver", transfer, "receive", url.Values{"quantity": {"5", "1"}}), "The goods have arrived")
	require.Equal(t, "IN_TRANSIT", f.status(transfer))
	require.Equal(t, "5@160 SOON 4 5, LATE 1 50", f.here(f.to, f.milk), "the same lots, with the days on which they expire")
	require.Equal(t, "2@4.1667", f.here(f.to, f.bolts), "1 at 5 and 1 at 3.3333")
	require.Equal(t, "1308.33 326.67 0", f.ledger(), "5 at 160, and 10 less 6.67 for the bolt")
	f.step("receiver", transfer, "receive", url.Values{"quantity": {"", "1"}})
	require.Contains(t, f.people["viewer"].do(http.MethodGet, "/distribution/transfers?status=LATE", nil, nil).Body.String(), "Partly here")

	require.Contains(t, f.step("closer", transfer, "close", url.Values{"reason": {" "}}), "Give a reason")
	page = f.step("closer", transfer, "close", url.Values{"reason": {"Fell off the truck"}})
	require.Contains(t, page, "what did not arrive is a loss")
	require.Equal(t, "RECEIVED Fell off the truck", f.text(`SELECT status||' '||reason FROM transfer_orders WHERE id=$1`, transfer))
	require.Equal(t, "1311.67 0 323.33", f.ledger(), "2 at 160 and a bolt are gone, and nothing is left on the way")
	require.Equal(t, "5@160 SOON 4 5, LATE 1 50", f.here(f.to, f.milk))
	f.agrees()

	// Every entry says where: the way belongs to the branch that the goods left.
	branch := func(warehouse int64) string {
		return f.text(`SELECT branch_id::text FROM warehouses WHERE id=$1`, warehouse)
	}
	require.Equal(t, fmt.Sprintf("OUT %[1]s %[1]s, IN %[2]s %[1]s, IN %[2]s %[1]s, LOST %[1]s %[1]s", branch(f.from), branch(f.to)),
		f.text(`SELECT STRING_AGG(x.kind||' '||x.places,', ' ORDER BY x.id) FROM (SELECT e.id,CASE WHEN e.memo LIKE 'Goods sent%' THEN 'OUT' WHEN e.memo LIKE 'Goods received%' THEN 'IN' ELSE 'LOST' END AS kind,STRING_AGG(l.dim_branch_id::text,' ' ORDER BY l.debit DESC) AS places FROM journal_entries e JOIN journal_lines l ON l.je_id=e.id WHERE e.company_id=$1 AND e.source_module='DISTRIBUTION.TRANSFER' GROUP BY e.id) x`, f.company))
	require.Equal(t, "created creator, approved approver, dispatched sender, received receiver, received receiver, closed closer",
		f.text(`SELECT STRING_AGG(REPLACE(a.action,'distribution.transfer_','')||' '||u.name,', ' ORDER BY a.id) FROM audit_logs a JOIN users u ON u.id=a.actor_id WHERE a.entity='transfer_order' AND a.entity_id=$1::text AND a.company_id=$2`, fmt.Sprint(transfer), f.company))
	for _, shown := range []string{"LATE, SOON", "Fell off the truck", "Goods missing of transfer " + number, "160", "/accounting/journals/"} {
		require.Contains(t, page, shown)
	}
	plain := f.people["viewer"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String()
	require.NotContains(t, plain, "/accounting/journals/", "not for somebody who sees neither costs nor the ledger")
	require.NotContains(t, plain, "Unit cost")
	for _, name := range []string{"receive", "close", "cancel", "dispatch"} {
		require.NotContains(t, page+plain, transferPath(transfer)+"/"+name, "nothing is left to do")
	}
}

// TestTheLastPartTakesWhatIsLeft: the value on the way ends at zero, whatever the parts were rounded to.
func TestTheLastPartTakesWhatIsLeft(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 3, 3.3333)
	transfer := f.approved("BOLT", "3")
	page := f.step("sender", transfer, "dispatch", nil)
	require.Equal(t, "0 10 0", f.ledger(), messages(page))
	for _, after := range []string{"3.33 6.67 0", "6.67 3.33 0", "10 0 0"} {
		f.step("receiver", transfer, "receive", url.Values{"quantity": {"1"}})
		require.Equal(t, after, f.ledger())
	}
	require.Equal(t, "RECEIVED 3", f.text(`SELECT status||' '||receipts FROM transfer_orders WHERE id=$1`, transfer))
}

// back sends the form for goods that arrive, with the button for goods that come back.
func (f *transferSuite) back(transfer int64, reason string, quantities ...string) string {
	f.t.Helper()
	form, found := formTo(f.t, f.people["receiver"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String(), transferPath(transfer)+"/receive")
	require.True(f.t, found)
	form["reason"] = []string{reason}
	if len(quantities) > 0 {
		form["quantity"] = quantities
	}
	_, said := f.people["receiver"].tell(transferPath(transfer)+"/back", form)
	return messages(said)
}

// TestGoodsOfATransferComeBack: they are in the warehouse again that they left, at their cost and with their lots, and the
// ledger is as if that part had never been sent.
func TestGoodsOfATransferComeBack(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.milk, "SOON", 3, 4, 10)
	f.arrive(f.from, f.milk, "LATE", 90, 6, 10)
	f.arrive(f.from, f.bolts, "", 0, 3, 3.3333)
	transfer := f.approved("MILK", "7")
	f.step("sender", transfer, "dispatch", nil)
	require.Equal(t, "3@10 LATE 3 90", f.here(f.from, f.milk))
	f.step("receiver", transfer, "receive", url.Values{"quantity": {"2"}})
	require.Contains(t, f.back(transfer, " ", "3"), "Give a reason")
	require.Contains(t, f.back(transfer, "nobody was there", "6"), "at most 5 are still on the way")
	require.Contains(t, f.back(transfer, "nobody was there", "3"), "The goods are in the warehouse again")
	require.Equal(t, "IN_TRANSIT 6@10", f.status(transfer)+" "+strings.Fields(f.here(f.from, f.milk))[0])
	require.Equal(t, "90 20 0", f.ledger())
	f.agrees()
	require.Contains(t, f.back(transfer, "nobody was there", "2"), "The goods are in the warehouse again")
	require.Equal(t, "RECEIVED 8@10", f.status(transfer)+" "+strings.Fields(f.here(f.from, f.milk))[0], "some of it has arrived")
	f.agrees()
	page := f.people["viewer"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String()
	require.Contains(t, page, "Back where they left")
	require.Contains(t, page, "nobody was there")

	// When nothing got there, nothing was transferred.
	before := f.here(f.from, f.bolts) + " " + f.ledger()
	all := f.approved("BOLT", "3")
	f.step("sender", all, "dispatch", nil)
	f.back(all, "the road was closed")
	require.Equal(t, "CANCELLED", f.status(all))
	require.Equal(t, before, f.here(f.from, f.bolts)+" "+f.ledger())
	f.agrees()
	require.Contains(t, f.people["viewer"].do(http.MethodGet, transferPath(all), nil, nil).Body.String(), "Came back")
}

// TestEveryStepOfATransferHasItsOwnRight, nobody approves what they wrote, and nobody of another company finds it.
func TestEveryStepOfATransferHasItsOwnRight(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 10, 2)
	stranger, _, _ := f.httpSuite.company("B")
	_, boss := f.everything("boss", f.company)
	_, away := f.everything("away", stranger)
	written, ready, sent := f.draft("BOLT", "1"), f.approved("BOLT", "1"), f.approved("BOLT", "1")
	f.step("sender", sent, "dispatch", nil)
	before := f.text(`SELECT STRING_AGG(t::text,' ' ORDER BY id) FROM transfer_orders t WHERE company_id=$1`, f.company)
	for _, step := range []struct {
		who, path string
	}{
		{"creator", transferPath(written) + "/edit"}, {"approver", transferPath(written) + "/approve"}, {"creator", transferPath(ready) + "/cancel"}, {"sender", transferPath(ready) + "/dispatch"},
		{"receiver", transferPath(sent) + "/receive"}, {"receiver", transferPath(sent) + "/back"}, {"closer", transferPath(sent) + "/close"}, {"creator", "/distribution/transfers"},
	} {
		for who, c := range f.people {
			if who == step.who || who == "approver" && strings.HasSuffix(step.path, "/cancel") {
				continue
			}
			require.Equal(t, http.StatusForbidden, c.do(http.MethodPost, step.path, url.Values{"reason": {"x"}}, nil).Code, "%s %s", who, step.path)
		}
		if step.path != "/distribution/transfers" {
			require.Equal(t, http.StatusNotFound, away.do(http.MethodPost, step.path, url.Values{"reason": {"x"}}, nil).Code, step.path)
		}
	}
	require.Equal(t, http.StatusNotFound, away.do(http.MethodGet, transferPath(written), nil, nil).Code)
	require.NotContains(t, away.do(http.MethodGet, "/distribution/transfers", nil, nil).Body.String(), "TO-")
	require.Equal(t, before, f.text(`SELECT STRING_AGG(t::text,' ' ORDER BY id) FROM transfer_orders t WHERE company_id=$1`, f.company))

	// Not even with every right.
	form := url.Values{"from_warehouse_id": {fmt.Sprint(f.from)}, "to_warehouse_id": {fmt.Sprint(f.to)}, "product": {"BOLT" + f.suffix}, "qty": {"1"}}
	_, page := boss.tell("/distribution/transfers", form)
	own := f.id(`SELECT MAX(id) FROM transfer_orders WHERE company_id=$1`, f.company)
	require.Contains(t, page, "Somebody else approves this transfer")
	_, page = boss.tell(transferPath(own)+"/approve", nil)
	require.Contains(t, page, "Somebody else approves a transfer that you made")
	_, page = boss.tell(transferPath(written)+"/edit", form)
	require.Contains(t, messages(page), "Only whoever made this transfer can change it")
	require.Equal(t, "DRAFT DRAFT", f.status(own)+" "+f.status(written))
}

// TestATransferIsRefusedAsAWhole: when one thing about it is wrong, nothing has happened.
func TestATransferIsRefusedAsAWhole(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.milk, "SOON", 5, 4, 100)
	f.arrive(f.from, f.bolts, "", 0, 9, 2)
	stranger, _, _ := f.httpSuite.company("B")
	c := f.people["creator"]
	form := func(change url.Values) url.Values {
		all := url.Values{"from_warehouse_id": {fmt.Sprint(f.from)}, "to_warehouse_id": {fmt.Sprint(f.to)}, "product": {"BOLT" + f.suffix}, "qty": {"1"}, "notes": {"typed"}}
		for name, values := range change {
			all[name] = values
		}
		return all
	}
	for want, change := range map[string]url.Values{
		"The goods have to go to another warehouse": {"to_warehouse_id": {fmt.Sprint(f.from)}},
		"there is no product":                       {"product": {"NOTHING"}},
		"enter a quantity above zero":               {"qty": {"0"}},
		"Fill in at least one line":                 {"product": {""}, "qty": {""}},
		"The goods cannot arrive before they leave": {"planned_dispatch_date": {"2026-05-02"}, "planned_arrival_date": {"2026-05-01"}},
	} {
		code, page := c.tell("/distribution/transfers", form(change))
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, page, want)
		require.Contains(t, page, `value="typed"`, "what was typed stays")
	}
	require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/distribution/transfers", form(url.Values{"to_warehouse_id": {fmt.Sprint(f.warehouse(stranger, "X"))}}), nil).Code)
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM transfer_orders WHERE company_id=$1`, f.company))

	transfer := f.approved("BOLT", "9", "MILK", "5")
	state := func() string {
		return f.here(f.from, f.milk) + " " + f.here(f.from, f.bolts) + " " + f.ledger() + " " + f.status(transfer)
	}
	before := state()
	refuse := func(want string, change url.Values) {
		t.Helper()
		require.Contains(t, messages(f.step("sender", transfer, "dispatch", change)), want)
		require.Equal(t, before, state())
	}
	refuse("there are only 4 in", nil)
	refuse("only 9 were approved", url.Values{"quantity": {"10", "1"}})
	refuse("Enter what leaves", url.Values{"quantity": {"", "0"}})
	refuse("lot", url.Values{"quantity": {"1", "1"}, "lot_number": {"", "UNKNOWN"}})
	refuse("the quantity cannot be read", url.Values{"quantity": {"one", "1"}})
	refuse("This transfer has moved on", url.Values{"quantity": {"1", "1"}, "version": {"1"}})
	f.exec(`UPDATE account_mappings SET key='set aside' WHERE key='inventory.transfer.in_transit' AND (company_id=$1 OR company_id IS NULL)`, f.company)
	t.Cleanup(func() {
		f.exec(`UPDATE account_mappings SET key='inventory.transfer.in_transit' WHERE key='set aside' AND company_id IS NULL`)
	})
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, f.stock)
	refuse("", url.Values{"quantity": {"1", "1"}})
	f.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1`, f.stock)

	// Without an account for the way the goods stay in that of the stock.
	require.Contains(t, f.step("sender", transfer, "dispatch", url.Values{"quantity": {"1", ""}}), "The goods are on their way")
	require.Equal(t, "418 0 0", f.ledger())
	require.Equal(t, "8@2", f.here(f.from, f.bolts))

	// Before anything has left it can be cancelled, with a reason, and never after.
	require.Contains(t, f.people["creator"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String(), "On the way")
	_, page := c.tell(transferPath(transfer)+"/cancel", url.Values{"reason": {"too late"}})
	require.Contains(t, page, "This transfer has moved on")
	require.Equal(t, "IN_TRANSIT", f.status(transfer))
	other := f.approved("BOLT", "1")
	require.Contains(t, f.step("creator", other, "cancel", url.Values{"reason": {""}}), "Give a reason")
	require.Contains(t, f.step("creator", other, "cancel", url.Values{"reason": {"not needed"}}), "not needed")
	require.Equal(t, "CANCELLED", f.status(other))
	_, page = f.people["sender"].tell(transferPath(other)+"/dispatch", url.Values{"quantity": {"1"}})
	require.Contains(t, page, "This transfer has moved on")
	require.Equal(t, "8@2", f.here(f.from, f.bolts))
}

// TestTwoStepsOfATransferAtOnce: of two at the same moment one happens, and two receipts do not bring more than was sent.
func TestTwoStepsOfATransferAtOnce(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 100, 2)
	line := func(transfer int64, quantity string) url.Values {
		return url.Values{"transfer_line_id": {f.text(`SELECT id::text FROM transfer_order_lines WHERE transfer_order_id=$1`, transfer)}, "quantity": {quantity}}
	}
	for range 5 {
		transfer := f.draft("BOLT", "4")
		// Both wait for somebody else, and then go on at the same moment.
		busy, err := f.pool.Begin(t.Context())
		require.NoError(t, err)
		_, err = busy.Exec(t.Context(), `SELECT 1 FROM transfer_orders WHERE id=$1 FOR UPDATE`, transfer)
		require.NoError(t, err)
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.atOnce("approver", transferPath(transfer)+"/approve", nil)
		}()
		require.Eventually(t, func() bool {
			return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == 2
		}, 5*time.Second, 10*time.Millisecond)
		require.NoError(t, busy.Rollback(t.Context()))
		<-done
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='distribution.transfer_approved' AND entity_id=$1::text`, fmt.Sprint(transfer)))
		stock := f.id(`SELECT qty::bigint FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, f.from, f.bolts)
		f.atOnce("sender", transferPath(transfer)+"/dispatch", line(transfer, "4"))
		require.Equal(t, stock-4, f.id(`SELECT qty::bigint FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, f.from, f.bolts))
		f.atOnce("receiver", transferPath(transfer)+"/receive", line(transfer, "3"))
		require.Equal(t, "IN_TRANSIT 3 1", f.text(`SELECT t.status||' '||TRIM_SCALE(l.quantity_received)||' '||t.receipts FROM transfer_orders t JOIN transfer_order_lines l ON l.transfer_order_id=t.id WHERE t.id=$1`, transfer))
		f.atOnce("closer", transferPath(transfer)+"/close", url.Values{"reason": {"gone"}})
		f.agrees()
	}
	require.Equal(t, "190 0 10", f.ledger())

	// The same page sent twice writes one transfer down.
	c := f.people["creator"]
	form, _ := formTo(t, c.do(http.MethodGet, "/distribution/transfers/new", nil, nil).Body.String(), "/distribution/transfers")
	form["from_warehouse_id"], form["to_warehouse_id"], form["product"], form["qty"] = []string{fmt.Sprint(f.from)}, []string{fmt.Sprint(f.to)}, []string{"BOLT" + f.suffix}, []string{"1"}
	before := f.id(`SELECT COUNT(*) FROM transfer_orders WHERE company_id=$1`, f.company)
	f.atOnce("creator", "/distribution/transfers", form)
	require.Equal(t, before+1, f.id(`SELECT COUNT(*) FROM transfer_orders WHERE company_id=$1`, f.company))
}

// TestGoodsOnHoldDoNotLeave, unless they go where they are on hold as well.
func TestGoodsOnHoldDoNotLeave(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 5, 2)
	transfer := f.approved("BOLT", "5")
	hold := func(warehouse int64) {
		f.exec(`INSERT INTO qms_holds(company_id,reference_module,reference_id,product_id,warehouse_id,reason,status,created_by) VALUES($1,'MANUAL',1,$3,$2,'rust','ACTIVE',$4)`, f.company, warehouse, f.bolts, f.staff())
	}
	hold(f.from)
	require.Contains(t, f.step("sender", transfer, "dispatch", nil), "rust")
	require.Equal(t, "APPROVED 5@2", f.status(transfer)+" "+f.here(f.from, f.bolts))
	hold(f.to)
	f.step("sender", transfer, "dispatch", nil)
	require.Equal(t, "IN_TRANSIT 0@0", f.status(transfer)+" "+f.here(f.from, f.bolts))
	f.step("receiver", transfer, "receive", nil)
	require.Equal(t, "RECEIVED 5@2", f.status(transfer)+" "+f.here(f.to, f.bolts), "what is on hold there can still arrive")
}

// TestNamedPiecesArriveWithTheirTransfer: serial numbers that somebody named when the goods left are in the other
// warehouse once all of them have come.
func TestNamedPiecesArriveWithTheirTransfer(t *testing.T) {
	f := newTransferSuite(t)
	f.exec(`UPDATE products SET track_serial=TRUE WHERE id=$1`, f.bolts)
	_, err := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil).PostInbound(t.Context(), inventory.InboundInput{Code: "IN" + f.suffix, WarehouseID: f.from, ProductID: f.bolts, Qty: 3, UnitCost: 2, ActorID: f.staff(), RefModule: "PROCUREMENT", SerialNumbers: []string{"S1", "S2", "S3"}})
	require.NoError(t, err)
	transfer := f.approved("BOLT", "2")
	page := f.step("sender", transfer, "dispatch", nil)
	require.Contains(t, page, "0/2")
	_, keeper := f.everything("keeper", f.company)
	movement := f.id(`SELECT id FROM inventory_tx WHERE company_id=$1 AND ref_module='TRANSFER_ORDER'`, f.company)
	form := url.Values{"product_id": {fmt.Sprint(f.bolts)}, "what": {"left"}, "movement_id": {fmt.Sprint(movement)}, "warehouse_id": {"0"}, "note": {""}}
	for _, serial := range []string{"S1", "S3"} {
		form.Add("serial_id", f.text(`SELECT id::text FROM inventory_serials WHERE product_id=$1 AND serial_number=$2`, f.bolts, serial))
	}
	_, page = keeper.tell("/inventory/lots/serials", form)
	require.Contains(t, page, "were saved")
	pieces := func() string {
		return f.text(`SELECT STRING_AGG(serial_number||' '||CASE WHEN left_tx_id IS NOT NULL THEN 'away' WHEN warehouse_id=$2 THEN 'here' ELSE 'there' END,', ' ORDER BY serial_number) FROM inventory_serials WHERE product_id=$1`, f.bolts, f.from)
	}
	require.Equal(t, "S1 away, S2 here, S3 away", pieces())
	f.step("receiver", transfer, "receive", url.Values{"quantity": {"1"}})
	require.Equal(t, "S1 away, S2 here, S3 away", pieces(), "nobody knows yet which one it is")
	f.step("receiver", transfer, "receive", nil)
	require.Equal(t, "S1 there, S2 here, S3 there", pieces())

	// One that nobody took comes back as itself.
	again := f.approved("BOLT", "1")
	f.step("sender", again, "dispatch", nil)
	form["movement_id"], form["serial_id"] = []string{f.text(`SELECT MAX(id)::text FROM inventory_tx WHERE company_id=$1 AND ref_module='TRANSFER_ORDER'`, f.company)}, []string{f.text(`SELECT id::text FROM inventory_serials WHERE product_id=$1 AND serial_number='S2'`, f.bolts)}
	_, page = keeper.tell("/inventory/lots/serials", form)
	require.Contains(t, page, "were saved")
	require.Equal(t, "S1 there, S2 away, S3 there", pieces())
	f.back(again, "nobody was there")
	require.Equal(t, "S1 there, S2 here, S3 there", pieces())
}

// TestGoodsOnTheirWayCount: they are worth something, nobody orders them once more, and planning knows when they come.
func TestGoodsOnTheirWayCount(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 9, 2)
	f.arrive(f.to, f.bolts, "", 0, 1, 2)
	f.exec(`UPDATE products SET min_stock=4,reorder_target=4,preferred_supplier_id=(SELECT id FROM suppliers WHERE company_id=$1) WHERE id=$2`, f.company, f.bolts)
	_, keeper := f.everything("keeper", f.company)
	short := func() string {
		rows, err := sqlc.New(f.pool).ProductsToReorder(t.Context(), f.company)
		require.NoError(t, err)
		if len(rows) == 0 {
			return "nothing"
		}
		return fmt.Sprint(rows[0].Qty)
	}
	planned := func() string {
		_, page := keeper.tell("/mrp/planning-runs", nil)
		require.Contains(t, messages(page), "Planning is done")
		return f.text(`SELECT COALESCE(STRING_AGG(r.release_date-$2::date||' '||TRIM_SCALE(r.quantity),', '),'nothing') FROM mrp_planning_recommendations r WHERE r.run_id=(SELECT MAX(id) FROM mrp_planning_runs WHERE company_id=$1)`, f.company, shared.BusinessToday())
	}
	_, page := keeper.tell("/mrp/planning-policies", url.Values{"product_id": {fmt.Sprint(f.bolts)}, "warehouse_id": {fmt.Sprint(f.to)}, "order_type": {"BUY"}, "lead_days": {"0"}, "safety_stock": {"4"}, "lot_sizing": {"LOT_FOR_LOT"}, "lot_quantity": {"0"}})
	require.Contains(t, messages(page), "The rule was saved")
	value := func() string {
		page := keeper.do(http.MethodGet, "/inventory/valuation", nil, nil).Body.String()
		return fmt.Sprint(strings.Contains(page, "On the way"), " ", regexp.MustCompile(`GRAND TOTAL</td>\s*<td[^>]*>([^<]*)`).FindStringSubmatch(page)[1])
	}
	figures := func() string {
		k, err := dashboard.NewService(f.pool).GetKPIs(t.Context(), f.company, dashboard.Access{Inventory: true})
		require.NoError(t, err)
		return fmt.Sprint(*k.TotalInventoryValue, " ", *k.LowStockItems)
	}
	require.Equal(t, "3", short())
	require.NotEqual(t, "nothing", planned())
	require.Equal(t, "20 0", figures())
	before := value()
	require.Regexp(t, "^false .*20", before)

	transfer := f.approved("BOLT", "3")
	f.step("sender", transfer, "dispatch", nil)
	require.Equal(t, "nothing", short(), "they are coming")
	f.exec(`UPDATE products SET min_stock=10 WHERE id=$1`, f.bolts)
	require.Equal(t, "20 0", figures())
	f.exec(`UPDATE products SET min_stock=4 WHERE id=$1`, f.bolts)
	require.Equal(t, "nothing", planned())
	require.Equal(t, "true"+strings.TrimPrefix(before, "false"), value(), "worth as much as before")
	f.step("closer", transfer, "close", url.Values{"reason": {"gone"}})
	require.Equal(t, "3", short())
}

// TestGoodsLeaveTheAccountThatTheyWerePutInto, although another one is chosen while they are on their way.
func TestGoodsLeaveTheAccountThatTheyWerePutInto(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 20, 2)
	choose := func(chosen bool) { // for this company or the installation
		if chosen {
			f.exec(`UPDATE account_mappings SET key='inventory.transfer.in_transit' WHERE key='set aside' AND (company_id=$1 OR company_id IS NULL)`, f.company)
		} else {
			f.exec(`UPDATE account_mappings SET key='set aside' WHERE key='inventory.transfer.in_transit' AND (company_id=$1 OR company_id IS NULL)`, f.company)
		}
	}
	t.Cleanup(func() { choose(true) })
	choose(false)
	arrives, lost := f.approved("BOLT", "5"), f.approved("BOLT", "4")
	f.step("sender", arrives, "dispatch", nil)
	f.step("sender", lost, "dispatch", nil)
	require.Equal(t, "40 0 0", f.ledger())
	choose(true)
	f.step("receiver", arrives, "receive", url.Values{"quantity": {"2"}})
	f.step("receiver", arrives, "receive", nil)
	require.Equal(t, "40 0 0", f.ledger(), "they were never in the account that was chosen since")
	f.step("closer", lost, "close", url.Values{"reason": {"gone"}})
	require.Equal(t, "32 0 8", f.ledger())

	// And from one account to another.
	again := f.approved("BOLT", "3")
	f.step("sender", again, "dispatch", nil)
	require.Equal(t, "26 6 8", f.ledger())
	other := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,'ASSET') RETURNING id`, "WAY2"+f.suffix[8:])
	f.exec(`UPDATE account_mappings SET account_id=$1 WHERE company_id=$2 AND key='inventory.transfer.in_transit'`, other, f.company)
	f.step("receiver", again, "receive", nil)
	require.Equal(t, "32 0 8", f.ledger())
	require.EqualValues(t, 0, f.balance(other))
}

// TestALotGivesNoMoreThanItHolds: to several lines of a transfer, and to two transfers at the same moment.
func TestALotGivesNoMoreThanItHolds(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.milk, "SOON", 5, 4, 100)
	f.arrive(f.from, f.milk, "LATE", 50, 8, 100)
	taken := func(transfer int64) string {
		return f.text(`SELECT STRING_AGG(o.lot_number||' '||TRIM_SCALE(-l.qty),', ' ORDER BY x.id,o.expiry_date) FROM transfer_order_lines x JOIN inventory_tx t ON t.code='TO-'||x.id||'-OUT' JOIN inventory_tx_lines l ON l.tx_id=t.id JOIN inventory_lots o ON o.id=l.lot_id WHERE x.transfer_order_id=$1`, transfer)
	}
	both := f.approved("MILK SOON", "3", "MILK SOON", "3")
	require.Contains(t, messages(f.step("sender", both, "dispatch", nil)), "lot")
	require.Equal(t, "APPROVED 12@100 SOON 4 5, LATE 8 50", f.status(both)+" "+f.here(f.from, f.milk))

	// A line without a lot leaves what the next one names.
	mixed := f.approved("MILK", "2", "MILK SOON", "1")
	f.step("sender", mixed, "dispatch", nil)
	require.Equal(t, "SOON 2, SOON 1", taken(mixed))
	rest := f.approved("MILK", "2", "MILK SOON", "1")
	f.step("sender", rest, "dispatch", nil)
	require.Equal(t, "LATE 2, SOON 1", taken(rest))

	// Two at once want four each of a lot that has six. The stock would do for both, with another lot.
	f.arrive(f.from, f.milk, "MORE", 90, 8, 100)
	first, second := f.approved("MILK LATE", "4"), f.approved("MILK LATE", "4")
	busy, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = busy.Exec(t.Context(), `SELECT 1 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2 FOR UPDATE`, f.from, f.milk)
	require.NoError(t, err)
	forms := map[int64]url.Values{}
	for _, transfer := range []int64{first, second} {
		form, _ := formTo(t, f.people["sender"].do(http.MethodGet, transferPath(transfer), nil, nil).Body.String(), transferPath(transfer)+"/dispatch")
		require.Equal(t, []string{"LATE"}, form["lot_number"])
		forms[transfer] = form
	}
	var wg sync.WaitGroup
	for transfer, form := range forms {
		client := f.signIn("sender")
		wg.Go(func() { client.do(http.MethodPost, transferPath(transfer)+"/dispatch", form, nil) })
	}
	require.Eventually(t, func() bool {
		return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`) == 2
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, busy.Rollback(t.Context()))
	wg.Wait()
	require.Equal(t, "APPROVED IN_TRANSIT", f.text(`SELECT STRING_AGG(status,' ' ORDER BY status) FROM transfer_orders WHERE id=ANY($1)`, []int64{first, second}))
	require.Equal(t, "10@100 LATE 2 50, MORE 8 90", f.here(f.from, f.milk))
}

// TestPiecesThatHaveArrivedAreNotNamedAsGone: the page of lots offers the movement of a transfer only as long as pieces
// are away with it, and says what to do when some came and some are lost.
func TestPiecesThatHaveArrivedAreNotNamedAsGone(t *testing.T) {
	f := newTransferSuite(t)
	f.exec(`UPDATE products SET track_serial=TRUE WHERE id=$1`, f.bolts)
	_, err := inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, nil).PostInbound(t.Context(), inventory.InboundInput{Code: "IN" + f.suffix, WarehouseID: f.from, ProductID: f.bolts, Qty: 6, UnitCost: 2, ActorID: f.staff(), RefModule: "PROCUREMENT", SerialNumbers: []string{"S1", "S2", "S3", "S4", "S5", "S6"}})
	require.NoError(t, err)
	_, keeper := f.everything("keeper", f.company)
	code := func(transfer int64) string {
		return f.text(`SELECT 'TO-'||id||'-OUT' FROM transfer_order_lines WHERE transfer_order_id=$1`, transfer)
	}
	offered := func(transfer int64) bool {
		page := keeper.do(http.MethodGet, fmt.Sprintf("/inventory/lots?product_id=%d", f.bolts), nil, nil).Body.String()
		return regexp.MustCompile(`<option value="\d+">[^<]*` + code(transfer) + `</option>`).MatchString(page)
	}
	say := func(what string, transfer, place int64, serials ...string) string {
		form := url.Values{"product_id": {fmt.Sprint(f.bolts)}, "what": {what}, "movement_id": {f.text(`SELECT id::text FROM inventory_tx WHERE code=$1`, code(transfer))}, "warehouse_id": {fmt.Sprint(place)}, "note": {""}}
		for _, serial := range serials {
			form.Add("serial_id", f.text(`SELECT id::text FROM inventory_serials WHERE product_id=$1 AND serial_number=$2`, f.bolts, serial))
		}
		_, page := keeper.tell("/inventory/lots/serials", form)
		return messages(page)
	}
	pieces := func() string {
		return f.text(`SELECT STRING_AGG(serial_number||' '||status||CASE WHEN warehouse_id=$2 THEN '' ELSE ' there' END,', ' ORDER BY serial_number) FROM inventory_serials WHERE product_id=$1`, f.bolts, f.from)
	}
	whole := f.approved("BOLT", "2")
	f.step("sender", whole, "dispatch", nil)
	require.True(t, offered(whole))
	f.step("receiver", whole, "receive", nil)
	require.False(t, offered(whole), "both have arrived, whichever they are")
	require.Contains(t, say("left", whole, 0, "S1"), "have not come back")
	require.NotContains(t, pieces(), "VOID")
	require.Contains(t, say("found", whole, f.to, "S1", "S2"), "were saved")

	part := f.approved("BOLT", "3")
	f.step("sender", part, "dispatch", nil)
	require.Contains(t, say("left", part, 0, "S3", "S4", "S5"), "were saved")
	f.step("receiver", part, "receive", url.Values{"quantity": {"2"}})
	page := f.step("closer", part, "close", url.Values{"reason": {"one fell off"}})
	require.Contains(t, page, "Some of these serial numbers have arrived and some are lost")
	require.Contains(t, page, "S3, S4, S5")
	require.False(t, offered(part), "all of them are named")
	require.Contains(t, say("found", part, f.to, "S3", "S5"), "were saved")
	require.Equal(t, "S1 IN_STOCK there, S2 IN_STOCK there, S3 IN_STOCK there, S4 VOID, S5 IN_STOCK there, S6 IN_STOCK", pieces())
	require.NotContains(t, f.people["viewer"].do(http.MethodGet, transferPath(part), nil, nil).Body.String(), "Some of these serial numbers", "it is clear now")
	require.Contains(t, say("left", part, 0, "S6"), "have not come back", "one is lost, and it has a name")

	// A movement of an earlier release has no company of its own.
	last := f.approved("BOLT", "1")
	f.step("sender", last, "dispatch", nil)
	f.exec(`UPDATE inventory_tx SET company_id=NULL,ref_module='ADJUSTMENT',code='OLD'||code WHERE code=$1`, code(last))
	form := url.Values{"product_id": {fmt.Sprint(f.bolts)}, "what": {"left"}, "movement_id": {f.text(`SELECT id::text FROM inventory_tx WHERE code=$1`, "OLD"+code(last))}, "serial_id": {f.text(`SELECT id::text FROM inventory_serials WHERE product_id=$1 AND serial_number='S6'`, f.bolts)}}
	_, page = keeper.tell("/inventory/lots/serials", form)
	require.Contains(t, messages(page), "were saved")
	require.Contains(t, pieces(), "S6 VOID")
}

// TestNobodyIsToldToBuyWhatIsOnItsWay: the page of the stock counts like the button for reorder requests.
func TestNobodyIsToldToBuyWhatIsOnItsWay(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.bolts, "", 0, 9, 2)
	f.arrive(f.to, f.bolts, "", 0, 1, 2)
	f.exec(`UPDATE products SET min_stock=5 WHERE id=$1`, f.bolts)
	_, keeper := f.everything("keeper", f.company)
	asks := func() string {
		page := keeper.do(http.MethodGet, "/inventory/dashboard", nil, nil).Body.String()
		if found := regexp.MustCompile(fmt.Sprintf(`/procurement/prs\?product_id=%d&(?:amp;)?qty=([0-9.]+)`, f.bolts)).FindStringSubmatch(page); found != nil {
			return found[1]
		}
		return "nothing"
	}
	require.Equal(t, "4", asks())
	some, all := f.approved("BOLT", "3"), f.approved("BOLT", "1")
	f.step("sender", some, "dispatch", nil)
	require.Equal(t, "1", asks())
	f.step("sender", all, "dispatch", nil)
	require.Equal(t, "nothing", asks())
}

// TestLotsOnTheirWayExpireAsWell: whoever looks after the stock is told, although they are in no warehouse.
func TestLotsOnTheirWayExpireAsWell(t *testing.T) {
	f := newTransferSuite(t)
	f.arrive(f.from, f.milk, "SOON", 5, 4, 100)
	transfer := f.approved("MILK", "4")
	f.step("sender", transfer, "dispatch", nil)
	f.exec(`UPDATE companies SET expiry_notice_days=10 WHERE id=$1`, f.company)
	lots, err := sqlc.New(f.pool).LotsAboutToExpire(t.Context(), pgtype.Date{Time: shared.BusinessToday(), Valid: true})
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(lots, func(lot sqlc.LotsAboutToExpireRow) bool { return lot.CompanyID == f.company && lot.LotNumber == "SOON" }))
}
