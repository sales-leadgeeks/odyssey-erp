//go:build integration

package main

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// freightSuite is a company that has chosen its accounts for freight, with a carrier that is a supplier, and people who
// each do one thing with freight. The clerk and the boss of the matching suite do everything.
type freightSuite struct {
	*matchingSuite
	carrier, haulier int64 // the carrier, and the supplier that it is
	accounts         map[string]int64
	goods            *inventory.Service
	people           map[string]*sweepClient
}

func newFreightSuite(t *testing.T) *freightSuite {
	f := &freightSuite{matchingSuite: newMatchingSuite(t), accounts: map[string]int64{}, people: map[string]*sweepClient{}}
	for name, account := range map[string]struct {
		kind string
		keys []string
	}{
		"stock": {"ASSET", []string{"GRN grn.inventory", "INVENTORY inventory.adjustment.inventory"}}, "grir": {"LIABILITY", []string{"GRN grn.grir"}}, "loss": {"EXPENSE", []string{"INVENTORY inventory.adjustment.loss", "INVENTORY inventory.adjustment.gain", "AR ar.return.cogs"}},
		"accrued": {"LIABILITY", []string{"FREIGHT freight.accrued"}}, "difference": {"EXPENSE", []string{"FREIGHT freight.difference"}}, "expense": {"EXPENSE", []string{"FREIGHT freight.expense"}}, "own": {"EXPENSE", []string{"FREIGHT freight.own"}},
		"payable": {"LIABILITY", []string{"AP ap.invoice.ap", "AP ap.payment.ap", "AP ap.debit_note.ap"}}, "vat": {"ASSET", []string{"AP ap.invoice.tax_input"}}, "way": {"ASSET", []string{"INVENTORY inventory.transfer.in_transit"}},
	} {
		f.accounts[name] = f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$2,$3) RETURNING id`, strings.ToUpper(name[:3])+f.suffix[8:], name, account.kind)
		for _, key := range account.keys {
			module, key, _ := strings.Cut(key, " ")
			f.choose(module, key, f.accounts[name])
		}
	}
	f.haulier = f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,'Haulier',$2) RETURNING id`, "H"+f.suffix, f.company)
	f.carrier = f.haul("JNE", f.haulier)
	for name, may := range map[string][]string{
		"shipper": {shared.PermLogisticsFreightManage}, "accountant": {shared.PermFinanceGLEdit, shared.PermLogisticsFreightView}, "payer": {"finance.ap.create", shared.PermLogisticsFreightView}, "buyer": {"procurement.view"}, "viewer": {shared.PermLogisticsFreightView},
	} {
		f.user(name, f.company, may...)
		f.people[name] = f.signIn(name)
	}
	f.goods = inventory.NewService(inventory.NewRepository(f.pool), nil, nil, inventory.ServiceConfig{}, integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool)))
	return f
}

func (f *freightSuite) choose(module, key string, account int64) {
	f.t.Helper()
	f.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4) ON CONFLICT (module,key,company_id) DO UPDATE SET account_id=EXCLUDED.account_id`, module, key, account, f.company)
}

// haul is a carrier of the company with a supplier, or without one (0).
func (f *freightSuite) haul(name string, supplier int64) int64 {
	f.t.Helper()
	return f.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,supplier_id,created_by,updated_by) SELECT $1,$2,$2,NULLIF($3::bigint,0),MAX(id),MAX(id) FROM users RETURNING id`, f.company, name, supplier)
}

func chargePath(charge int64) string { return fmt.Sprintf("/logistics/freight/%d", charge) }

// charge writes the bill of the carrier down on the page: what it is for, and changes to the form in pairs.
func (f *freightSuite) charge(amount string, goods []string, change ...string) int64 {
	f.t.Helper()
	id, said := f.enter("clerk", amount, goods, change...)
	require.NotZero(f.t, id, messages(said))
	return id
}

func (f *freightSuite) enter(who, amount string, goods []string, change ...string) (int64, string) {
	f.t.Helper()
	const path = "/logistics/freight/new"
	client := f.people[who]
	if client == nil {
		client = f.clerk
	}
	form, found := formTo(f.t, client.do(http.MethodGet, path, nil, nil).Body.String(), path)
	require.True(f.t, found)
	form["goods"] = goods
	form.Set("amount", amount)
	form.Set("carrier_id", fmt.Sprint(f.carrier))
	for i := 0; i < len(change); i += 2 {
		require.Contains(f.t, form, change[i])
		form.Set(change[i], change[i+1])
	}
	before := f.id(`SELECT COALESCE(MAX(id),0) FROM freight_charges WHERE company_id=$1`, f.company)
	_, said := client.tell(path, form)
	if id := f.id(`SELECT COALESCE(MAX(id),0) FROM freight_charges WHERE company_id=$1`, f.company); id != before {
		return id, said
	}
	return 0, said
}

// step presses a button of the page of a charge.
func (f *freightSuite) step(client *sweepClient, charge int64, name string, change ...string) string {
	f.t.Helper()
	form, found := formTo(f.t, client.do(http.MethodGet, chargePath(charge), nil, nil).Body.String(), chargePath(charge)+"/"+name)
	require.True(f.t, found, "no way to %s", name)
	for i := 0; i < len(change); i += 2 {
		form.Set(change[i], change[i+1])
	}
	_, said := client.tell(chargePath(charge)+"/"+name, form)
	return messages(said)
}

func (f *freightSuite) balances(names ...string) string {
	f.t.Helper()
	ids := make([]int64, len(names))
	for i, name := range names {
		ids[i] = f.accounts[name]
	}
	return f.text(`SELECT STRING_AGG(TRIM_SCALE(COALESCE((SELECT SUM(l.debit-l.credit) FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id AND e.status='POSTED' WHERE l.account_id=a.id),0))::text,' ' ORDER BY a.n) FROM UNNEST($1::bigint[]) WITH ORDINALITY a(id,n)`, ids)
}

// here is what the warehouse has of a product and at what average cost.
func (f *freightSuite) here(product int64) string {
	return f.text(`SELECT COALESCE((SELECT TRIM_SCALE(qty)||'@'||TRIM_SCALE(avg_cost) FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),'0')`, f.warehouse, product)
}

func (f *freightSuite) moves(product int64, quantity float64, code, module, of string) error {
	_, err := f.goods.PostAdjustment(f.t.Context(), inventory.AdjustmentInput{Code: code + f.suffix, WarehouseID: f.warehouse, ProductID: product, Qty: quantity, ActorID: f.id(`SELECT id FROM users WHERE LOWER(email)=LOWER($1)`, f.email("staffA")), RefModule: module, CostOf: of})
	return err
}

// agrees sees that the open charges are what waits in the account of accrued freight, and that nothing about the stock is
// reported as a difference.
func (f *freightSuite) agrees() {
	f.t.Helper()
	require.Equal(f.t, f.text(`SELECT TRIM_SCALE(-COALESCE(SUM(c.base_amount),0))::text FROM freight_charges c WHERE c.company_id=$1 AND c.status='POSTED' AND c.source<>'TRIP'
		AND NOT EXISTS (SELECT 1 FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id WHERE l.freight_charge_id=c.id AND i.status IN ('POSTED','PAID') AND l.quantity>0)`, f.company), f.balances("accrued"))
	found, err := inventory.Differences(f.t.Context(), f.pool, f.company)
	require.NoError(f.t, err)
	require.Empty(f.t, found)
}

func (f *freightSuite) receipt(order int64) string {
	return f.text(`SELECT number FROM grns WHERE id=(SELECT MAX(id) FROM grns WHERE po_id=$1)`, order)
}

func (f *freightSuite) orderNumber(order int64) string {
	return f.text(`SELECT number FROM pos WHERE id=$1`, order)
}

// TestFreightReachesTheGoodsAndTheLedger follows one order from the freight that is expected for it to the payment of the
// carrier. The charge is there before the goods, and is posted when the last of them arrive.
func TestFreightReachesTheGoodsAndTheLedger(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := f.order(bolts, "4", "10x1000")
	trace := func() string {
		return f.clerk.do(http.MethodGet, fmt.Sprintf("/procurement/pos/%d/trace", order), nil, nil).Body.String()
	}
	charge := f.charge("500", []string{"ORDER " + f.orderNumber(order)}, "tax_pct", "1.1", "document_number", "JNE-1")
	require.Regexp(t, `^FRC-\d{4}-\d{5}$`, f.text(`SELECT number FROM freight_charges WHERE id=$1`, charge))
	require.Equal(t, "4000 0 -4000", f.balances("stock", "accrued", "grir"), "saving a charge posts nothing")
	page := trace()
	for _, missing := range []string{"6 of BOLT" + f.suffix + " has not arrived", "has not been posted", "4 of BOLT" + f.suffix + " has not been billed"} {
		require.Contains(t, page, missing)
	}

	f.receive(order, bolts, "2")
	require.Equal(t, "6@1000", f.here(bolts), "some are still missing")
	f.receive(order, bolts, "4")
	require.Equal(t, "10@1050", f.here(bolts), "the charge was posted with the last goods")
	require.Equal(t, "10500 -500 0", f.balances("stock", "accrued", "difference"))
	f.agrees()
	require.Contains(t, trace(), "The bill of the carrier for")

	// The bill is more than expected: somebody else accepts the difference, and it is a difference in the ledger.
	require.Contains(t, f.step(f.clerk, charge, "invoice"), "created")
	bill := f.id(`SELECT MAX(id) FROM ap_invoices WHERE company_id=$1`, f.company)
	require.Equal(t, fmt.Sprintf("%d JNE-1 505.50", f.haulier), f.text(`SELECT supplier_id||' '||supplier_document_number||' '||total FROM ap_invoices WHERE id=$1`, bill), "500 and 1.1 percent")
	require.Equal(t, "MATCHED", f.text(`SELECT status FROM ap_matching_runs WHERE ap_invoice_id=$1 ORDER BY id DESC LIMIT 1`, bill))
	named := `<td data-verbatim>Biaya pengiriman ` + f.text(`SELECT number FROM freight_charges WHERE id=$1`, charge) + " (" + f.orderNumber(order) + ")"
	for _, path := range []string{"/finance/ap/invoices/%d", "/finance/ap/matching/%d"} {
		require.Contains(t, f.clerk.do(http.MethodGet, fmt.Sprintf(path, bill), nil, nil).Body.String(), named, "in both languages")
	}
	line := f.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, bill)
	f.clerk.tell(fmt.Sprintf("/finance/ap/matching/%d", bill), url.Values{"document_number": {"JNE-1"}, "due_date": {"2027-01-31"}, "line_id": {line}, "quantity:" + line: {"1"}, "unit_price:" + line: {"530"}, "tax_pct:" + line: {"1.1"}})
	f.matchingSuite.post(f.clerk, bill)
	require.Equal(t, "DRAFT", f.text(`SELECT status FROM ap_invoices WHERE id=$1`, bill), "30 more than the charge")
	f.accept(f.boss, bill)
	f.matchingSuite.post(f.clerk, bill)
	require.Equal(t, "POSTED 535.83", f.status(bill))
	require.Equal(t, "10500 0 30 5.83 -535.83", f.balances("stock", "accrued", "difference", "vat", "payable"))
	f.agrees()

	f.clerk.tell("/finance/ap/payments", url.Values{"supplier_id": {fmt.Sprint(f.haulier)}, "amount": {"535.83"}, "paid_at": {time.Now().Format(time.DateOnly)}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(bill)}, "allocation_amount": {"535.83"}})
	require.Equal(t, "PAID", f.text(`SELECT status FROM ap_invoices WHERE id=$1`, bill))
	goods := f.draft("po", order)
	f.matchingSuite.post(f.clerk, goods)
	page = trace()
	for _, there := range []string{f.receipt(order), f.text(`SELECT number FROM freight_charges WHERE id=$1`, charge), f.text(`SELECT number FROM ap_invoices WHERE id=$1`, bill), f.text(`SELECT number FROM ap_invoices WHERE id=$1`, goods),
		f.text(`SELECT number FROM ap_payments WHERE company_id=$1`, f.company), "10.000,00", "500,00", "1.050", "IDR 30,00", "Invoice " + f.text(`SELECT number FROM ap_invoices WHERE id=$1`, goods) + " has not been paid in full"} {
		require.Contains(t, page, there)
	}
	require.Equal(t, 1, strings.Count(page[strings.Index(page, "What is missing"):strings.Index(page, "Billed less received")], "<li>"), "only the payment of the goods")
}

// TestFreightOfGoodsThatAreGone: what was sold before the bill came is a cost, and goods that arrived later take nothing.
func TestFreightOfGoodsThatAreGone(t *testing.T) {
	f := newFreightSuite(t)
	bolts, nuts := f.product(f.company, "BOLT"), f.product(f.company, "NUT")
	order := f.order(bolts, "10", "10x1000", "10x1000")
	first := f.receipt(order)
	require.NoError(t, f.moves(bolts, -7, "S1", "DELIVERY", ""))
	charge := f.charge("100", []string{"RECEIPT " + first})
	page := f.clerk.do(http.MethodGet, chargePath(charge), nil, nil).Body.String()
	require.Contains(t, page, "30,00", "the page says before that three of ten are there")
	require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
	require.Equal(t, "3@1010", f.here(bolts))
	require.Equal(t, "3030 -100 70", f.balances("stock", "accrued", "difference"))
	f.agrees()

	// Ten more arrive and three are sold: first in, first out, so none of the first ten is left.
	f.receive(order, bolts, "10")
	require.NoError(t, f.moves(bolts, -3, "S2", "DELIVERY", ""))
	late := f.charge("50", []string{"RECEIPT " + first})
	f.step(f.clerk, late, "post")
	require.Equal(t, "0.00 50.00", f.text(`SELECT in_stock||' '||amount FROM freight_allocations WHERE charge_id=$1`, late))
	// Two that were sold come back. They do not push others out.
	require.NoError(t, f.moves(bolts, 2, "R1", "RETURN_DELIVERY", "S2"+f.suffix))
	back := f.charge("40", []string{"RECEIPT " + first})
	f.step(f.clerk, back, "post")
	require.Equal(t, "8.00 2.0000", f.text(`SELECT in_stock||' '||still_there FROM freight_allocations WHERE charge_id=$1`, back))
	f.agrees()

	// Everything is gone: all of it is a cost, and there is no stock to revalue.
	other := f.order(nuts, "5", "5x1000")
	require.NoError(t, f.moves(nuts, -5, "S3", "DELIVERY", ""))
	gone := f.charge("33.33", []string{"ORDER " + f.orderNumber(other)})
	f.step(f.clerk, gone, "post")
	require.Equal(t, "0.00", f.text(`SELECT in_stock::text FROM freight_allocations WHERE charge_id=$1`, gone))
	require.Equal(t, "0@0", f.here(nuts))
	f.agrees()
}

// TestFreightIsDividedAsChosen: by value, quantity or weight, with the last cents on the last line.
func TestFreightIsDividedAsChosen(t *testing.T) {
	f := newFreightSuite(t)
	heavy, light, plain := f.product(f.company, "HEAVY"), f.product(f.company, "LIGHT"), f.product(f.company, "PLAIN")
	f.exec(`UPDATE products SET weight_kg=9 WHERE id=$1`, heavy)
	f.exec(`UPDATE products SET weight_kg=0.5 WHERE id=$1`, light)
	order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('MIXED'||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, f.supplier, f.company)
	receipt := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('MIXED'||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, f.supplier, f.warehouse, f.company)
	for product, line := range map[int64][2]string{heavy: {"1", "100"}, light: {"2", "350"}} {
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,$3::numeric,$4::numeric)`, order, product, line[0], line[1])
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3::numeric,$4::numeric)`, receipt, product, line[0], line[1])
	}
	f.clerk.tell(fmt.Sprintf("/procurement/grns/%d/post", receipt), nil)
	shares := func(charge int64) string {
		return f.text(`SELECT STRING_AGG(p.name||' '||a.amount,', ' ORDER BY a.grn_line_id) FROM freight_allocations a JOIN products p ON p.id=a.product_id WHERE a.charge_id=$1`, charge)
	}
	strip := func(text string) string { return strings.ReplaceAll(text, f.suffix, "") }
	inOrder := func(heavyShare, lightShare string) string { // as the lines were written
		if f.id(`SELECT product_id FROM grn_lines WHERE grn_id=$1 ORDER BY id LIMIT 1`, receipt) == heavy {
			return "HEAVY " + heavyShare + ", LIGHT " + lightShare
		}
		return "LIGHT " + lightShare + ", HEAVY " + heavyShare
	}
	f.exec(`UPDATE products SET name=TRIM(TRAILING $2 FROM name) WHERE company_id=$1`, f.company, f.suffix)
	for basis, want := range map[string][2]string{"VALUE": {"12.50", "87.50"}, "QUANTITY": {"33.33", "66.67"}, "WEIGHT": {"90.00", "10.00"}} {
		charge := f.charge("100", []string{"RECEIPT MIXED" + f.suffix}, "basis", basis)
		require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
		got := strip(shares(charge))
		if basis == "QUANTITY" && f.id(`SELECT product_id FROM grn_lines WHERE grn_id=$1 ORDER BY id LIMIT 1`, receipt) == light {
			want = [2]string{"33.34", "66.66"} // rounded down, and the last line has the cent
		}
		require.Equal(t, inOrder(want[0], want[1]), got, basis)
		require.Equal(t, "100.00", f.text(`SELECT SUM(amount)::text FROM freight_allocations WHERE charge_id=$1`, charge))
	}
	f.agrees()

	// Without a weight nobody guesses.
	unknown := f.order(plain, "3", "3x1000")
	charge := f.charge("100", []string{"ORDER " + f.orderNumber(unknown)}, "basis", "WEIGHT")
	require.Contains(t, f.clerk.do(http.MethodGet, chargePath(charge), nil, nil).Body.String(), "Enter the weight of PLAIN")
	_, said := f.clerk.tell(chargePath(charge)+"/post", url.Values{"version": {f.text(`SELECT EXTRACT(EPOCH FROM updated_at)::text FROM freight_charges WHERE id=$1`, charge)}})
	require.Contains(t, messages(said), "Enter the weight of PLAIN")
	form, _ := formTo(t, f.clerk.do(http.MethodGet, fmt.Sprintf("/masterdata/products/%d/edit", plain), nil, nil).Body.String(), fmt.Sprintf("/masterdata/products/%d/edit", plain))
	form.Set("weight_kg", "2.5")
	form.Set("tax_id", f.text(`SELECT MIN(id)::text FROM taxes`))
	f.clerk.tell(fmt.Sprintf("/masterdata/products/%d/edit", plain), form)
	require.Equal(t, "2.5000", f.text(`SELECT weight_kg::text FROM products WHERE id=$1`, plain))
	require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
}

// TestFreightOfATransfer raises the cost of the goods where they have arrived.
func TestFreightOfATransfer(t *testing.T) {
	f := newFreightSuite(t)
	bolts, shop := f.product(f.company, "BOLT"), f.httpSuite.warehouse(f.company, "S")
	f.order(bolts, "10", "10x1000")
	transfer := f.id(`INSERT INTO transfer_orders(company_id,transfer_number,from_warehouse_id,to_warehouse_id,status,created_by) SELECT $1,'TO-1',$2,$3,'APPROVED',MAX(id) FROM users RETURNING id`, f.company, f.warehouse, shop)
	f.exec(`INSERT INTO transfer_order_lines(company_id,transfer_order_id,product_id,quantity_requested) VALUES($1,$2,$3,4)`, f.company, transfer, bolts)
	charge := f.charge("80", []string{"TRANSFER TO-1"})
	require.Contains(t, f.clerk.do(http.MethodGet, chargePath(charge), nil, nil).Body.String(), "The goods have not arrived yet")
	for _, step := range []string{"dispatch", "receive"} {
		form, found := formTo(t, f.clerk.do(http.MethodGet, transferPath(transfer), nil, nil).Body.String(), transferPath(transfer)+"/"+step)
		require.True(t, found, step)
		f.clerk.tell(transferPath(transfer)+"/"+step, form)
	}
	require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
	require.Equal(t, "6@1000 4@1020", f.text(`SELECT STRING_AGG(TRIM_SCALE(qty)||'@'||TRIM_SCALE(avg_cost),' ' ORDER BY warehouse_id=$1) FROM inventory_balances WHERE product_id=$2`, shop, bolts))
	require.Equal(t, "10080 -80 0 0", f.balances("stock", "accrued", "difference", "way"))
	branch := f.id(`SELECT branch_id FROM warehouses WHERE id=$1`, shop)
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id JOIN source_links x ON x.je_id=e.id WHERE x.module='LOGISTICS.FREIGHT' AND e.company_id=$1 AND l.dim_branch_id=$2`, f.company, branch), "in the books of the branch where the goods are")
	f.agrees()
}

// TestFreightIsUndoneInFull, also when the goods have moved in between or other accounts have been chosen.
func TestFreightIsUndoneInFull(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := f.order(bolts, "7", "7x1000")
	require.NoError(t, f.moves(bolts, -1, "S0", "DELIVERY", ""))
	before := f.here(bolts) + " " + f.balances("stock", "accrued", "difference")
	charge := f.charge("100.01", []string{"ORDER " + f.orderNumber(order)})
	f.step(f.clerk, charge, "post")
	require.NotEqual(t, before, f.here(bolts)+" "+f.balances("stock", "accrued", "difference"))
	require.Contains(t, f.step(f.clerk, charge, "undo", "reason", " "), "Give a reason")
	require.Contains(t, f.step(f.clerk, charge, "undo", "reason", "wrong order"), "The posting was undone")
	require.Equal(t, before, f.here(bolts)+" "+f.balances("stock", "accrued", "difference"), "as if it had never been")
	f.agrees()

	// Half of what is there is sold before the next one is undone: the other half comes out of the stock, the rest out of
	// the costs. The accounts are those of the posting, whatever has been chosen since.
	f.step(f.clerk, charge, "post")
	require.NoError(t, f.moves(bolts, -3, "S1", "DELIVERY", ""))
	old := f.balances("accrued", "difference")
	for _, key := range []string{"freight.accrued", "freight.difference"} {
		f.choose("FREIGHT", key, f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,'EXPENSE') RETURNING id`, key[8:11]+f.suffix[8:]))
	}
	stock := f.id(`SELECT ROUND(SUM(qty*avg_cost))::bigint FROM inventory_balances WHERE product_id=$1`, bolts)
	f.step(f.clerk, charge, "undo", "reason", "wrong again")
	require.NotEqual(t, old, f.balances("accrued", "difference"))
	require.Equal(t, "0", f.balances("accrued"))
	require.Equal(t, "3@1000", f.here(bolts))
	require.EqualValues(t, 43, stock-3000, "it was worth 42.86 more")
	require.Equal(t, "3000", f.balances("stock"))
	require.Equal(t, "-42.86", f.balances("difference"), "what the sale took with it")

	// What had been sold before the posting and comes back has no freight to give up.
	nuts := f.product(f.company, "NUT")
	second := f.order(nuts, "10", "10x1000")
	require.NoError(t, f.moves(nuts, -4, "S2", "DELIVERY", ""))
	other := f.charge("100", []string{"ORDER " + f.orderNumber(second)})
	f.choose("FREIGHT", "freight.accrued", f.accounts["accrued"])
	f.step(f.clerk, other, "post")
	require.Equal(t, "6@1010", f.here(nuts))
	require.NoError(t, f.moves(nuts, 2, "R2", "RETURN_DELIVERY", "S2"+f.suffix))
	f.step(f.clerk, other, "undo", "reason", "x")
	require.Equal(t, "8@1000", f.here(nuts))
	require.Equal(t, "11000 0", f.balances("stock", "accrued"))

	// A charge on an invoice stays, and so does everything in a closed month.
	f.choose("FREIGHT", "freight.accrued", f.accounts["accrued"])
	f.choose("FREIGHT", "freight.difference", f.accounts["difference"])
	f.step(f.clerk, charge, "post")
	f.step(f.clerk, charge, "invoice")
	version := url.Values{"version": {f.text(`SELECT EXTRACT(EPOCH FROM updated_at)::text FROM freight_charges WHERE id=$1`, charge)}, "reason": {"x"}}
	_, said := f.clerk.tell(chargePath(charge)+"/undo", version)
	require.Contains(t, messages(said), "void that invoice first")
	f.clerk.tell(fmt.Sprintf("/finance/ap/invoices/%d/void", f.id(`SELECT MAX(id) FROM ap_invoices WHERE company_id=$1`, f.company)), url.Values{"reason": {"typo"}})
	state := func() string { return f.here(bolts) + " " + f.balances("stock", "accrued", "difference") }
	was := state()
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$1,code,start_date,end_date,'HARD_CLOSED' FROM periods WHERE $2::date BETWEEN start_date AND end_date ON CONFLICT (period_id,company_id) DO UPDATE SET status='HARD_CLOSED'`, f.company, shared.BusinessToday())
	_, said = f.clerk.tell(chargePath(charge)+"/undo", version)
	require.Contains(t, messages(said), "period")
	require.Equal(t, was, state())
	require.Equal(t, "POSTED", f.text(`SELECT status FROM freight_charges WHERE id=$1`, charge))
}

// adjust moves goods by themselves: in at a cost, or without one at that of the stock, or out.
func (f *freightSuite) adjust(warehouse, product int64, quantity, cost float64, code, of string) {
	f.t.Helper()
	_, err := f.goods.PostAdjustment(f.t.Context(), inventory.AdjustmentInput{Code: code + f.suffix, WarehouseID: warehouse, ProductID: product, Qty: quantity, UnitCost: cost, CostFromStock: cost == 0, CostOf: of, ActorID: f.id(`SELECT id FROM users WHERE LOWER(email)=LOWER($1)`, f.email("staffA")), RefModule: "SUITE"})
	require.NoError(f.t, err)
}

// moveOver takes goods to another warehouse.
func (f *freightSuite) moveOver(from, to, product int64, quantity float64, code string) {
	f.t.Helper()
	_, _, err := f.goods.PostTransfer(f.t.Context(), inventory.TransferInput{Code: code + f.suffix, ProductID: product, Qty: quantity, SrcWarehouse: from, DstWarehouse: to, ActorID: f.id(`SELECT id FROM users WHERE LOWER(email)=LOWER($1)`, f.email("staffA"))})
	require.NoError(f.t, err)
}

// TestUndoneFreightLeavesTheOldCost: posting raises the cost of everything in the warehouse, so what is left of it is in all
// that is left there, whichever goods the charge was for.
func TestUndoneFreightLeavesTheOldCost(t *testing.T) {
	f := newFreightSuite(t)
	shop := f.httpSuite.warehouse(f.company, "S")
	for i, test := range []struct {
		name          string
		old, new      int
		cost          float64
		posted, after string
		then          func(product int64, code string)
	}{
		{"some are sold", 10, 10, 1000, "20@1050", "10@1000", func(product int64, code string) { require.NoError(t, f.moves(product, -10, code, "DELIVERY", "")) }},
		{"many old ones", 100, 10, 1000, "110@1009.0909", "10@1000", func(product int64, code string) { require.NoError(t, f.moves(product, -100, code, "DELIVERY", "")) }},
		{"cheap ones", 100, 10, 1, "110@10.0909", "10@1", func(product int64, code string) { require.NoError(t, f.moves(product, -100, code, "DELIVERY", "")) }},
		{"what was sold comes back", 10, 10, 1000, "20@1050", "15@1000", func(product int64, code string) {
			require.NoError(t, f.moves(product, -10, code, "DELIVERY", ""))
			require.NoError(t, f.moves(product, 5, code+"BACK", "RETURN_DELIVERY", code+f.suffix))
		}},
		{"some are found", 10, 10, 1000, "20@1050", "25@1000", func(product int64, code string) { f.adjust(f.warehouse, product, 5, 0, code, "") }},
		{"others arrive", 10, 10, 1000, "20@1050", "30@1000", func(product int64, code string) { f.adjust(f.warehouse, product, 10, 1000, code, "") }},
		{"all are sold", 10, 10, 1000, "20@1050", "0@0", func(product int64, code string) { require.NoError(t, f.moves(product, -20, code, "DELIVERY", "")) }},
		{"some are in a shop", 10, 10, 1000, "20@1050", "12@1000", func(product int64, code string) {
			f.moveOver(f.warehouse, shop, product, 10, code+"A")
			f.moveOver(shop, f.warehouse, product, 2, code+"B")
		}},
	} {
		product, code := f.product(f.company, fmt.Sprint("P", i)), fmt.Sprint("M", i)
		f.adjust(f.warehouse, product, float64(test.old), test.cost, code+"OLD", "")
		order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, f.supplier, f.company)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,$3,$4)`, order, product, test.new, test.cost)
		receipt := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, f.supplier, f.warehouse, f.company)
		f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,$4)`, receipt, product, test.new, test.cost)
		f.clerk.tell(fmt.Sprintf("/procurement/grns/%d/post", receipt), nil)
		charge := f.charge("1000", []string{"ORDER " + f.orderNumber(order)})
		require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
		require.Equal(t, test.posted, f.here(product), test.name)
		test.then(product, code)
		require.Contains(t, f.step(f.clerk, charge, "undo", "reason", "x"), "The posting was undone")
		require.Equal(t, test.after, f.here(product), test.name)
		f.agrees()
	}
	require.Equal(t, "8@1000", f.text(`SELECT TRIM_SCALE(qty)||'@'||TRIM_SCALE(avg_cost) FROM inventory_balances WHERE warehouse_id=$1 AND qty>0`, shop), "also where they are now")
	require.Equal(t, "0", f.balances("accrued"))
	require.Equal(t, f.text(`SELECT TRIM_SCALE(SUM(ROUND(b.qty*b.avg_cost,2)))::text FROM inventory_balances b JOIN warehouses w ON w.id=b.warehouse_id JOIN branches h ON h.id=w.branch_id WHERE h.company_id=$1`, f.company), f.balances("stock"))
}

// TestUndoneFreightWasNeverThere does the same with two products in any order, but one of them has freight. Once that is
// undone, both cost the same. Goods that were sold with freight and come back after it was undone are not among them: they
// return at the cost at which they left, so nothing that was sold before an undo comes back here.
func TestUndoneFreightWasNeverThere(t *testing.T) {
	f := newFreightSuite(t)
	shop := f.httpSuite.warehouse(f.company, "S")
	for _, seed := range []int64{1, 2, 5, 6, 8, 23, 24, 26} {
		random := rand.New(rand.NewSource(seed))
		products := []int64{f.product(f.company, fmt.Sprint("WITH", seed)), f.product(f.company, fmt.Sprint("WITHOUT", seed))}
		both := func(do func(product int64, name string)) {
			for i, product := range products {
				do(product, fmt.Sprint(seed, "-", i, "-"))
			}
		}
		there := func(warehouse int64) int {
			return int(f.id(`SELECT COALESCE((SELECT qty FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),0)::bigint`, warehouse, products[0]))
		}
		var receipts, sales []string
		var open []int64
		undo := func(i int) {
			require.Contains(t, f.step(f.clerk, open[i], "undo", "reason", "x"), "The posting was undone")
			open, sales = append(open[:i], open[i+1:]...), nil
		}
		done := map[string]int{}
		for i := range 45 {
			what, place := "", []int64{f.warehouse, shop}[random.Intn(2)]
			switch action := random.Intn(12); {
			case action < 3 || i < 2:
				what = "receipt"
				quantity, cost := 1+random.Intn(60), fmt.Sprintf("%.4f", 1+random.Float64()*[]float64{5, 5000}[random.Intn(2)])
				both(func(product int64, name string) {
					order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, f.supplier, f.company)
					f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,$3,$4::text::numeric)`, order, product, quantity, cost)
					receipt := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, f.supplier, place, f.company)
					f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3,$4::text::numeric)`, receipt, product, quantity, cost)
					f.clerk.tell(fmt.Sprintf("/procurement/grns/%d/post", receipt), nil)
					if product == products[0] {
						receipts = append(receipts, f.text(`SELECT number FROM grns WHERE id=$1`, receipt))
					}
				})
			case action < 5:
				what = "sale"
				if there(place) == 0 {
					continue
				}
				quantity, code := 1+random.Intn(there(place)), fmt.Sprint("SALE", i)
				both(func(product int64, name string) { f.adjust(place, product, -float64(quantity), 0, name+code, "") })
				sales = append(sales, fmt.Sprint(code, " ", quantity, " ", place))
			case action == 5:
				what = "customer returns"
				if len(sales) == 0 {
					continue
				}
				var code string
				var quantity, from int64
				_, err := fmt.Sscan(sales[len(sales)-1], &code, &quantity, &from)
				require.NoError(t, err)
				sales = sales[:len(sales)-1]
				both(func(product int64, name string) {
					f.adjust(from, product, float64(quantity), 0, name+code+"BACK", name+code+f.suffix)
				})
			case action < 8:
				what = "transfer"
				if there(place) == 0 {
					continue
				}
				quantity, other := 1+random.Intn(there(place)), f.warehouse+shop-place
				both(func(product int64, name string) {
					f.moveOver(place, other, product, float64(quantity), fmt.Sprint(name, "MOVE", i))
				})
			case action == 8:
				what = "found"
				if there(place) == 0 {
					continue
				}
				both(func(product int64, name string) { f.adjust(place, product, 3, 0, fmt.Sprint(name, "FOUND", i), "") })
			case action < 11:
				what = "freight"
				charge := f.charge(fmt.Sprintf("%.2f", 1+random.Float64()*9000), []string{"RECEIPT " + receipts[random.Intn(len(receipts))]})
				require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
				open = append(open, charge)
			default:
				what = "undo"
				if len(open) == 0 {
					continue
				}
				undo(random.Intn(len(open)))
			}
			done[what]++
		}
		for len(open) > 0 {
			undo(random.Intn(len(open)))
		}
		for _, place := range []int64{f.warehouse, shop} {
			var with, without, much float64
			require.NoError(t, f.pool.QueryRow(t.Context(), `SELECT a.avg_cost::float8,b.avg_cost::float8,(a.qty-b.qty)::float8 FROM inventory_balances a JOIN inventory_balances b ON b.warehouse_id=a.warehouse_id WHERE a.warehouse_id=$1 AND a.product_id=$2 AND b.product_id=$3`, place, products[0], products[1]).Scan(&with, &without, &much))
			require.Zero(t, much)
			require.InDelta(t, without, with, 0.005, "each average is rounded to four decimals: %d %v", seed, done)
		}
		f.agrees()
		require.Equal(t, "0", f.balances("accrued"))
	}
}

// TestFreightOnMaterialInProduction: what production orders hold is worth more and less with its freight, too, and that is
// in the account of work in progress. What is in an article already stays there.
func TestFreightOnMaterialInProduction(t *testing.T) {
	b := newBooks(t, "")
	accrued := b.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'accrued','LIABILITY',$2) RETURNING id`, "ACC"+b.suffix[8:], b.company)
	for key, account := range map[string]int64{"GRN grn.inventory": b.stock, "GRN grn.grir": accrued, "FREIGHT freight.accrued": accrued, "FREIGHT freight.difference": b.loss} {
		module, key, _ := strings.Cut(key, " ")
		b.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, module, key, account, b.company)
	}
	supplier := b.id(`SELECT MIN(id) FROM suppliers WHERE company_id=$1`, b.company)
	_, clerk := b.everything("clerk", b.company)
	f := &freightSuite{matchingSuite: &matchingSuite{httpSuite: b.httpSuite, company: b.company, supplier: supplier, warehouse: b.store, clerk: clerk}}
	f.carrier = f.haul("JNE", supplier)
	worth := func(when, stock, progress string) {
		t.Helper()
		require.Equal(t, stock+" "+progress, b.account(b.stock)+" "+b.account(b.progress), when)
		found, err := inventory.Differences(t.Context(), f.pool, f.company)
		require.NoError(t, err)
		require.Empty(t, found)
	}
	b.receives(b.paint, "P", 90, 10, 0)
	order := f.order(b.leg, "10", "10x1000")
	charge := f.charge("1000", []string{"ORDER " + f.orderNumber(order)})
	f.step(f.clerk, charge, "post")
	_, path := b.order("3")
	b.tells(b.operator, path+"/materials/issue", b.issues(path, "6", "0.3", "P"), "The material was issued")
	b.takes(path, "1")
	require.Equal(t, "4@1100 4@1100 1@2200", b.stocked(b.store, b.leg)+" "+b.stocked(b.wip, b.leg)+" "+b.stocked(b.store, b.table))
	worth("with freight", "4400", "4400")
	require.Contains(t, f.step(f.clerk, charge, "undo", "reason", "x"), "The posting was undone")
	require.Equal(t, "4@1000 4@1000 1@2200", b.stocked(b.store, b.leg)+" "+b.stocked(b.wip, b.leg)+" "+b.stocked(b.store, b.table), "an article is not made again")
	worth("undone", "4000", "4000")
	b.agrees("undone", 0)

	// Two are used and one goes back.
	b.takes(path, "1")
	b.tells(b.operator, path+"/materials/return", b.issues(path, "1", "", ""), "The material went back")
	worth("later", "5000", "1000")

	// Goods can arrive where an order holds some of the same: the freight raises the cost of both.
	f.warehouse = b.wip
	here := f.order(b.leg, "3", "3x1000")
	worth("four at the workplace, one of them held", "8000", "1000")
	charge = f.charge("400", []string{"ORDER " + f.orderNumber(here)})
	f.step(f.clerk, charge, "post")
	require.Equal(t, "4@1100", b.stocked(b.wip, b.leg))
	worth("freight at the workplace", "8300", "1100")
	f.step(f.clerk, charge, "undo", "reason", "x")
	worth("and undone", "8000", "1000")
}

// TestFreightOfReceiptsOfAnEarlierRelease: it named their movements after the number of the receipt and the product.
func TestFreightOfReceiptsOfAnEarlierRelease(t *testing.T) {
	f := newFreightSuite(t)
	bolts, nuts := f.product(f.company, "BOLT"), f.product(f.company, "NUT")
	for _, product := range []int64{bolts, nuts} {
		order := f.order(product, "10", "10x1000", "10x1000")
		receipt := f.id(`SELECT id FROM grns WHERE po_id=$1`, order)
		number, reference := f.text(`SELECT number FROM grns WHERE id=$1`, receipt), receipt
		if product == nuts {
			reference++ // the movement of another receipt with this number
		}
		f.exec(`WITH m AS (UPDATE inventory_tx SET code='GRN-'||$2||'-'||$3::bigint,ref_id=uuid_generate_v5(uuid_nil(),'GRN:'||$4::bigint||':'||$3::bigint) WHERE code LIKE 'GRN-'||$1::bigint||'-%' RETURNING id,code) UPDATE inventory_cards k SET tx_code=m.code FROM m WHERE k.tx_id=m.id`, receipt, number, product, reference)
		require.NoError(t, f.moves(product, -8, fmt.Sprint("S", product), "DELIVERY", ""))
		f.receive(order, product, "10")
		charge := f.charge("100", []string{"RECEIPT " + number})
		f.step(f.clerk, charge, "post")
		want := map[int64]string{bolts: "20.00 2.0000", nuts: "0.00 0.0000"}[product]
		require.Equal(t, want, f.text(`SELECT in_stock||' '||still_there FROM freight_allocations WHERE charge_id=$1`, charge))
		f.agrees()
	}
}

// TestAChargeIsBilledOnce: several charges of a carrier can be on one invoice, and each is on one at a time.
func TestAChargeIsBilledOnce(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	goods := []string{"ORDER " + f.orderNumber(f.order(bolts, "10", "10x1000"))}
	posted := func(amount string, change ...string) int64 {
		charge := f.charge(amount, goods, change...)
		require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
		return charge
	}
	first, second, third := posted("100"), posted("50"), posted("25", "carrier_id", fmt.Sprint(f.haul("TIKI", f.supplier)))
	page := f.clerk.do(http.MethodGet, chargePath(first), nil, nil).Body.String()
	require.Contains(t, page, fmt.Sprintf(`name="charge_id" value="%d"`, second))
	require.NotContains(t, page, fmt.Sprintf(`name="charge_id" value="%d"`, third), "another supplier")
	_, said := f.clerk.tell(chargePath(first)+"/invoice", url.Values{"charge_id": {fmt.Sprint(third)}, "due_date": {"2027-01-31"}})
	require.Contains(t, messages(said), "one supplier in one currency")

	// Two people at the same moment, each with another number of the bill.
	var bills []func()
	for _, number := range []string{"A", "B"} {
		client := f.signIn("clerk")
		bills = append(bills, func() {
			client.do(http.MethodPost, chargePath(first)+"/invoice", url.Values{"charge_id": {fmt.Sprint(second)}, "due_date": {"2027-01-31"}, "document_number": {number}}, nil)
		})
	}
	f.queue(`SELECT 1 FROM freight_charges WHERE id=$1 FOR UPDATE`, first, bills...)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ap_invoices WHERE company_id=$1`, f.company), "one invoice")
	bill := f.id(`SELECT id FROM ap_invoices WHERE company_id=$1`, f.company)
	require.Equal(t, "150.00", f.text(`SELECT total::text FROM ap_invoices WHERE id=$1`, bill))

	// The bill turns out to be for the second one alone: the first is open again once that is posted.
	form := url.Values{"document_number": {f.text(`SELECT supplier_document_number FROM ap_invoices WHERE id=$1`, bill)}, "due_date": {"2027-01-31"}}
	for charge, quantity := range map[int64]string{first: "0", second: "1"} {
		line := f.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1 AND freight_charge_id=$2`, bill, charge)
		form.Add("line_id", line)
		form.Set("quantity:"+line, quantity)
		form.Set("unit_price:"+line, f.text(`SELECT freight_total::text FROM freight_charges WHERE id=$1`, charge))
		form.Set("tax_pct:"+line, "0")
	}
	f.clerk.tell(fmt.Sprintf("/finance/ap/matching/%d", bill), form)
	f.matchingSuite.post(f.clerk, bill)
	require.Equal(t, "POSTED 50.00", f.status(bill))
	require.Equal(t, "-125 0", f.balances("accrued", "difference"))
	f.agrees()
	require.Contains(t, f.step(f.clerk, first, "invoice", "document_number", "C"), "created")
	again := f.id(`SELECT MAX(id) FROM ap_invoices WHERE company_id=$1`, f.company)
	f.matchingSuite.post(f.clerk, again)
	require.Equal(t, "-25", f.balances("accrued"))
	f.agrees()

	// The carrier gives something back: the charge is settled, so it is a difference.
	note := f.id(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,currency,subtotal,total,status,created_by) SELECT 'N'||$1,supplier_id,id,'IDR',10,10,'DRAFT',(SELECT MAX(id) FROM users) FROM ap_invoices WHERE id=$2 RETURNING id`, f.suffix, bill)
	f.clerk.do(http.MethodPost, fmt.Sprintf("/finance/ap/debit-notes/%d/post", note), nil, nil)
	require.Equal(t, "POSTED", f.text(`SELECT status FROM ap_debit_notes WHERE id=$1`, note))
	require.Equal(t, "-25 -10", f.balances("accrued", "difference"))
	f.agrees()

	// What is voided is open again, in the ledger and on the page.
	f.clerk.tell(fmt.Sprintf("/finance/ap/invoices/%d/void", again), url.Values{"reason": {"typo"}})
	require.Equal(t, "-125", f.balances("accrued"))
	f.agrees()
	require.Contains(t, f.clerk.do(http.MethodGet, chargePath(first), nil, nil).Body.String(), "Waiting for the bill")

	// Without a supplier there is nobody to bill it, and the page says so.
	stray := posted("10", "carrier_id", fmt.Sprint(f.haul("POS", 0)))
	require.Contains(t, f.clerk.do(http.MethodGet, chargePath(stray), nil, nil).Body.String(), "This carrier has no supplier")
	_, said = f.clerk.tell(chargePath(stray)+"/invoice", url.Values{"due_date": {"2027-01-31"}})
	require.Contains(t, messages(said), "Choose the supplier on the page of this carrier first")
}

// TestOneBillEnteredTwice: a number of a bill that is used again is named, on saving and on every page of its charges.
func TestOneBillEnteredTwice(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := f.order(bolts, "10", "10x1000")
	f.exec(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,po_id,created_by) SELECT $1,'SHP-1','CONFIRMED','DELIVERY',$2,MAX(id) FROM users`, f.company, order)
	number := func(charge int64) string {
		return f.text(`SELECT number FROM freight_charges WHERE id=$1`, charge)
	}
	const warning, saved = "but this bill number is in use already", "The charge was saved"
	enter := func(bill, label string, change ...string) (int64, string) {
		id, said := f.enter("clerk", "100", []string{label}, append(change, "document_number", bill)...)
		require.NotZero(t, id, messages(said))
		return id, messages(said)
	}
	first, said := enter("JNE-7", "ORDER "+f.orderNumber(order))
	require.NotContains(t, said, warning)
	second, said := enter(" jne-7", "RECEIPT "+f.receipt(order))
	require.Contains(t, said, warning)
	require.Contains(t, said, number(first))
	third, _ := enter("JNE-7", "SHIPMENT SHP-1")
	names := func(charge int64) string {
		page := f.clerk.do(http.MethodGet, chargePath(charge), nil, nil).Body.String()
		var found []string
		for _, other := range []int64{first, second, third} {
			if strings.Contains(page, `<a href="`+chargePath(other)+`" data-verbatim>`) {
				found = append(found, number(other))
			}
		}
		return strings.Join(found, " ")
	}
	require.Equal(t, number(second)+" "+number(third), names(first))
	require.Equal(t, number(first)+" "+number(second), names(third))
	// Another supplier has numbers of its own, and so has another company.
	_, said = enter("JNE-7", "ORDER "+f.orderNumber(order), "carrier_id", fmt.Sprint(f.haul("TIKI", f.supplier)))
	require.NotContains(t, said, warning)
	require.Contains(t, said, saved)
	// What is set aside is no second one, and says in the list why it is there.
	f.step(f.clerk, third, "cancel", "reason", "entered twice")
	require.Equal(t, number(second), names(first))
	require.Contains(t, f.clerk.do(http.MethodGet, "/logistics/freight?status=CANCELLED", nil, nil).Body.String(), "entered twice")
	// One invoice for both is what the number stands for. A third charge with it is not on that invoice.
	for _, charge := range []int64{first, second} {
		f.step(f.clerk, charge, "post")
	}
	f.clerk.tell(chargePath(first)+"/invoice", url.Values{"charge_id": {fmt.Sprint(second)}, "due_date": {"2027-01-31"}})
	require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id WHERE i.company_id=$1`, f.company))
	require.Empty(t, names(first))
	require.Contains(t, f.step(f.clerk, third, "reopen"), "open again")
	require.Equal(t, number(first)+" "+number(second), names(third))
	f.exec(`UPDATE freight_charges SET status='CANCELLED' WHERE id=ANY($1)`, []int64{third})
	f.exec(`UPDATE freight_charges SET invoice_number='OTHER' WHERE id=ANY($1)`, []int64{first, second})
	fourth, said := enter("JNE-7", "ORDER "+f.orderNumber(order))
	require.Contains(t, said, f.text(`SELECT number FROM ap_invoices WHERE company_id=$1`, f.company), "the invoice alone has the number")
	require.Contains(t, f.clerk.do(http.MethodGet, chargePath(fourth), nil, nil).Body.String(), "This bill number is in use elsewhere")
}

// TestAChargeForTwoOrders is on both of their pages, on each with its part. The parts add up to the whole.
func TestAChargeForTwoOrders(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	orders := []int64{f.order(bolts, "10", "10x1000"), f.order(bolts, "20", "20x1000"), f.order(bolts, "30", "30x1000")}
	var goods []string
	for _, order := range orders {
		goods = append(goods, "RECEIPT "+f.receipt(order))
	}
	charge := f.charge("100", goods, "basis", "QUANTITY")
	f.step(f.clerk, charge, "post")
	f.step(f.clerk, charge, "invoice")
	bill := f.id(`SELECT MAX(id) FROM ap_invoices WHERE company_id=$1`, f.company)
	line := f.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, bill)
	f.clerk.tell(fmt.Sprintf("/finance/ap/matching/%d", bill), url.Values{"document_number": {"X"}, "due_date": {"2027-01-31"}, "line_id": {line}, "quantity:" + line: {"1"}, "unit_price:" + line: {"110"}, "tax_pct:" + line: {"0"}})
	f.accept(f.boss, bill)
	f.matchingSuite.post(f.clerk, bill)
	// 16.66, 33.33 and 50.01 of 100; and of 110 and of 10 as much, to the cent.
	for i, want := range [][3]string{{"16,66", "18,33", "IDR 1,67"}, {"33,33", "36,66", "IDR 3,33"}, {"50,01", "55,01", "IDR 5,00"}} {
		page := f.clerk.do(http.MethodGet, fmt.Sprintf("/procurement/pos/%d/trace", orders[i]), nil, nil).Body.String()
		for _, amount := range want {
			require.Contains(t, page, ">"+amount+"<", "order %d", i)
		}
		require.NotContains(t, page, "IDR 10,00")
	}
}

// TestFreightInAnotherCurrency waits at the rate of the day on which it was posted. What the invoice makes of it, at its
// own rate, is a difference.
func TestFreightInAnotherCurrency(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := f.order(bolts, "10", "10x1000")
	rated := func(rate string) {
		f.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
		f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE,$1::text::numeric,'MANUAL',NOW())`, rate)
	}
	rated("16000")
	charge := f.charge("10", []string{"ORDER " + f.orderNumber(order)}, "currency", "USD")
	f.step(f.clerk, charge, "post")
	require.Equal(t, "10@17000", f.here(bolts))
	require.Equal(t, "-160000", f.balances("accrued"))
	rated("16250.5")
	f.step(f.clerk, charge, "invoice")
	bill := f.id(`SELECT MAX(id) FROM ap_invoices WHERE company_id=$1`, f.company)
	f.matchingSuite.post(f.clerk, bill)
	require.Equal(t, "POSTED 10.00", f.status(bill))
	require.Equal(t, "0 2505 -162505", f.balances("accrued", "difference", "payable"))
	f.agrees()

	// The last goods arrive while somebody gives the charge another currency: it waits, or it would have the wrong rate.
	late := f.order(bolts, "", "1x1000")
	charge = f.charge("10", []string{"ORDER " + f.orderNumber(late)})
	receipt := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('LATE'||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, late, f.supplier, f.warehouse, f.company)
	f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,1,1000)`, receipt, bolts)
	f.queue(`UPDATE freight_charges SET currency='USD',updated_at=clock_timestamp() WHERE id=$1`, charge, func() {
		f.clerk.do(http.MethodPost, fmt.Sprintf("/procurement/grns/%d/post", receipt), nil, nil)
	})
	require.Equal(t, "POSTED CALCULATED", f.text(`SELECT g.status||' '||c.status FROM grns g,freight_charges c WHERE g.id=$1 AND c.id=$2`, receipt, charge))
	f.agrees()
}

// TestOwnTripsAndCustomers: what an own trip has cost moves out of the expenses in which it is and waits for no bill, and
// freight to customers is an expense.
func TestOwnTripsAndCustomers(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := "ORDER " + f.orderNumber(f.order(bolts, "10", "10x1000"))
	trip := f.id(`WITH u AS (SELECT MAX(id) AS id FROM users),f AS (INSERT INTO fleets(company_id,fleet_name,fleet_code,fleet_type,created_by) SELECT $1,'F','F','OWN',id FROM u RETURNING id),
		v AS (INSERT INTO vehicles(company_id,fleet_id,vehicle_registration,license_plate,vehicle_type,created_by) SELECT $1,f.id,'V','B 1 FRC','VAN',u.id FROM f,u RETURNING id),d AS (INSERT INTO drivers(company_id,driver_code,driver_name,license_number,license_class,created_by) SELECT $1,'D','D','D','B',id FROM u RETURNING id)
		INSERT INTO trips(company_id,trip_number,status,vehicle_id,driver_id,actual_start_at,created_by) SELECT $1,'TRP-1','IN_PROGRESS',v.id,d.id,NOW(),u.id FROM v,d,u RETURNING id`, f.company)
	cost := func(kind, amount string) {
		page := f.clerk.do(http.MethodGet, tripAt(trip), nil, nil).Body.String()
		form, found := formTo(t, page, tripAt(trip)+"/costs")
		require.True(t, found)
		form.Set("kind", kind)
		form.Set("amount", amount)
		f.clerk.tell(tripAt(trip)+"/costs", form)
	}
	cost("FUEL", "70")
	cost("TOLL", "30")
	charge := f.charge("", []string{order}, "source", "TRIP", "trip_id", fmt.Sprint(trip))
	require.Equal(t, "100.0000 2", f.text(`SELECT freight_total||' '||(SELECT COUNT(*) FROM trip_costs WHERE freight_charge_id=c.id) FROM freight_charges c WHERE id=$1`, charge))
	_, said := f.clerk.tell(fmt.Sprintf("%s/costs/%d/remove", tripAt(trip), f.id(`SELECT MIN(id) FROM trip_costs WHERE trip_id=$1`, trip)), nil)
	require.Contains(t, messages(said), "This cost is part of FRC-")
	cost("PARKING", "5")
	id, said := f.enter("clerk", "", []string{order}, "source", "TRIP", "trip_id", fmt.Sprint(trip))
	require.Equal(t, "5.0000", f.text(`SELECT freight_total::text FROM freight_charges WHERE id=$1`, id), "only what is in no other charge: "+messages(said))
	id, said = f.enter("clerk", "", []string{order}, "source", "TRIP")
	require.Zero(t, id)
	require.Contains(t, said, "Choose the trip")
	id, said = f.enter("clerk", "", []string{order}, "source", "TRIP", "trip_id", fmt.Sprint(trip))
	require.Zero(t, id)
	require.Contains(t, said, "no costs that are in no other charge")
	f.step(f.clerk, charge, "post")
	require.Equal(t, "10@1010", f.here(bolts))
	require.Equal(t, "10100 -100 0", f.balances("stock", "own", "accrued"))
	page := f.clerk.do(http.MethodGet, chargePath(charge), nil, nil).Body.String()
	require.NotContains(t, page, chargePath(charge)+"/invoice", "nobody sends a bill")
	f.agrees()

	// Set aside, its costs are free for another charge.
	f.step(f.clerk, charge, "undo", "reason", "x")
	require.Contains(t, f.step(f.clerk, charge, "cancel", "reason", "wrong order"), "The charge was set aside")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(freight_charge_id) FROM trip_costs WHERE trip_id=$1`, trip))
	require.Contains(t, f.step(f.clerk, charge, "reopen"), "The charge is open again")
	require.EqualValues(t, 3, f.id(`SELECT COUNT(freight_charge_id) FROM trip_costs WHERE trip_id=$1`, trip))

	outbound := f.charge("40", nil, "purpose", "EXPENSE")
	f.step(f.clerk, outbound, "post")
	require.Equal(t, "40 -40 0", f.balances("expense", "accrued", "difference"))
	require.Equal(t, "10@1000", f.here(bolts))
	f.agrees()
	f.step(f.clerk, outbound, "undo", "reason", "x")
	require.Equal(t, "0 0", f.balances("expense", "accrued"))
}

// TestFreightNeedsItsAccounts: a company that has not chosen them posts nothing, and its page says which are missing.
func TestFreightNeedsItsAccounts(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := f.order(bolts, "4", "10x1000")
	f.exec(`UPDATE account_mappings SET key='aside.'||key WHERE module='FREIGHT'`) // also those of the installation
	t.Cleanup(func() { f.exec(`UPDATE account_mappings SET key=REPLACE(key,'aside.','') WHERE module='FREIGHT'`) })
	charge := f.charge("100", []string{"ORDER " + f.orderNumber(order)})
	page := f.clerk.do(http.MethodGet, chargePath(charge), nil, nil).Body.String()
	require.Contains(t, page, "Freight is not posted before its accounts are chosen in the account mapping: freight not billed yet, difference of freight")
	require.NotContains(t, page, chargePath(charge)+"/post")
	_, waits, _ := strings.Cut(page, "Freight is not posted before")
	_, link, _ := strings.Cut(waits, `href="`)
	link, _, _ = strings.Cut(link, `"`)
	require.Equal(t, http.StatusOK, f.clerk.do(http.MethodGet, link, nil, nil).Code, "%s: where they are chosen", link)
	require.Contains(t, link, "/accounting/")
	f.receive(order, bolts, "6")
	require.Equal(t, "CALCULATED", f.text(`SELECT status FROM freight_charges WHERE id=$1`, charge), "the receipt does not fail")
	require.Equal(t, "10@1000", f.here(bolts))
	_, said := f.clerk.tell(chargePath(charge)+"/post", url.Values{"version": {f.text(`SELECT EXTRACT(EPOCH FROM updated_at)::text FROM freight_charges WHERE id=$1`, charge)}})
	require.Contains(t, messages(said), "Freight is not posted")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM freight_allocations WHERE charge_id=$1`, charge))
}

// TestWhoDoesWhatWithFreight: each step needs its own permission, nobody reaches the charges of another company, and two
// at once do it once.
func TestWhoDoesWhatWithFreight(t *testing.T) {
	f := newFreightSuite(t)
	bolts := f.product(f.company, "BOLT")
	order := f.order(bolts, "10", "10x1000")
	goods := []string{"ORDER " + f.orderNumber(order)}
	charge, said := f.enter("shipper", "100", goods)
	require.NotZero(t, charge, messages(said))
	stranger, _, _ := f.httpSuite.company("B")
	_, outsider := f.everything("outsider", stranger)
	f.people["outsider"] = outsider
	trace := fmt.Sprintf("/procurement/pos/%d/trace", order)
	for _, route := range []struct {
		method, path, may string
	}{
		{"GET", "/logistics/freight", "shipper accountant payer viewer outsider"}, {"GET", "/logistics/freight/new", "shipper outsider"}, {"POST", "/logistics/freight/new", "shipper outsider"},
		{"GET", chargePath(charge), "shipper accountant payer viewer"}, {"GET", chargePath(charge) + "/edit", "shipper"}, {"POST", chargePath(charge) + "/edit", "shipper"}, {"GET", trace, "buyer"},
		{"POST", chargePath(charge) + "/invoice", "payer"}, {"POST", chargePath(charge) + "/undo", "accountant"}, {"POST", chargePath(charge) + "/reopen", "shipper"}, {"POST", chargePath(charge) + "/cancel", "shipper"},
	} {
		for who, client := range f.people {
			code := client.do(route.method, route.path, url.Values{}, nil).Code
			switch {
			case strings.Contains(" "+route.may+" ", " "+who+" "):
				require.NotContains(t, []int{http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError}, code, "%s: %s %s", who, route.method, route.path)
			case who == "outsider":
				require.Equal(t, http.StatusNotFound, code, "%s %s", route.method, route.path)
			default:
				require.Equal(t, http.StatusForbidden, code, "%s: %s %s", who, route.method, route.path)
			}
		}
	}
	require.Equal(t, "CALCULATED 0", f.text(`SELECT status||' '||postings FROM freight_charges WHERE id=$1`, charge))
	require.Equal(t, http.StatusForbidden, f.people["shipper"].do(http.MethodPost, chargePath(charge)+"/post", nil, nil).Code, "who prepares a charge does not post it")
	id, said := f.enter("outsider", "5", goods, "carrier_id", "")
	require.True(t, id == 0 || id == charge)
	require.Contains(t, said, "was not found", "an order of another company is no choice")

	form, _ := formTo(t, f.people["accountant"].do(http.MethodGet, chargePath(charge), nil, nil).Body.String(), chargePath(charge)+"/post")
	f.atOnce("accountant", chargePath(charge)+"/post", form)
	require.Equal(t, "POSTED 1", f.text(`SELECT status||' '||postings FROM freight_charges WHERE id=$1`, charge))
	require.Equal(t, "10100 -100", f.balances("stock", "accrued"))
	require.NotContains(t, f.people["buyer"].do(http.MethodGet, trace, nil, nil).Body.String(), `href="`+chargePath(charge), "no link to a page that is refused")
	require.Equal(t, http.StatusNotFound, f.people["shipper"].do(http.MethodPost, "/api/freight/charges/"+fmt.Sprint(charge)+"/pay", nil, nil).Code, "a charge is paid by paying its invoice")
	f.agrees()
}

// TestRateCardsSayWhatFreightCosts: with a lowest charge, and only while they are in use.
func TestRateCardsSayWhatFreightCosts(t *testing.T) {
	f := newFreightSuite(t)
	const form = "/logistics/rate-cards/new"
	card := func(change ...string) int64 {
		values, _ := formTo(t, f.clerk.do(http.MethodGet, form, nil, nil).Body.String(), form)
		for i := 0; i < len(change); i += 2 {
			values.Set(change[i], change[i+1])
		}
		f.clerk.tell(form, values)
		return f.id(`SELECT MAX(id) FROM rate_cards WHERE company_id=$1`, f.company)
	}
	route := []string{"origin_city", "Jakarta", "origin_country", "ID", "destination_city", "Solo", "destination_country", "ID", "currency", "IDR", "base_rate", "1000", "per_kg_rate", "50", "carrier_id", fmt.Sprint(f.carrier)}
	id := card(append(route, "minimum_charge", "5000", "max_weight_kg", "500")...)
	priced := func(weight string) string {
		charge, said := f.enter("clerk", "", nil, "source", "RATE_CARD", "rate_card_id", fmt.Sprint(id), "weight", weight, "carrier_id", "")
		if charge == 0 {
			return said
		}
		return f.text(`SELECT TRIM_SCALE(freight_total)||' '||currency||' '||carrier_id FROM freight_charges WHERE id=$1`, charge)
	}
	require.Equal(t, fmt.Sprintf("5000 IDR %d", f.carrier), priced("10"), "1500, and at least 5000")
	require.Equal(t, fmt.Sprintf("6000 IDR %d", f.carrier), priced("100"))
	require.Contains(t, priced("501"), "applies to this weight")
	require.Contains(t, f.clerk.do(http.MethodGet, "/logistics/freight/new", nil, nil).Body.String(), "Jakarta → Solo")
	f.clerk.tell(fmt.Sprintf("/logistics/rate-cards/%d/use", id), url.Values{"active": {"0"}})
	require.NotContains(t, f.clerk.do(http.MethodGet, "/logistics/freight/new", nil, nil).Body.String(), "Jakarta → Solo")
	require.Contains(t, f.clerk.do(http.MethodGet, "/logistics/rate-cards", nil, nil).Body.String(), "Pakai")
}

// TestStockAndFreightStayRightInAnyOrder does what people do with goods and their freight in any order. After each step the
// charges that are open are what waits in the ledger, a step about freight changes the account of the stock by exactly what
// the stock is worth more or less, and the two agree as far as averages with four decimals can.
func TestStockAndFreightStayRightInAnyOrder(t *testing.T) {
	done := map[string]int{}
	for _, seed := range []int64{3, 11, 42} {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			f := newFreightSuite(t)
			f.matchingSuite.t, f.httpSuite.t = t, t
			random := rand.New(rand.NewSource(seed))
			products := []int64{f.product(f.company, "A"), f.product(f.company, "B")}
			worth := func() string {
				return f.text(`SELECT TRIM_SCALE(COALESCE(SUM(ROUND(v.qty*v.avg_cost,2)),0))::text FROM inventory_balances v WHERE v.warehouse_id=$1`, f.warehouse)
			}
			number := func(text string) (value float64) {
				_, err := fmt.Sscan(text, &value)
				require.NoError(t, err)
				return value
			}
			one := func(query string) int64 {
				rows, err := f.pool.Query(t.Context(), query, f.company)
				require.NoError(t, err)
				var found []int64
				for rows.Next() {
					var id int64
					require.NoError(t, rows.Scan(&id))
					found = append(found, id)
				}
				require.NoError(t, rows.Err())
				if len(found) == 0 {
					return 0
				}
				return found[random.Intn(len(found))]
			}
			var sales []string
			drift := 0.01
			for i := range 90 {
				stock, value := number(f.balances("stock")), number(worth())
				what, freight := "", false
				switch action := random.Intn(15); {
				case action < 3 || i < 3:
					what = "receipt"
					product := products[random.Intn(2)]
					cost, quantity := fmt.Sprintf("%.4f", 1+random.Float64()*500), fmt.Sprint(1+random.Intn(40))
					order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('PO-'||nextval('pos_id_seq')||$1,$2,'APPROVED',$3) RETURNING id`, f.suffix, f.supplier, f.company)
					f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,$3::text::numeric,$4::text::numeric)`, order, product, quantity, cost)
					receipt := f.id(`INSERT INTO grns(number,po_id,supplier_id,warehouse_id,status,received_at,note,company_id) VALUES('GRN-'||nextval('grns_id_seq')||$1,$2,$3,$4,'DRAFT',NOW(),'',$5) RETURNING id`, f.suffix, order, f.supplier, f.warehouse, f.company)
					f.exec(`INSERT INTO grn_lines(grn_id,product_id,qty,unit_cost) VALUES($1,$2,$3::text::numeric,$4::text::numeric)`, receipt, product, quantity, cost)
					if random.Intn(3) == 0 { // its freight is known before, and is posted with it
						f.charge(fmt.Sprintf("%.2f", 1+random.Float64()*900), []string{"ORDER " + f.orderNumber(order)}, "basis", []string{"VALUE", "QUANTITY"}[random.Intn(2)])
					}
					f.clerk.tell(fmt.Sprintf("/procurement/grns/%d/post", receipt), nil)
					require.Equal(t, "POSTED", f.text(`SELECT status FROM grns WHERE id=$1`, receipt))
				case action < 5:
					what = "sale"
					product := products[random.Intn(2)]
					there := number(f.text(`SELECT COALESCE((SELECT qty::text FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2),'0')`, f.warehouse, product))
					if there < 1 {
						continue
					}
					quantity, code := float64(1+random.Intn(int(there))), fmt.Sprintf("SALE%d", i)
					require.NoError(t, f.moves(product, -quantity, code, "DELIVERY", ""))
					sales = append(sales, fmt.Sprint(code, " ", product, " ", quantity))
				case action == 5:
					what = "customer returns"
					if len(sales) == 0 {
						continue
					}
					var code string
					var product int64
					var quantity float64
					last := len(sales) - 1
					_, err := fmt.Sscan(sales[last], &code, &product, &quantity)
					require.NoError(t, err)
					sales = sales[:last]
					require.NoError(t, f.moves(product, quantity, code+"BACK", "RETURN_DELIVERY", code+f.suffix))
				case action < 8:
					what, freight = "charge", true
					receipt := one(`SELECT id FROM grns WHERE company_id=$1 AND status='POSTED'`)
					labels := []string{"RECEIPT " + f.text(`SELECT number FROM grns WHERE id=$1`, receipt)}
					if other := one(`SELECT id FROM grns WHERE company_id=$1 AND status='POSTED'`); other != receipt {
						labels = append(labels, "RECEIPT "+f.text(`SELECT number FROM grns WHERE id=$1`, other))
					}
					charge := f.charge(fmt.Sprintf("%.2f", 0.01+random.Float64()*900), labels, "basis", []string{"VALUE", "QUANTITY"}[random.Intn(2)])
					require.Contains(t, f.step(f.clerk, charge, "post"), "The charge was posted")
				case action < 10:
					what, freight = "undo", true
					charge := one(`SELECT id FROM freight_charges c WHERE company_id=$1 AND status='POSTED' AND NOT EXISTS (SELECT 1 FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id WHERE l.freight_charge_id=c.id AND i.status<>'VOID')`)
					if charge == 0 {
						continue
					}
					require.Contains(t, f.step(f.clerk, charge, "undo", "reason", "x"), "The posting was undone")
				case action < 13:
					what, freight = "invoice", true
					charge := one(`SELECT id FROM freight_charges c WHERE company_id=$1 AND status='POSTED' AND NOT EXISTS (SELECT 1 FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id WHERE l.freight_charge_id=c.id AND i.status<>'VOID')`)
					if charge == 0 {
						continue
					}
					f.step(f.clerk, charge, "invoice", "document_number", fmt.Sprintf("D%d", i))
					bill := f.id(`SELECT MAX(id) FROM ap_invoices WHERE company_id=$1`, f.company)
					if random.Intn(2) == 0 { // with another amount than expected
						line := f.text(`SELECT id::text FROM ap_invoice_lines WHERE ap_invoice_id=$1`, bill)
						f.clerk.tell(fmt.Sprintf("/finance/ap/matching/%d", bill), url.Values{"document_number": {fmt.Sprintf("D%d", i)}, "due_date": {"2027-01-31"}, "line_id": {line}, "quantity:" + line: {"1"}, "unit_price:" + line: {fmt.Sprintf("%.2f", 1+random.Float64()*900)}, "tax_pct:" + line: {"0"}})
						f.accept(f.boss, bill)
					}
					f.matchingSuite.post(f.clerk, bill)
					require.Equal(t, "POSTED", f.text(`SELECT status FROM ap_invoices WHERE id=$1`, bill))
				case action == 13:
					what = "goes back to the supplier"
					line := one(`SELECT l.id FROM grn_lines l JOIN grns g ON g.id=l.grn_id AND g.company_id=$1 AND g.status='POSTED' JOIN inventory_balances b ON b.warehouse_id=g.warehouse_id AND b.product_id=l.product_id AND b.qty>=1
						WHERE l.qty>COALESCE((SELECT SUM(r.quantity_returned) FROM goods_return_grn_lines r WHERE r.grn_line_id=l.id),0)`)
					if line == 0 {
						continue
					}
					f.clerk.tell(fmt.Sprintf("/procurement/grns/%d/return", f.id(`SELECT grn_id FROM grn_lines WHERE id=$1`, line)), url.Values{fmt.Sprintf("quantity_%d", line): {"1"}, "reason": {"broken"}})
					back := f.id(`SELECT MAX(id) FROM goods_return_grns WHERE company_id=$1`, f.company)
					f.clerk.tell(fmt.Sprintf("/procurement/returns/%d/confirm", back), nil)
					require.Equal(t, "CONFIRMED", f.text(`SELECT status FROM goods_return_grns WHERE id=$1`, back))
				default:
					what, freight = "void", true
					bill := one(`SELECT DISTINCT i.id FROM ap_invoices i JOIN ap_invoice_lines l ON l.ap_invoice_id=i.id WHERE i.company_id=$1 AND i.status='POSTED' AND l.freight_charge_id IS NOT NULL`)
					if bill == 0 {
						continue
					}
					f.clerk.tell(fmt.Sprintf("/finance/ap/invoices/%d/void", bill), url.Values{"reason": {"x"}})
					require.Equal(t, "VOID", f.text(`SELECT status FROM ap_invoices WHERE id=$1`, bill))
				}
				done[what]++
				f.agrees()
				stockNow, valueNow := number(f.balances("stock")), number(worth())
				if freight {
					require.InDelta(t, valueNow-value, stockNow-stock, 0.001, "%d: %s", i, what)
				} else {
					drift += 0.02 // an average of four decimals times at most a few hundred pieces, and the cents of the movement
				}
				require.InDelta(t, valueNow, stockNow, drift, "%d: %s", i, what)
				require.Equal(t, "0", f.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1`, f.company))
			}
		})
	}
	for _, what := range []string{"receipt", "sale", "customer returns", "goes back to the supplier", "charge", "undo", "invoice", "void"} {
		require.NotZero(t, done[what], "%s: %v", what, done)
	}
}
