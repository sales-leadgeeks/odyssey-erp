//go:build integration

package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestAdvancesOfTheOldBooks: the opening balances take open advances over against their accounts, invoices use them, and
// they stand in the way of undoing only once somebody has used them.
func TestAdvancesOfTheOldBooks(t *testing.T) {
	a := newAdvanceSuite(newHTTPSuite(t))
	a.maps(map[string]string{"AR:ar.advance": "2201", "AP:ap.advance": "1401"})
	a.does(a.anna, openingPage, url.Values{"day": {"2025-06-30"}})
	const customers, suppliers = "customer_advances", "supplier_advances"
	a.fills("accounts", "Account code,Account name,Debit,Credit", "1101@,Kas,5000000,", "1401@,Uang muka,3200000,", "2201@,Uang muka,,1000000", "3100@,Modal,,7200000")
	header := "Payment number,Paid on,Currency,Rate,Not used yet"
	refused := func(part, line, why string) {
		t.Helper()
		answer := a.file(a.anna, part, map[string]string{customers: "Customer code,", suppliers: "Supplier code,"}[part]+header, line)
		require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
		require.Contains(t, answer.Body.String(), why)
	}
	refused(customers, "NOBODY,UM-1,2025-06-01,,,1000000", "There is no customer")
	refused(customers, "PT@,UM-1,2025-07-01,,,1000000", "It was paid after the opening day")
	refused(customers, "PT@,UM-1,2025-06-01,,,0", "The amount has to be more than zero")
	refused(suppliers, "CV@,UP-1,2025-06-01,USD,,200", "Give the rate")
	refused(suppliers, "CV@,UP-1,2025-06-01,,2,200", "An advance in the currency of the company has no rate")
	require.Contains(t, a.page(a.anna, openingPage, http.StatusOK), "the trial balance and its details differ", "without the rows")
	a.fills(customers, "Customer code,"+header, "PT@,UM-1,2025-06-01,,,1000000")
	a.fills(suppliers, "Supplier code,"+header, "CV@,UP-1,2025-05-20,USD,16000,200")
	for _, event := range []string{"payment.recorded", "supplier_payment.recorded"} {
		a.exec(`INSERT INTO webhook_subscriptions(company_id,event_type,endpoint,created_by) SELECT $1,$2,'https://hooks.example.test',MIN(id) FROM users`, a.company, event)
	}
	announced := func() int64 {
		return a.id(`SELECT COUNT(*) FROM webhook_deliveries d JOIN webhook_subscriptions w ON w.id=d.subscription_id WHERE w.company_id=$1`, a.company)
	}
	a.posts()
	require.Zero(t, announced(), "they were paid long ago")
	const books = "1101 5000000, 1401 3200000, 2201 -1000000, 3100 -7200000"
	require.Equal(t, books, a.books("2100-01-01"))
	a.agrees(bothSides[0])
	page := func(s side, number string) string {
		return "/finance/" + s.name + "/advances/" + a.text(`SELECT id::text FROM `+s.name+`_payments WHERE company_id=$1 AND number=$2`, a.company, number)
	}
	ours, theirs := page(bothSides[0], "UM-1"), page(bothSides[1], "UP-1")
	require.Contains(t, a.page(a.carla, "/finance/ar/advances?day=2025-06-30", http.StatusOK), "1.000.000")
	require.Zero(t, a.id(`SELECT COUNT(*) FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1`, a.company))
	_, said := a.carla.tell("/finance/ar/payment-reversals/"+idOf(ours), url.Values{"day": {a.today}, "reason": {"x"}})
	require.Contains(t, said, "comes from the opening balances")

	// Undone and posted again, nothing has used them.
	a.does(a.budi, openingPage+"/undo", url.Values{"reason": {"typo"}, "version": {a.version()}})
	require.Equal(t, "", a.books("2100-01-01"))
	require.Zero(t, a.id(`SELECT (SELECT COUNT(*) FROM ar_payments WHERE company_id=$1)+(SELECT COUNT(*) FROM ap_payments WHERE company_id=$1)`, a.company))
	a.does(a.anna, openingPage, url.Values{"day": {"2025-06-30"}})
	a.posts()
	require.Equal(t, books, a.books("2100-01-01"), "the rows came along")
	ours, theirs = page(bothSides[0], "UM-1"), page(bothSides[1], "UP-1")

	require.Zero(t, announced())
	for _, s := range bothSides { // unlike one of today, which is reversed again
		today := a.records(s, a.advance(s, "1000", ""))
		a.does(a.carla, "/finance/"+s.name+"/payment-reversals/"+idOf(today), url.Values{"day": {a.today}, "reason": {"x"}})
	}
	require.EqualValues(t, 2, announced())
	a.exec(`DELETE FROM webhook_deliveries WHERE subscription_id IN (SELECT id FROM webhook_subscriptions WHERE company_id=$1)`, a.company)
	a.exec(`DELETE FROM webhook_subscriptions WHERE company_id=$1`, a.company)

	// An invoice uses it, and money of the other one comes back.
	invoice := a.billed(bothSides[0], "400000", "")
	a.does(a.carla, ours+"/settle", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"400000"}})
	require.Equal(t, "PAID 0 open, 600000 in advance", a.status(invoice)+" "+a.agrees(bothSides[0]))
	_, said = a.budi.tell(openingPage+"/undo", url.Values{"reason": {"x"}, "version": {a.version()}})
	require.Contains(t, said, "An advance of a customer that was used or paid back")
	require.NotEmpty(t, theirs)
	require.Equal(t, "POSTED", a.text(`SELECT status FROM company_openings WHERE company_id=$1 AND status<>'UNDONE'`, a.company))

	// Taken back, nothing has used it. What is left is the invoice of today.
	a.does(a.carla, ours+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}})
	a.does(a.budi, openingPage+"/undo", url.Values{"reason": {"typo"}, "version": {a.version()}})
	require.Equal(t, "1201 400000, 4100 -400000", a.books("2100-01-01"))
	require.Equal(t, "POSTED 400000 open, 0 in advance", a.status(invoice)+" "+a.agrees(bothSides[0]))
}

// TestAdvancesOfTheOldBooksHaveHadTheirVAT: the trial balance has them without it, and an invoice is less both. Only the use
// is in the tax records of this company.
func TestAdvancesOfTheOldBooksHaveHadTheirVAT(t *testing.T) {
	v := newVATSuite(newHTTPSuite(t))
	v.exec(`UPDATE company_tax_identities SET coretax_numbers=TRUE WHERE company_id=$1`, v.company)
	v.does(v.anna, openingPage, url.Values{"day": {"2025-06-30"}})
	v.fills("accounts", "Account code,Account name,Debit,Credit", "1101@,Kas,1000000,", "2201@,Uang muka,,1000000")
	const header = "Customer code,Payment number,Paid on,Currency,Rate,Not used yet,VAT of the advance"
	for line, why := range map[string]string{"PT@,UM-1,2025-06-01,,,1000000,1000000": "VAT cannot be less than zero", "PT@,UM-1,2025-06-01,,,1000000,10.5": "VAT in rupiah has no cents", "PT@,UM-1,2025-06-01,USD,16000,100,11": "VAT is only for advances in rupiah"} {
		answer := v.file(v.anna, "customer_advances", header, line)
		require.Equal(t, http.StatusUnprocessableEntity, answer.Code)
		require.Contains(t, answer.Body.String(), why)
	}
	v.fills("customer_advances", header, "PT@,UM-1,2025-06-01,,,1000000,110000")
	v.posts()
	ar := bothSides[0]
	advance := "/finance/ar/advances/" + v.text(`SELECT id::text FROM ar_payments WHERE company_id=$1 AND number='UM-1'`, v.company)
	require.Equal(t, "1110000", v.free(advance), "invoices are less that much")
	require.Equal(t, "0 open, 1000000 in advance", v.agrees(ar))
	require.Equal(t, "", v.recorded(ar), "its tax invoice is in the old books")
	invoice := v.taxedBill(ar, "3000000", "330000", "3330000")
	v.does(v.carla, advance+"/plans", url.Values{"invoice_id": {idOf(invoice)}, "amount": {"1110000"}})
	v.carla.do(http.MethodPost, invoice+"/post", nil, nil)
	require.Equal(t, "2220000 open, 0 in advance", v.agrees(ar))
	require.Equal(t, "-220000", v.on("2301"))
	require.ElementsMatch(t, []string{"INVOICE 3000000 330000", "ADVANCE_USE -1000000 -110000"}, strings.Split(v.recorded(ar), ", "))

	// Taken back, its VAT stays in the tax records, and so does the opening.
	v.does(v.carla, advance+"/invoices/"+idOf(invoice)+"/release", url.Values{"note": {"x"}})
	require.Contains(t, v.recorded(ar), "ADVANCE_USE 1000000 110000")
	v.agrees(ar)
	_, said := v.budi.tell(openingPage+"/undo", url.Values{"reason": {"x"}, "version": {v.version()}})
	require.Contains(t, said, "An advance of a customer that was used or paid back")
}
