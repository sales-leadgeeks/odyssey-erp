//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/integrity"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
)

// TestNothingHappensTwice walks from the purchase to the payment and from the quotation to the money, back and forth,
// and sends everything that somebody presses from two places at the same moment. Each must happen once. At the end the
// stock agrees with its movements, the ledger with the documents, and no journal is wrong.
func TestNothingHappensTwice(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		accounts := f.controlAccounts()
		company, customer, supplier := f.company("A")
		f.billsBeforeGoods(company)
		warehouse, second := f.warehouse(company, "W"), f.warehouse(company, "V")
		product := f.product(company, "Bolt")
		user, c := f.everything("clerk", company)
		today := time.Now().Format(time.DateOnly)
		latest := func(table string) int64 {
			return f.id(`SELECT COALESCE(MAX(id),0) FROM ` + table)
		}
		// press sends the form of a page to action twice at once, with what somebody fills in, and expects one more
		// row in what counts it.
		send := f.atOnce
		press := func(page, action string, fill url.Values, counted string) {
			t.Helper()
			body := c.do(http.MethodGet, page, nil, nil).Body.String()
			form, found := formTo(t, body, action)
			require.True(t, found, "%s has no form for %s:\n%s", page, action, body)
			for name, values := range fill {
				form[name] = values
			}
			count := func() int64 { return f.id(`SELECT COUNT(*) FROM ` + counted) }
			before := count()
			send("clerk", action, form)
			if after := count(); after != before+1 {
				_, said := c.tell(action, form)
				require.Equal(t, before+1, after, "%s: %s", action, messages(said))
			}
		}
		status := func(table, is string) string { return table + ` WHERE status='` + is + `'` }
		journals := `journal_entries WHERE company_id=` + fmt.Sprint(company)
		stock := func() string {
			return f.text(`SELECT COALESCE(STRING_AGG(TRIM_SCALE(b.qty)::text,' ' ORDER BY b.warehouse_id),'') FROM inventory_balances b WHERE b.product_id=$1`, product)
		}

		// Buying: a receipt, a bill, its payment in two parts, and goods that go back.
		order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,expected_warehouse_id) VALUES($1,$2,'APPROVED',$3,$4) RETURNING id`, "PO"+f.suffix, supplier, company, warehouse)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,10,100)`, order, product)
		press(fmt.Sprintf("/procurement/grns/new?po_id=%d", order), "/procurement/grns", nil, "grns")
		receipt := latest("grns")
		page := fmt.Sprintf("/procurement/grns/%d", receipt)
		press(page, page+"/post", nil, journals)
		require.Equal(t, "10", stock())
		f.atOnce("clerk", fmt.Sprintf("/finance/ap/invoices/from-grn/%d", receipt), url.Values{"due_date": {today}})
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ap_invoices WHERE company_id=$1 AND status<>'VOID'`, company), "one bill for a receipt")
		bill := latest("ap_invoices")
		page = fmt.Sprintf("/finance/ap/invoices/%d", bill)
		press(page, page+"/post", nil, journals)
		pay := fmt.Sprintf("/finance/ap/payments/new?ap_invoice_id=%d", bill)
		part := url.Values{"amount": {"300"}, "allocation_amount": {"300"}, "method": {"TRANSFER"}, "ap_invoice_id": {fmt.Sprint(bill)}}
		press(pay, "/finance/ap/payments", part, "ap_payments")
		press(pay, "/finance/ap/payments", part, "ap_payments")
		require.EqualValues(t, 600, f.id(`SELECT SUM(amount)::bigint FROM ap_payments WHERE company_id=$1`, company), "the same amount on another page is another payment")

		// Moving, counting and correcting.
		press("/inventory/transfers", "/inventory/transfers", url.Values{"product_id": {fmt.Sprint(product)}, "qty": {"4"}, "src_warehouse": {fmt.Sprint(warehouse)}, "dst_warehouse": {fmt.Sprint(second)}}, `inventory_tx WHERE tx_type='TRANSFER' AND code LIKE '%-OUT'`)
		require.Equal(t, "6 4", stock())
		correction := f.id(`INSERT INTO inventory_adjustments(number,warehouse_id,status,adjustment_at,created_by) VALUES($1,$2,'DRAFT',NOW(),$3) RETURNING id`, "ADJ"+f.suffix, second, user)
		f.exec(`INSERT INTO inventory_adjustment_lines(adjustment_id,product_id,qty,unit_cost) VALUES($1,$2,2,100)`, correction, product)
		page = fmt.Sprintf("/inventory/adjustments/%d", correction)
		press(page, page+"/post", nil, journals)
		count := f.id(`INSERT INTO inventory_stock_takes(number,warehouse_id,status,created_by) VALUES($1,$2,'DRAFT',$3) RETURNING id`, "ST"+f.suffix, second, user)
		f.exec(`INSERT INTO inventory_stock_take_lines(stock_take_id,product_id,system_qty,physical_qty) VALUES($1,$2,6,5)`, count, product)
		page = fmt.Sprintf("/inventory/stock-takes/%d", count)
		press(page, page+"/post", nil, journals)
		require.Equal(t, "6 5", stock())

		// Selling: from the quotation to the money, and goods that come back.
		quotation := f.id(`INSERT INTO quotations(doc_number,company_id,customer_id,quote_date,valid_until,status,currency,subtotal,tax_amount,total_amount,created_by) VALUES($1,$2,$3,CURRENT_DATE,CURRENT_DATE+30,'APPROVED','IDR',1000,0,1000,$4) RETURNING id`, "QT"+f.suffix, company, customer, user)
		f.exec(`INSERT INTO quotation_lines(quotation_id,product_id,quantity,uom,unit_price,line_total,line_order) VALUES($1,$2,5,'PCS',200,1000,1)`, quotation, product)
		page = fmt.Sprintf("/sales/quotations/%d", quotation)
		press(page, page+"/convert", url.Values{"fulfillment_warehouse_id": {fmt.Sprint(warehouse)}, "order_date": {today}}, "sales_orders")
		sale := latest("sales_orders")
		page = fmt.Sprintf("/sales/orders/%d", sale)
		press(page, page+"/confirm", nil, status("sales_orders", "CONFIRMED"))
		press(fmt.Sprintf("/delivery/orders/new?sales_order_id=%d", sale), "/delivery/orders", url.Values{"delivery_date": {today}}, "delivery_orders")
		delivery := latest("delivery_orders")
		page = fmt.Sprintf("/delivery/orders/%d", delivery)
		press(page, page+"/confirm", nil, status("delivery_orders", "CONFIRMED"))
		press(page, page+"/ship", nil, status("delivery_orders", "IN_TRANSIT"))
		press(page, page+"/complete", nil, status("delivery_orders", "DELIVERED"))
		require.Equal(t, "1 5", stock(), "five have left")
		f.atOnce("clerk", fmt.Sprintf("/finance/ar/invoices/from-delivery/%d", delivery), url.Values{"due_date": {today}})
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM ar_invoices WHERE company_id=$1`, company), "one invoice for a delivery")
		invoice := latest("ar_invoices")
		page = fmt.Sprintf("/finance/ar/invoices/%d", invoice)
		press(page, page+"/post", nil, journals)
		pay = "/finance/ar/payments/new"
		part = url.Values{"amount": {"300"}, "method": {"TRANSFER"}, "ar_invoice_id": {fmt.Sprint(invoice)}}
		press(pay, "/finance/ar/payments", part, "ar_payments")
		press(pay, "/finance/ar/payments", part, "ar_payments")
		line := f.id(`SELECT id FROM delivery_order_lines WHERE delivery_order_id=$1`, delivery)
		// Two drafts of a return are two returns, as long as there is something left to return.
		send = func(_, action string, form url.Values) int { code, _ := c.tell(action, form); return code }
		press(fmt.Sprintf("/delivery/orders/%d/returns/new", delivery), fmt.Sprintf("/delivery/orders/%d/returns", delivery), url.Values{"delivery_order_line_id[]": {fmt.Sprint(line)}, "quantity[]": {"1"}, "restock_warehouse_id[]": {fmt.Sprint(warehouse)}, "reason": {"broken"}}, "return_delivery_orders")
		send = f.atOnce
		back := latest("return_delivery_orders")
		page = fmt.Sprintf("/delivery/orders/returns/%d", back)
		press(page, page+"/confirm", nil, status("return_delivery_orders", "CONFIRMED"))
		require.Equal(t, "2 5", stock())
		press(page, fmt.Sprintf("/finance/ar/credit-notes/from-return/%d", back), nil, "ar_credit_notes")
		note := latest("ar_credit_notes")
		page = fmt.Sprintf("/finance/ar/credit-notes/%d", note)
		press(page, page+"/post", nil, journals)

		// And something typed that is voided again.
		press("/finance/ar/invoices/new", "/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {"VOID" + f.suffix}, "total": {"77"}, "due_date": {today}, "currency": {"IDR"}}, "ar_invoices")
		page = fmt.Sprintf("/finance/ar/invoices/%d", latest("ar_invoices"))
		press(page, page+"/post", nil, journals)
		press(page, page+"/void", url.Values{"reason": {"typed twice"}}, status("ar_invoices", "VOID"))

		differences, err := inventory.Differences(t.Context(), f.pool, company)
		require.NoError(t, err)
		require.Empty(t, differences)
		problems, err := integrity.Check(t.Context(), f.pool, company, 0)
		require.NoError(t, err)
		require.Empty(t, problems)
		require.EqualValues(t, 200, f.balance(accounts["AR"]), "1000 invoiced, 600 paid, 200 credited")
		require.EqualValues(t, -400, f.balance(accounts["AP"]), "1000 billed, 600 paid")
		require.EqualValues(t, 0, f.balance(accounts["GRIR"]), "everything that arrived is billed")
	})
}

// messages leaves the message of a page.
func messages(page string) string {
	for _, mark := range []string{"data-flash-message=", "role=\"alert\""} {
		if i := strings.Index(page, mark); i >= 0 {
			return page[i:min(len(page), i+600)]
		}
	}
	return page[:min(len(page), 300)]
}

// TestAPageIsCarriedOutOnce: somebody sends the same page again, because the answer was lost.
func TestAPageIsCarriedOutOnce(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	month := time.Now().Format("2006-01")
	f.exec(`INSERT INTO periods(code,start_date,end_date) VALUES($1,DATE_TRUNC('month',CURRENT_DATE),DATE_TRUNC('month',CURRENT_DATE)+INTERVAL '1 month - 1 day') ON CONFLICT DO NOTHING`, month)
	period := f.id(`SELECT id FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date`)
	f.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$2,code,start_date,end_date,'OPEN' FROM periods WHERE id=$1`, period, company)
	debit := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "OD"+f.suffix[8:])
	credit := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','ASSET') RETURNING id`, "OC"+f.suffix[8:])
	_, c := f.everything("clerk", company)
	open := func() url.Values {
		form, found := formTo(t, c.do(http.MethodGet, "/accounting/journals/new", nil, nil).Body.String(), "/accounting/journals")
		require.True(t, found)
		require.NotEmpty(t, form.Get("once"))
		form["period_id"], form["date"], form["memo"] = []string{fmt.Sprint(period)}, []string{time.Now().Format(time.DateOnly)}, []string{"once"}
		form["account_id"], form["debit"], form["credit"] = []string{fmt.Sprint(debit), fmt.Sprint(credit)}, []string{"5", "0"}, []string{"0", "5"}
		return form
	}
	count := func() int64 { return f.id(`SELECT COUNT(*) FROM journal_entries WHERE company_id=$1`, company) }
	form := open()
	f.atOnce("clerk", "/accounting/journals", form)
	require.EqualValues(t, 1, count())
	_, said := c.tell("/accounting/journals", form)
	require.Contains(t, said, "has been recorded already")
	c.tell("/accounting/journals", open())
	require.EqualValues(t, 2, count())
}
