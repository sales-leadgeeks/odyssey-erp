//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// TestSalesAtTheTillAreReportedInTotal: a company says with its tax identity that it reports retail
// sales in total. Its tickets get a tax record then, without a number or a buyer, and the tax period
// agrees with the ledger; a refund takes the record back.
func TestSalesAtTheTillAreReportedInTotal(t *testing.T) {
	f := newTillSuite(t)
	clerk, c := f.everything("clerk", f.company)
	f.taxed(f.company, clerk)
	f.exec(`UPDATE tax_account_mappings SET account_id=$2 WHERE company_id=$1 AND category='VAT_OUTPUT'`, f.company, f.accounts[2])
	repository := tax.NewRepository(f.pool)
	service := tax.NewService(repository, nil)
	session := f.open(f.cashier, f.terminal, "0")
	key := 0
	sell := func(lines string) int64 {
		ticket := f.sell(f.cashier, session, lines)
		key++
		f.did(f.cashier, fmt.Sprintf("/tickets/%d/payments", ticket), pay("CARD", f.id(`SELECT (total*100)::bigint FROM pos_tickets WHERE id=$1`, ticket), fmt.Sprint("k", key)))
		return ticket
	}
	outstanding := func() int64 {
		return f.id(`SELECT COUNT(*) FROM tax_capture_outbox o JOIN pos_tickets t ON t.id=o.source_id WHERE o.source_type='POS_TICKET' AND o.completed_at IS NULL AND t.company_id=$1`, f.company)
	}

	// Two units at 100 with 11.5% and one at 5 without tax. Nobody has said how to report it.
	early := sell(f.line(f.a, 2) + "," + f.line(f.b, 1))
	require.Zero(t, outstanding())
	period := f.id(`SELECT id FROM accounting_periods WHERE CURRENT_DATE BETWEEN start_date AND end_date`)
	month := f.id(`INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) ON CONFLICT DO NOTHING RETURNING id`, f.company, period)
	recap := func() string {
		lines, err := service.Recap(t.Context(), f.company, month)
		require.NoError(t, err)
		for _, line := range lines {
			if line.Category == "VAT_OUTPUT" {
				return fmt.Sprintf("%d documents, %d of %d, ledger %d, difference %d", line.DocumentCount, line.TaxAmount, line.TaxableBase, line.GLAmount, line.Difference)
			}
		}
		return "nothing"
	}
	require.Equal(t, "0 documents, 0 of 0, ledger 23, difference -23", recap())
	c.do(http.MethodPost, fmt.Sprintf("/tax/periods/%d/build", month), nil, nil)
	require.Equal(t, "0 documents, 0 of 0, ledger 23, difference -23", recap())
	settings := func() string { return c.do(http.MethodGet, "/tax/settings", nil, nil).Body.String() }
	require.Contains(t, settings(), "say in the identity whether retail sales are reported in total")

	// The company says so, from the first of the month on.
	first := f.text(`SELECT start_date::text FROM accounting_periods WHERE id=$1`, period)
	identity := url.Values{"legal_name": {"PT Toko"}, "npwp": {"0123456789012345"}, "nitku": {"0123456789012345000000"}, "address": {"Jakarta"}, "identity_from": {first}, "retail_in_total": {"1"}}
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/tax/settings/identity", identity, nil).Code)
	require.NotContains(t, settings(), "say in the identity whether")
	require.Contains(t, settings(), "Gabungan / In total")
	next := f.id(`SELECT MAX(next_number) FROM tax_invoice_number_ranges WHERE company_id=$1`, f.company)
	c.do(http.MethodPost, fmt.Sprintf("/tax/periods/%d/build", month), nil, nil)
	require.Equal(t, "1 documents, 23 of 200, ledger 23, difference 0", recap(), "also what was sold before")
	late := sell(f.line(f.a, 1))
	untaxed := sell(f.line(f.b, 1))
	require.EqualValues(t, 1, outstanding(), "a ticket without tax needs no record")
	_ = service.ProcessPending(t.Context(), 1000) // other suites leave documents that cannot be recorded
	require.Zero(t, outstanding())
	require.Equal(t, "2 documents, 35 of 300, ledger 35, difference 0", recap(), "11.50 is 12 for both")
	require.EqualValues(t, 0, f.id(`SELECT COUNT(*) FROM tax_documents WHERE source_type='POS_TICKET' AND (source_id=$1 OR tax_number IS NOT NULL)`, untaxed))
	require.Equal(t, next, f.id(`SELECT MAX(next_number) FROM tax_invoice_number_ranges WHERE company_id=$1`, f.company), "retail uses no numbers")

	// The page shows them by day and not one by one, and an export of tax invoices has none.
	page := c.do(http.MethodGet, fmt.Sprintf("/tax?period_id=%d", month), nil, nil).Body.String()
	require.Contains(t, page, "Sales at the till, reported in total")
	require.Contains(t, page, "Rp 300")
	require.NotContains(t, page, "POS_TICKET")
	documents, err := service.Documents(t.Context(), f.company, month)
	require.NoError(t, err)
	require.Empty(t, documents)

	// A refund takes the record back; one that waits is not recorded any more.
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", early), `{"reason":"broken"}`)
	require.Equal(t, "3 documents, 12 of 100, ledger 12, difference 0", recap())
	days, err := service.RetailSales(t.Context(), f.company, month)
	require.NoError(t, err)
	require.Len(t, days, 1)
	require.Equal(t, []int64{2, 100, 12}, []int64{days[0].Tickets, int64(days[0].TaxableBase), int64(days[0].TaxAmount)})
	waiting := sell(f.line(f.a, 1))
	f.did(f.manager, fmt.Sprintf("/tickets/%d/refund", waiting), `{"reason":"broken"}`)
	require.Zero(t, outstanding())
	_ = service.ProcessPending(t.Context(), 1000)
	require.Equal(t, "3 documents, 12 of 100, ledger 12, difference 0", recap())
	require.Equal(t, "COMPLETED", f.text(`SELECT status FROM pos_tickets WHERE id=$1`, late))

	// Another company learns nothing of it.
	other, _, _ := f.httpSuite.company("B")
	require.Empty(t, func() []tax.RetailDay {
		d, err := service.RetailSales(t.Context(), other, month)
		require.NoError(t, err)
		return d
	}())
}
