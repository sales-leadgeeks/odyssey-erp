//go:build integration

package main

import (
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// advanceSuite is a company of the opening suite with accounts for advances. Carla orders, and Dono approves what is bought.
type advanceSuite struct {
	*openingSuite
	carla, dono        *sweepClient
	customer, supplier string
	today              string
}

func newAdvanceSuite(f *httpSuite) *advanceSuite {
	a := &advanceSuite{openingSuite: newOpeningSuite(f), today: shared.BusinessToday().Format(time.DateOnly)}
	for _, one := range []string{"1401,Uang muka pembelian,Asset", "2201,Uang muka pelanggan,Liability", "8200,Selisih uang muka,Revenue"} {
		a.bring(a.anna, "accounts", "1 0 0 0", "Code,Name,Type", one[:4]+a.x+one[4:])
		a.account[one[:4]] = f.text(`SELECT id::text FROM accounts WHERE company_id=$1 AND code=$2`, a.company, one[:4]+a.x)
	}
	_, a.carla = f.everything("carla", a.company)
	dono, c := f.everything("dono", a.company)
	a.dono = c
	a.does(a.carla, "/approvals/policies", url.Values{"name": {"P" + a.x}, "module": {"PO"}, "min_amount": {"0"}, "step_name": {"Pembelian"}, "approver_kind": {"user"}, "approver_role_id": {""}, "approver_user_id": {fmt.Sprint(dono)}, "required_approvals": {"1"}, "escalation_hours": {""}})
	a.customer, a.supplier = f.text(`SELECT id::text FROM customers WHERE company_id=$1 AND code=$2`, a.company, "PT"+a.x), f.text(`SELECT id::text FROM suppliers WHERE company_id=$1 AND code=$2`, a.company, "CV"+a.x)
	return a
}

// maps chooses accounts of the company for postings, as MODULE:key and the code.
func (a *advanceSuite) maps(chosen map[string]string) {
	a.t.Helper()
	form := url.Values{"own": {"1"}}
	for key, code := range chosen {
		module, posting, _ := strings.Cut(key, ":")
		form.Set("opened:"+key, a.text(`SELECT COALESCE((SELECT account_id FROM account_mappings WHERE company_id=$1 AND module=$2 AND key=$3),0)::text`, a.company, module, posting))
		if form.Set(key, a.account[code]); code == "" {
			form.Set(key, "0")
		}
	}
	a.does(a.anna, "/accounting/account-mappings?own=1", form)
}

// side is a side of the advances with what differs.
type side struct {
	name, party, order, control, advances string // the last two are codes of accounts
	sign                                  int    // of a debit on the control account
}

var bothSides = []side{{"ar", "customer_id", "sales_order_id", "1201", "2201", 1}, {"ap", "supplier_id", "purchase_order_id", "2101", "1401", -1}}

func (a *advanceSuite) who(s side) string {
	if s.name == "ar" {
		return a.customer
	}
	return a.supplier
}

// advance is a form for one.
func (a *advanceSuite) advance(s side, amount, order string, more ...string) url.Values {
	form := url.Values{s.party: {a.who(s)}, "amount": {amount}, "currency": {"IDR"}, "day": {a.today}, "method": {"TRANSFER"}, s.order: {order}}
	for i := 0; i < len(more); i += 2 {
		form.Set(more[i], more[i+1])
	}
	return form
}

// records records an advance and returns its page.
func (a *advanceSuite) records(s side, form url.Values) string {
	a.t.Helper()
	answer := a.carla.do(http.MethodPost, "/finance/"+s.name+"/advances", form, nil)
	require.Equal(a.t, http.StatusSeeOther, answer.Code, "%s", messages(answer.Body.String()))
	return answer.Header().Get("Location")
}

func (a *advanceSuite) refuses(c *sweepClient, path string, form url.Values, why string) {
	a.t.Helper()
	answer := c.do(http.MethodPost, path, form, nil)
	require.Equal(a.t, http.StatusBadRequest, answer.Code, "%s: %s", path, messages(answer.Body.String()))
	said := alertOf(answer.Body.String())
	require.Contains(a.t, said, why)
}

// alertOf is what a page says is wrong.
func alertOf(page string) string {
	_, said, _ := strings.Cut(page, `role="alert">`)
	said, _, _ = strings.Cut(said, "</div>")
	return html.UnescapeString(said)
}

// ordered makes an order for ten pieces at 100,000 that takes advances, and returns its id and number.
func (a *advanceSuite) ordered(s side) (id, number string) {
	a.t.Helper()
	if s.name == "ar" {
		a.does(a.carla, "/sales/orders", url.Values{"lines": {"1"}, "customer_id": {a.customer}, "currency": {"IDR"}, "order_date": {a.today}, "product": {"BAUT" + a.x}, "fulfillment_warehouse_id": {a.warehouse}, "quantity": {"10"}, "unit_price": {"100000"}, "discount_percent": {""}, "tax_percent": {"0"}, "line_note": {""}, "line_description": {""}, "price_reason": {"suite"}})
		id = a.text(`SELECT MAX(id)::text FROM sales_orders WHERE company_id=$1`, a.company)
		_, page := a.dono.tell("/sales/orders/"+id+"/confirm", nil)
		require.Equal(a.t, "CONFIRMED", a.text(`SELECT status::text FROM sales_orders WHERE id=$1::bigint`, id), messages(page))
		return id, a.text(`SELECT doc_number FROM sales_orders WHERE id=$1::bigint`, id)
	}
	a.does(a.carla, "/procurement/pos", url.Values{"supplier_id": {a.supplier}, "expected_warehouse_id": {a.warehouse}, "currency": {"IDR"}, "product": {"BAUT" + a.x}, "qty": {"10"}, "price": {"100000"}})
	id = a.text(`SELECT MAX(id)::text FROM pos WHERE company_id=$1`, a.company)
	a.read(a.carla)
	_, page := a.carla.tell("/procurement/pos/"+id+"/submit", nil)
	require.Equal(a.t, "APPROVAL", a.text(`SELECT status FROM pos WHERE id=$1::bigint`, id), messages(page))
	_, page = a.dono.tell("/procurement/pos/"+id+"/approve", nil)
	require.Equal(a.t, "APPROVED", a.text(`SELECT status FROM pos WHERE id=$1::bigint`, id), messages(page))
	return id, a.text(`SELECT number FROM pos WHERE id=$1::bigint`, id)
}

// bills makes a draft of an invoice, for an order if its number is given, and returns its page.
func (a *advanceSuite) bills(s side, total, order string) string {
	a.t.Helper()
	if s.name == "ar" {
		a.does(a.carla, "/finance/ar/invoices", url.Values{"customer_id": {a.customer}, "order": {order}, "number": {a.text(`SELECT 'F-'||COUNT(*)||$2 FROM ar_invoices WHERE company_id=$1`, a.company, a.x)}, "subtotal": {total}, "total": {total}, "due_date": {a.today}, "currency": {"IDR"}})
		return "/finance/ar/invoices/" + a.text(`SELECT MAX(id)::text FROM ar_invoices WHERE company_id=$1`, a.company)
	}
	// An invoice of a supplier for an order is for all of it, so one of another amount has its header changed before it is posted.
	id := a.id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,total,status,due_at,po_id) VALUES('BILL-'||nextval('ap_invoices_id_seq')||$1,$2::bigint,$3,'IDR',$4::numeric,$4::numeric,'DRAFT',NOW(),(SELECT id FROM pos WHERE company_id=$3 AND number=$5)) RETURNING id`, a.x, a.supplier, a.company, total, order)
	a.exec(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) SELECT id,'MATCHED',total,'POST' FROM ap_invoices WHERE id=$1`, id)
	return fmt.Sprintf("/finance/ap/invoices/%d", id)
}

// posted is bills, and posts it.
func (a *advanceSuite) billed(s side, total, order string) string {
	a.t.Helper()
	at := a.bills(s, total, order)
	a.carla.do(http.MethodPost, at+"/post", nil, nil)
	require.Equal(a.t, "POSTED", a.status(at))
	return at
}

func (a *advanceSuite) status(invoice string) string {
	parts := strings.Split(invoice, "/") // finance, side, invoices, id
	return a.text(`SELECT status::text FROM `+parts[2]+`_invoices WHERE id=$1::bigint`, parts[4])
}

func idOf(path string) string { return path[strings.LastIndex(path, "/")+1:] }

func (a *advanceSuite) on(code string) string {
	return a.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND e.status='POSTED' AND l.account_id=$2::bigint`, a.company, a.account[code])
}

// agrees compares both control accounts with the ageing, and both accounts of advances with what is unused, today. It returns
// what is open and what is unused of a side.
func (a *advanceSuite) agrees(of side) string {
	a.t.Helper()
	said := ""
	for _, s := range bothSides {
		read := aging.Receivables
		if s.name == "ap" {
			read = aging.Payables
		}
		open, err := read(a.t.Context(), a.pool, a.company, nil, shared.BusinessToday())
		require.NoError(a.t, err)
		var control, advances float64
		_, err = fmt.Sscan(a.on(s.control)+" "+a.on(s.advances), &control, &advances)
		require.NoError(a.t, err)
		require.InDelta(a.t, float64(s.sign)*control, open.Total(), 0.004, "%s: the control account and the ageing", s.name)
		require.InDelta(a.t, -float64(s.sign)*advances, open.Advances, 0.004, "%s: the account of advances and the advances", s.name)
		require.InDelta(a.t, 0, open.Unused, 0.004)
		if s.name == of.name {
			said = fmt.Sprintf("%.0f open, %.0f in advance", open.Total(), open.Advances)
		}
	}
	return said
}

func (a *advanceSuite) free(page string) string {
	parts := strings.Split(page, "/")
	return a.text(`SELECT COALESCE((SELECT TRIM_SCALE(open)::text FROM payment_credits WHERE side=$1 AND id=$2::bigint),'-')`, parts[2], parts[4])
}

// TestAdvancesOfBothSides follows an advance for an order: invoices of two orders use it, a use is taken back, a note and a
// refund move it, and the payment is reversed. After every step the ledger has what the ageing and the list of advances say.
func TestAdvancesOfBothSides(t *testing.T) {
	a := newAdvanceSuite(newHTTPSuite(t))
	for _, s := range bothSides {
		t.Run(s.name, func(t *testing.T) {
			list := "/finance/" + s.name + "/advances"
			second, secondNumber := a.ordered(s) // is there before the first, so that money for nobody's order goes to it
			first, firstNumber := a.ordered(s)

			// Without an account of their own there are none. The one that the company has chosen is switched off.
			module := strings.ToUpper(s.name)
			a.maps(map[string]string{module + ":" + s.name + ".advance": s.advances})
			a.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1::bigint`, a.account[s.advances])
			require.Contains(t, a.page(a.carla, list, http.StatusOK), "There is no account for advances yet")
			a.refuses(a.carla, list, a.advance(s, "600000", first), "First choose the account for advances")
			a.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1::bigint`, a.account[s.advances])
			// The page offers no account of invoices, as it has another type; a mapping from elsewhere can have one.
			a.exec(`UPDATE account_mappings SET account_id=$3::bigint WHERE company_id=$1 AND key=$2`, a.company, s.name+".advance", a.account[s.control])
			a.refuses(a.carla, list, a.advance(s, "600000", first), "is that of receivables or payables")
			a.maps(map[string]string{module + ":" + s.name + ".advance": s.advances})
			a.read(a.anna)

			a.refuses(a.carla, list, a.advance(s, "1000001", first), "More than what is left of the order")
			a.refuses(a.carla, list, a.advance(s, "10", first, "currency", "USD"), "")
			a.refuses(a.carla, list, a.advance(s, "0", first), "above zero")
			a.refuses(a.carla, list, a.advance(s, "9999999999999", ""), "The amount is too large")
			a.refuses(a.carla, list, a.advance(s, "10", first, "day", "2999-01-01"), "cannot be after today")
			a.refuses(a.carla, list, a.advance(s, "10", first, "day", "2020-01-01"), "")
			require.Equal(t, "0 open, 0 in advance", a.agrees(s))
			require.Contains(t, a.page(a.carla, "/finance/"+s.name+"/advances/new", http.StatusOK), firstNumber)

			advance := a.records(s, a.advance(s, "600000", first, "note", "termin 1"))
			require.Equal(t, "0 open, 600000 in advance", a.agrees(s))
			a.refuses(a.carla, list, a.advance(s, "400001", first), "More than what is left of the order")
			page := a.page(a.carla, advance, http.StatusOK)
			require.Contains(t, page, firstNumber)
			require.Contains(t, a.page(a.carla, list, http.StatusOK), advance)
			order := map[string]string{"ar": "/sales/orders/", "ap": "/procurement/pos/"}[s.name]
			require.Contains(t, a.page(a.carla, order+first, http.StatusOK), advance)
			require.NotContains(t, a.page(a.carla, order+second, http.StatusOK), advance)
			require.NotContains(t, a.page(a.carla, "/finance/"+s.name+"/credits", http.StatusOK), "/"+idOf(advance)+`"`, "it is not among unused money")
			require.Equal(t, http.StatusNotFound, a.carla.do(http.MethodGet, "/finance/"+s.name+"/credits/"+idOf(advance), nil, nil).Code)

			// The forecast takes it off its order, also if the other one comes first.
			flows := func() string {
				books, err := forecasting.NewBooks(a.pool).Read(t.Context(), a.company, 0, shared.BusinessToday(), shared.BusinessToday().AddDate(0, 2, 0))
				require.NoError(t, err)
				var said []string
				for _, flow := range books.Flows {
					if strings.Contains(flow.Label, firstNumber) || strings.Contains(flow.Label, secondNumber) {
						said = append(said, fmt.Sprint(strings.Fields(flow.Label)[0], " ", strings.Trim(fmt.Sprint(flow.Amount), "{-}")))
					}
				}
				return strings.Join(said, ", ")
			}
			require.Contains(t, flows(), firstNumber+" 400000.00", "what is left of the order that it is for")
			require.Contains(t, flows(), secondNumber+" 1000000.00", "the other one as before")

			// An invoice in draft names it and uses nothing.
			invoice := a.bills(s, "500000", firstNumber)
			page = a.page(a.carla, invoice, http.StatusOK)
			require.Contains(t, page, "Use when posted")
			require.NotContains(t, page, advance+"?invoice_id=")
			use := func(invoice, amount, note string) url.Values {
				return url.Values{"invoice_id": {idOf(invoice)}, "amount": {amount}, "note": {note}}
			}
			a.refuses(a.carla, advance+"/settle", use(invoice, "1", ""), "open invoice of the same party")
			a.carla.do(http.MethodPost, invoice+"/post", nil, nil)
			require.Contains(t, a.page(a.carla, invoice, http.StatusOK), advance+"?invoice_id="+idOf(invoice))
			a.refuses(a.carla, advance+"/settle", use(invoice, "500000.01", ""), "More than is left")
			a.does(a.carla, advance+"/settle", use(invoice, "500000", ""))
			require.Equal(t, "PAID", a.status(invoice))
			require.Equal(t, "0 open, 100000 in advance", a.agrees(s))

			// What is left can go to another order, if somebody says why.
			other := a.billed(s, "250000", secondNumber)
			a.refuses(a.carla, advance+"/settle", use(other, "100000", " "), "This advance is for another order")
			a.does(a.carla, advance+"/settle", use(other, "100000", "agreed by mail"))
			require.Equal(t, "150000 open, 0 in advance", a.agrees(s))
			require.Equal(t, "agreed by mail "+firstNumber, a.text(`SELECT (meta->>'note')||' '||(meta->>'order') FROM audit_logs WHERE entity=$1 AND action='settle' AND entity_id=$2 AND meta->>'note' IS NOT NULL`, s.name+"_payment", idOf(advance)))
			require.Contains(t, a.page(a.carla, list, http.StatusOK), "Used up")

			// An invoice that used it stands until the use is taken back.
			a.carla.do(http.MethodPost, other+"/void", url.Values{"reason": {"x"}}, nil)
			require.Equal(t, "POSTED", a.status(other))
			release := advance + "/invoices/" + idOf(other) + "/release"
			a.refuses(a.carla, release, nil, "Give a reason")
			a.does(a.carla, release, url.Values{"note": {"wrong order"}})
			a.refuses(a.carla, release, url.Values{"note": {"twice"}}, "is not used for that invoice")
			require.Equal(t, "250000 open, 100000 in advance", a.agrees(s))
			a.carla.do(http.MethodPost, other+"/void", url.Values{"reason": {"x"}}, nil)
			require.Equal(t, "VOID", a.status(other))
			require.Equal(t, "0 open, 100000 in advance", a.agrees(s))
			a.does(a.carla, advance+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"again"}})
			require.Equal(t, "POSTED 500000 open, 600000 in advance", a.status(invoice)+" "+a.agrees(s))
			a.does(a.carla, advance+"/settle", use(invoice, "500000", ""))

			// Paid back, and that was a mistake.
			back := func(amount string) url.Values {
				return url.Values{"amount": {amount}, "day": {a.today}, "note": {"asked"}}
			}
			a.refuses(a.carla, advance+"/refund", back("100000.01"), "More than is left")
			a.does(a.carla, advance+"/refund", back("60000"))
			require.Equal(t, "0 open, 40000 in advance", a.agrees(s))
			refund := a.text(`SELECT id::text FROM `+s.name+`_payments WHERE refunds_id=$1::bigint`, idOf(advance))
			_, said := a.carla.tell("/finance/"+s.name+"/payment-reversals/"+idOf(advance), url.Values{"day": {a.today}, "reason": {"bounced"}})
			require.Contains(t, said, "take that back first")
			a.does(a.carla, advance+"/refunds/"+refund+"/reverse", url.Values{"note": {"typo"}})
			require.Equal(t, "0 open, 100000 in advance", a.agrees(s))

			// Lists of payments lead to it, and the reports have it on the day.
			require.Contains(t, a.page(a.carla, "/finance/"+s.name+"/payments", http.StatusOK), advance)
			dataset := map[string]string{"ar": "customer-advances", "ap": "supplier-advances"}[s.name]
			read, err := reporting.NewReader(a.pool).Read(t.Context(), a.company, openingRights, reporting.Definition{Dataset: dataset, Columns: []string{"document", "order", "open_base"}, Alone: true, Period: reporting.Period{Word: reporting.Dates, From: a.today, Until: a.today}})
			require.NoError(t, err)
			require.Equal(t, 1, read.Read)
			require.Contains(t, fmt.Sprint(read), firstNumber)

			// The payment did not happen: the invoice is open again, and nothing is in advance.
			a.does(a.carla, "/finance/"+s.name+"/payment-reversals/"+idOf(advance), url.Values{"day": {a.today}, "reason": {"bounced"}})
			require.Equal(t, "POSTED 500000 open, 0 in advance", a.status(invoice)+" "+a.agrees(s))
			require.Equal(t, "0", a.on(s.advances))
			require.Equal(t, http.StatusNotFound, a.carla.do(http.MethodGet, advance, nil, nil).Code)
			require.NotContains(t, a.page(a.carla, invoice, http.StatusOK), "advances-title")

			// It keeps its account when another is chosen.
			spare := "1301"
			if s.name == "ar" {
				a.bring(a.anna, "accounts", "1 0 0 0", "Code,Name,Type", "2202"+a.x+",Uang muka lain,Liability")
				a.account["2202"], spare = a.text(`SELECT id::text FROM accounts WHERE company_id=$1 AND code=$2`, a.company, "2202"+a.x), "2202"
			}
			kept := a.records(s, a.advance(s, "70000", ""))
			a.maps(map[string]string{module + ":" + s.name + ".advance": spare})
			a.read(a.anna)
			a.does(a.carla, kept+"/settle", use(invoice, "70000", ""))
			require.Equal(t, "0 430000", a.on(s.advances)+" "+strings.TrimPrefix(a.on(s.control), "-"))
			a.maps(map[string]string{module + ":" + s.name + ".advance": s.advances})
			a.read(a.anna)
			a.agrees(s)
		})
	}
	require.Contains(t, a.page(a.carla, "/finance/ar/customer-statement?customer="+a.customer, http.StatusOK), "Uang muka / Advance")
}

// TestAdvancesLowerWhatACustomerOwes: the statement and the credit limit have what is not used of an advance, and no more.
func TestAdvancesLowerWhatACustomerOwes(t *testing.T) {
	a := newAdvanceSuite(newHTTPSuite(t))
	ar := bothSides[0]
	a.maps(map[string]string{"AR:ar.advance": "2201"})
	a.exec(`UPDATE customers SET credit_limit=1500000 WHERE id=$1::bigint`, a.customer)
	statement := func() string {
		return a.page(a.carla, "/finance/ar/customer-statement?customer="+a.customer, http.StatusOK)
	}
	invoice := a.billed(ar, "900000", "")
	require.NotContains(t, statement(), "Of which advances")
	advance := a.records(ar, a.advance(ar, "400000", ""))
	require.Contains(t, statement(), "Of which advances not used yet")
	require.Contains(t, statement(), "500.000")

	// 900,000 is owed less 400,000: an order for a million fits exactly, whether the advance is used or not.

	require.True(t, a.fits())
	a.does(a.carla, advance+"/settle", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"400000"}})
	require.True(t, a.fits())
	require.NotContains(t, statement(), "Of which advances")
	a.does(a.carla, advance+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}})
	a.does(a.carla, advance+"/refund", url.Values{"amount": {"1"}, "day": {a.today}, "note": {"x"}})
	require.False(t, a.fits(), "one rupiah was paid back")
}

// fits says whether the customer gets an order for a million within the credit limit. It is cancelled again.
func (a *advanceSuite) fits() bool {
	a.does(a.carla, "/sales/orders", url.Values{"lines": {"1"}, "customer_id": {a.customer}, "currency": {"IDR"}, "order_date": {a.today}, "product": {"BAUT" + a.x}, "fulfillment_warehouse_id": {a.warehouse}, "quantity": {"10"}, "unit_price": {"100000"}, "discount_percent": {""}, "tax_percent": {"0"}, "line_note": {""}, "line_description": {""}, "price_reason": {"suite"}})
	id := a.text(`SELECT MAX(id)::text FROM sales_orders WHERE company_id=$1`, a.company)
	a.dono.tell("/sales/orders/"+id+"/confirm", nil)
	confirmed := a.text(`SELECT status::text FROM sales_orders WHERE id=$1::bigint`, id) == "CONFIRMED"
	a.dono.tell("/sales/orders/"+id+"/cancel", url.Values{"reason": {"x"}})
	return confirmed
}

// TestAdvancesInTheFinanceRelease: v0.11-finance has the pages as well, from the settings to a use.
func TestAdvancesInTheFinanceRelease(t *testing.T) {
	for _, side := range []string{"ar", "ap"} {
		t.Run(side, func(t *testing.T) {
			m := &moneyAround{withheld: newWithheldFor(t, "v0.11-finance"), side: side, currency: "IDR"}
			m.customer = m.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES('FM-'||$1,'Pelanggan FM',$2,$3) RETURNING id`, m.suffix, m.company, m.user)
			m.advances()
			require.Equal(t, http.StatusOK, m.clerk.do(http.MethodGet, "/accounting/advances", nil, nil).Code)
			require.Equal(t, http.StatusOK, m.clerk.do(http.MethodGet, "/finance/"+side+"/advances/new", nil, nil).Code)
			payment := m.advance("100000")
			require.Equal(t, http.StatusOK, m.clerk.do(http.MethodGet, "/finance/"+side+"/advances", nil, nil).Code)
			require.Equal(t, http.StatusOK, m.clerk.do(http.MethodGet, m.where(payment), nil, nil).Code)
			invoice := m.post("80000", 0)
			require.True(t, m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {"80000"}}))
			require.Equal(t, "20000.00", m.open(payment))
			m.exact("used")
		})
	}
}

// TestAdvancesFromAStatement: a row of the bank that waits becomes an advance and is matched with it in one go.
func TestAdvancesFromAStatement(t *testing.T) {
	a := newAdvanceSuite(newHTTPSuite(t))
	a.maps(map[string]string{"AR:ar.advance": "2201", "AP:ap.advance": "1401"})
	service := banking.NewService(a.pool, slog.New(slog.DiscardHandler), nil, nil)
	bank, err := service.Account(t.Context(), a.company, a.id(`SELECT id FROM bank_accounts WHERE company_id=$1 AND currency='IDR'`, a.company))
	require.NoError(t, err)
	entries, err := banking.ParseStatement("suite.csv", []byte("Date,Description,Amount\n"+a.today+",SETORAN PELANGGAN,750000\n"+a.today+",TRANSFER PEMASOK,-320000\n"), "IDR")
	require.NoError(t, err)
	_, err = service.ImportStatement(t.Context(), bank, entries, "suite.csv", "")
	require.NoError(t, err)
	row := func(text string) string {
		return a.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND description LIKE $2 AND import_run_id IS NOT NULL`, bank.ID, "%"+text+"%")
	}
	in, out := row("SETORAN"), row("TRANSFER")
	page := a.page(a.carla, fmt.Sprintf("/finance/banking/accounts/%d", bank.ID), http.StatusOK)
	require.Contains(t, page, "/finance/ar/advances/new?row="+in)
	require.Contains(t, page, "/finance/ap/advances/new?row="+out)
	require.NotContains(t, a.page(a.anna, fmt.Sprintf("/finance/banking/accounts/%d", bank.ID), http.StatusOK), "/finance/ap/advances/new", "Anna may not pay in advance")

	a.refuses(a.carla, "/finance/ar/advances", url.Values{"customer_id": {a.customer}, "row": {out}}, "Money that came in is an advance of a customer")
	a.refuses(a.carla, "/finance/ap/advances", url.Values{"supplier_id": {a.supplier}, "row": {in}}, "Money that came in is an advance of a customer")
	for i, s := range bothSides {
		mine := []string{in, out}[i]
		list := "/finance/" + s.name + "/advances"
		require.Contains(t, a.page(a.carla, list+"/new?row="+mine, http.StatusOK), map[string]string{"ar": "SETORAN", "ap": "TRANSFER"}[s.name])
		a.refuses(a.carla, list, url.Values{s.party: {""}, "row": {mine}}, "who is active")
		advance := a.records(s, url.Values{s.party: {a.who(s)}, "row": {mine}, "amount": {"1"}, "day": {"2020-01-01"}})
		require.Equal(t, map[string]string{"ar": "750000", "ap": "320000"}[s.name], a.free(advance), "the row says how much")
		require.Equal(t, "MATCHED RECONCILED", a.text(`SELECT t.status||' '||r.status FROM bank_transactions t JOIN bank_transactions r ON r.id=t.same_as WHERE t.id=$1::uuid`, mine))
		a.refuses(a.carla, list, url.Values{s.party: {a.who(s)}, "row": {mine}}, "not waiting to be booked")
		a.agrees(s)
	}
	require.Equal(t, "430000", a.on("1102"), "what the bank has")

	// Taking the match back leaves the advance.
	a.does(a.carla, "/finance/banking/transactions/"+in+"/unreconcile", nil)
	require.Equal(t, "PENDING", a.text(`SELECT status FROM bank_transactions WHERE id=$1::uuid`, in))
	require.Contains(t, a.page(a.carla, "/finance/ar/advances/new?row="+in, http.StatusOK), "is recorded on this account already")
	require.Equal(t, "0 open, 750000 in advance", a.agrees(bothSides[0]))
}

// TestAdvancesInAnotherCurrency: an advance keeps its rate unless the company has chosen otherwise, and what an invoice at
// another rate makes of it goes where the company wants.
func TestAdvancesInAnotherCurrency(t *testing.T) {
	a := newAdvanceSuite(newHTTPSuite(t))
	a.maps(map[string]string{"AR:ar.advance": "2201", "AP:ap.advance": "1401"})
	a.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD','2025-07-10',16500,'MANUAL',NOW()),('IDR','USD','2025-07-31',16400,'MANUAL',NOW()) ON CONFLICT DO NOTHING`)
	t.Cleanup(func() { a.exec(`DELETE FROM fx_daily_rates WHERE rate_date IN ('2025-07-10','2025-07-31')`) })
	for _, s := range bothSides {
		a.records(s, a.advance(s, "100", "", "currency", "USD", "day", "2025-07-10"))
	}
	until := func(day string) string { return a.books(day) }
	require.Equal(t, "1401 1650000, 2201 -1650000", until("2025-07-31"))

	july := a.text(`SELECT ledger_period_of($1,'2025-07-31')::text`, a.company)
	months := "/accounting/revaluations"
	_, said := a.anna.tell(months, url.Values{"period_id": {july}})
	require.Contains(t, said, "Nothing was open in a foreign currency")
	settings := "/accounting/advances"
	require.Contains(t, a.page(a.anna, settings, http.StatusOK), "accountant")
	require.Equal(t, http.StatusForbidden, a.budiMayNot(settings))
	a.does(a.anna, settings, url.Values{"revalued": {"yes"}})
	a.does(a.anna, months, url.Values{"period_id": {july}})
	t.Cleanup(func() { // a suite that steps back over the migrations of revaluations uses this database, too
		a.exec(`DELETE FROM fx_revaluation_lines WHERE kind IN ('AR_ADVANCE','AP_ADVANCE') AND run_id IN (SELECT id FROM fx_revaluation_runs WHERE company_id=$1)`, a.company)
	})
	require.Equal(t, "1401 1640000, 2201 -1640000", until("2025-07-31"), "ten thousand lost with one, and won with the other")
	require.Equal(t, "1401 1650000, 2201 -1650000", until("2025-08-01"), "taken back")
	run := months + "/" + a.text(`SELECT MAX(id)::text FROM fx_revaluation_runs WHERE company_id=$1`, a.company)
	a.read(a.anna)
	require.NotContains(t, a.page(a.anna, run, http.StatusOK), "has changed since")
	a.does(a.anna, settings, url.Values{"revalued": {"no"}})
	a.read(a.anna)
	page := a.page(a.anna, run, http.StatusOK)
	require.Contains(t, page, "Advance of a customer")
	require.Equal(t, "true", a.text(`SELECT advances::text FROM fx_revaluation_runs WHERE company_id=$1`, a.company))

	// The rest needs rates of today.
	for _, s := range bothSides {
		t.Run(s.name, func(t *testing.T) {
			m := newMoneyAround(t, s.name, "USD")
			m.advances()
			// An account for the difference that is switched off is none.
			own := m.id(`INSERT INTO accounts(code,name,type,company_id,is_active) VALUES($1,'Difference','REVENUE',$2,FALSE) RETURNING id`, "D"+s.name+m.suffix[8:], m.company)
			m.exec(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES($1,$2,$3,$4)`, strings.ToUpper(s.name), s.name+".advance.difference", own, m.company)
			sign := map[string]int64{"ar": 1, "ap": -1}[s.name]
			books := func() string {
				return fmt.Sprint(sign*m.balance(m.ledger[strings.ToUpper(s.name)]), " ", sign*m.balance(m.advanced), " ", sign*m.balance(own), " ", sign*m.id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l WHERE l.account_id IN (SELECT account_id FROM account_mappings WHERE module='FX') AND l.dim_company_id=$1`, m.company))
			}
			m.rated(10000)
			payment := m.advance("100")
			require.NotZero(t, payment)
			require.Equal(t, "0 -1000000 0 0", books())
			m.rated(12000)
			first := m.post("60", 0)
			require.True(t, m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(first)}, "amount": {"60"}}))
			require.Equal(t, "0 -400000 0 120000", books(), "the invoice at 12,000 was paid with money at 10,000")
			require.True(t, m.does(fmt.Sprintf("%s/invoices/%d/release", m.where(payment), first), url.Values{"note": {"x"}}))
			require.Equal(t, "720000 -1000000 0 0", books())
			m.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1`, own)
			require.True(t, m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(first)}, "amount": {"60"}}))
			require.Equal(t, "0 -400000 120000 0", books(), "where the company wants it")
			require.True(t, m.does(m.where(payment)+"/refund", url.Values{"amount": {"40"}, "day": {time.Now().Format(time.DateOnly)}, "note": {"x"}}))
			require.Equal(t, "0 0 120000 80000", books(), "money that is paid back is worth what it is today")
		})
	}
}

// budiMayNot tries to change something with a client who may only read.
func (a *advanceSuite) budiMayNot(path string) int {
	a.user("reader", a.company, "finance.gl.view")
	reader := a.signIn("reader")
	require.Equal(a.t, http.StatusOK, reader.do(http.MethodGet, path, nil, nil).Code)
	return reader.do(http.MethodPost, path, url.Values{"revalued": {"yes"}}, nil).Code
}

// TestTaxIsWithheldWhenAnAdvanceIsUsed: with two percent on services, as with a payment, and it goes back when the use does.
func TestTaxIsWithheldWhenAnAdvanceIsUsed(t *testing.T) {
	m := newMoneyAround(t, "ap", "IDR")
	m.advances()
	payment := m.advance("2000000")
	first := m.post("1000000", m.kind)
	page := m.clerk.do(http.MethodGet, m.where(payment), nil, nil).Body.String()
	require.Contains(t, page, "980.000", "what is left after tax")
	require.Contains(t, page, "when the advance was paid is not handled")
	use := func(invoice int64, amount string) bool {
		m.t.Helper()
		ok := m.does(m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {amount}})
		m.exact("used " + amount)
		return ok
	}
	withheld := func() string {
		return m.text(`SELECT COALESCE(STRING_AGG(l.source_type||' '||ROUND(l.tax_amount*l.sign)||' of '||ROUND(l.taxable_base*l.sign),', ' ORDER BY l.id),'nothing') FROM tax_ledger_entries l WHERE l.company_id=$1`, m.company)
	}
	require.False(t, use(first, "990000"), "it contains tax")
	require.True(t, use(first, "490000"))
	require.Equal(t, "POSTED 500000.00 10000.00", m.state(first))
	require.Equal(t, "AP_PAYMENT_WITHHOLDING 10000 of 500000", withheld())
	require.True(t, use(first, "490000"), "the rest, with the same advance")
	require.Equal(t, "PAID 1000000.00 20000.00", m.state(first))
	require.Equal(t, "AP_PAYMENT_WITHHOLDING 10000 of 500000, AP_WITHHOLDING_AGAIN 10000 of 500000", withheld())
	require.Equal(t, "1020000", m.text(`SELECT TRIM_SCALE(open)::text FROM payment_credits WHERE side='ap' AND id=$1`, payment))

	// The worker looks for tax that nobody has recorded, and finds none of an advance: it was withheld when that was used,
	// and the month in which the money went may be locked by then.
	m.exec(`UPDATE ap_payments SET paid_at=CURRENT_DATE-400 WHERE id=$1`, payment)
	require.NoError(t, tax.NewService(tax.NewRepository(m.pool), nil).RecordAPPayment(t.Context(), m.company, payment, m.user))
	m.exec(`UPDATE ap_payments SET paid_at=CURRENT_DATE WHERE id=$1`, payment)
	require.Equal(t, 2, strings.Count(withheld(), " of "))

	require.True(t, m.does(fmt.Sprintf("%s/invoices/%d/release", m.where(payment), first), url.Values{"note": {"x"}}))
	m.exact("taken back")
	require.Equal(t, "POSTED 0.00 0.00", m.state(first))
	require.Contains(t, withheld(), "AP_WITHHOLDING_BACK -20000 of -1000000")
	require.True(t, use(first, "980000"))
	require.Equal(t, "PAID 1000000.00 20000.00", m.state(first))

	// A locked month of tax refuses it, and the reversal of the advance gives all of the tax back.
	period := m.id(`SELECT DISTINCT tax_period_id FROM tax_ledger_entries WHERE company_id=$1`, m.company)
	second := m.post("100000", m.kind)
	m.exec(`UPDATE tax_periods SET status='LOCKED',locked_at=NOW() WHERE id=$1`, period)
	require.False(t, use(second, "98000"))
	m.exec(`UPDATE tax_periods SET status='OPEN',locked_at=NULL WHERE id=$1`, period)
	require.True(t, m.does(fmt.Sprintf("/finance/ap/payment-reversals/%d", payment), url.Values{"day": {time.Now().Format(time.DateOnly)}, "reason": {"x"}}))
	m.exact("reversed")
	require.Equal(t, "POSTED 0", m.text(`SELECT i.status||' '||(SELECT SUM(l.tax_amount*l.sign)::int FROM tax_ledger_entries l WHERE l.company_id=$2) FROM ap_invoices i WHERE i.id=$1`, first, m.company))
	require.Equal(t, "0 0", fmt.Sprint(m.balance(m.advanced), " ", m.balance(m.tax)))
}

// TestTwoUseTheSameAdvance: one of them is told that less is left, on both sides, and an order takes no more than it is for.
func TestTwoUseTheSameAdvance(t *testing.T) {
	for _, name := range []string{"ar", "ap"} {
		t.Run(name, func(t *testing.T) {
			m := newMoneyAround(t, name, "IDR")
			m.advances()
			payment := m.advance("100000")
			first, second := m.post("80000", 0), m.post("80000", 0)
			release := m.hold(`SELECT 1 FROM `+name+`_payments WHERE id=$1 FOR UPDATE`, payment)
			clients := []*sweepClient{m.clerk, m.signIn("clerk")}
			codes := make(chan int, 2)
			for i, invoice := range []int64{first, second} {
				go func() {
					codes <- clients[i].do(http.MethodPost, m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(invoice)}, "amount": {"80000"}}, nil).Code
				}()
			}
			m.waitForLocks(2)
			release()
			require.ElementsMatch(t, []int{http.StatusSeeOther, http.StatusBadRequest}, []int{<-codes, <-codes})
			m.exact("one of two")
			require.Equal(t, "20000.00", m.open(payment))

			// Used while somebody pays it back.
			release = m.hold(`SELECT 1 FROM `+name+`_payments WHERE id=$1 FOR UPDATE`, payment)
			left := m.id(`SELECT id FROM `+name+`_invoices WHERE id=ANY($1) AND status='POSTED'`, []int64{first, second})
			go func() {
				codes <- clients[0].do(http.MethodPost, m.where(payment)+"/settle", url.Values{"invoice_id": {fmt.Sprint(left)}, "amount": {"15000"}}, nil).Code
			}()
			go func() {
				codes <- clients[1].do(http.MethodPost, m.where(payment)+"/refund", url.Values{"amount": {"15000"}, "day": {time.Now().Format(time.DateOnly)}, "note": {"x"}}, nil).Code
			}()
			m.waitForLocks(2)
			release()
			require.ElementsMatch(t, []int{http.StatusSeeOther, http.StatusBadRequest}, []int{<-codes, <-codes})
			m.exact("used or paid back")
			require.Equal(t, "5000.00", m.open(payment))
		})
	}
	t.Run("an order", func(t *testing.T) {
		a := newAdvanceSuite(newHTTPSuite(t))
		a.maps(map[string]string{"AR:ar.advance": "2201", "AP:ap.advance": "1401"})
		for _, s := range bothSides {
			order, _ := a.ordered(s)
			require.Equal(t, 1, a.atOnce("carla", "/finance/"+s.name+"/advances", a.advance(s, "600000", order)))
			a.agrees(s)
			// The same page sent twice records it once.
			form := a.advance(s, "1000", "", "once", "suite-"+s.name+a.suffix)
			require.Equal(t, 1, a.atOnce("carla", "/finance/"+s.name+"/advances", form))
			a.agrees(s)
		}
	})
}

// TestAdvancesOfOthersAreNotFound: records of another company, rights, closed months and the first release.
func TestAdvancesOfOthersAreNotFound(t *testing.T) {
	a := newAdvanceSuite(newHTTPSuite(t))
	a.maps(map[string]string{"AR:ar.advance": "2201", "AP:ap.advance": "1401"})
	other, theirCustomer, theirSupplier := a.httpSuite.company("Z")
	_, foreign := a.everything("foreign", other)
	a.user("clerk", a.company, "finance.ar.view", "finance.ap.view", "finance.ap.payment")
	clerk := a.signIn("clerk")
	for _, s := range bothSides {
		order, number := a.ordered(s)
		advance, invoice := a.records(s, a.advance(s, "1000", order)), a.billed(s, "1000", number)
		list := "/finance/" + s.name + "/advances"
		require.Equal(t, http.StatusNotFound, foreign.do(http.MethodGet, advance, nil, nil).Code)
		require.NotContains(t, foreign.do(http.MethodGet, list, nil, nil).Body.String(), advance)
		for path, form := range map[string]url.Values{"/settle": {"invoice_id": {idOf(invoice)}, "amount": {"1"}}, "/refund": {"amount": {"1"}, "day": {a.today}, "note": {"x"}}, "/invoices/" + idOf(invoice) + "/release": {"note": {"x"}}} {
			require.Equal(t, http.StatusNotFound, foreign.do(http.MethodPost, advance+path, form, nil).Code, path)
		}
		theirs := map[string]int64{"ar": theirCustomer, "ap": theirSupplier}[s.name]
		require.Equal(t, http.StatusBadRequest, a.carla.do(http.MethodPost, list, a.advance(s, "1", "", s.party, fmt.Sprint(theirs)), nil).Code)
		require.Equal(t, http.StatusBadRequest, foreign.do(http.MethodPost, list, url.Values{s.party: {fmt.Sprint(theirs)}, "amount": {"1"}, s.order: {order}}, nil).Code)

		// Seeing, using and recording are rights of their own.
		require.NotContains(t, a.page(clerk, list, http.StatusOK), list+"/new")
		require.Equal(t, http.StatusForbidden, clerk.do(http.MethodPost, list, a.advance(s, "1", ""), nil).Code)
		require.Equal(t, http.StatusForbidden, clerk.do(http.MethodGet, list+"/new", nil, nil).Code)
		used := clerk.do(http.MethodPost, advance+"/settle", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"1"}}, nil).Code
		require.Equal(t, map[string]int{"ar": http.StatusForbidden, "ap": http.StatusSeeOther}[s.name], used)

		// A closed month takes neither an advance nor its use.
		month := a.text(`SELECT ledger_period_of($1,$2::date)::text`, a.company, a.today)
		require.NotEmpty(t, month)
		before := a.agrees(s)
		a.exec(`UPDATE accounting_periods SET status='SOFT_CLOSED' WHERE company_id=$1 AND $2::date BETWEEN start_date AND end_date`, a.company, a.today)
		require.Equal(t, http.StatusBadRequest, a.carla.do(http.MethodPost, list, a.advance(s, "1", ""), nil).Code)
		require.Equal(t, http.StatusBadRequest, a.carla.do(http.MethodPost, advance+"/settle", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"2"}}, nil).Code)
		a.exec(`UPDATE accounting_periods SET status='OPEN' WHERE company_id=$1 AND $2::date BETWEEN start_date AND end_date`, a.company, a.today)
		require.Equal(t, before, a.agrees(s))
	}

	core := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := core.company("C")
	_, c := core.everything("clerk", company)
	for _, path := range []string{"/finance/ar/advances", "/finance/ap/advances", "/accounting/advances"} {
		require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, path, nil, nil).Code, path)
	}
	require.NotContains(t, c.do(http.MethodGet, "/finance/ar/payments", nil, nil).Body.String(), "/advances")
}
