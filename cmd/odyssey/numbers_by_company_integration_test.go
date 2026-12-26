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
)

// TestEachCompanyNumbersItsOwnInvoices: a number that another company uses is free, one that is taken in the company is
// not, and nobody can tell from their own numbers how many the others have.
func TestEachCompanyNumbersItsOwnInvoices(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		enter := func(c *sweepClient, customer int64, number string) (int, string) {
			return c.tell("/finance/ar/invoices", url.Values{"customer_id": {fmt.Sprint(customer)}, "number": {number}, "total": {"10"}, "due_date": {"2027-01-31"}, "currency": {"IDR"}})
		}
		numbers := func(company int64) string {
			return f.text(`SELECT COALESCE(STRING_AGG(number,' ' ORDER BY id),'') FROM ar_invoices WHERE company_id=$1`, company)
		}
		a, customerA, _ := f.company("A")
		b, customerB, _ := f.company("B")
		f.user("ann", a, "finance.ar.view", "finance.ar.edit", "finance.ar.invoice")
		f.user("bob", b, "finance.ar.view", "finance.ar.edit", "finance.ar.invoice")
		ann, bob := f.signIn("ann"), f.signIn("bob")
		typed := "TYPED/" + f.suffix
		for _, who := range []struct {
			client   *sweepClient
			customer int64
		}{{ann, customerA}, {bob, customerB}} {
			status, said := enter(who.client, who.customer, typed)
			require.Equal(t, http.StatusSeeOther, status, said)
			enter(who.client, who.customer, "")
			enter(who.client, who.customer, "")
		}
		month := time.Now().Format("0601")
		want := fmt.Sprintf("%s INV-%s-00001 INV-%s-00002", typed, month, month)
		require.Equal(t, want, numbers(a))
		require.Equal(t, want, numbers(b))
		status, said := enter(ann, customerA, typed)
		require.Equal(t, http.StatusBadRequest, status)
		require.Contains(t, said, typed)
		require.Equal(t, want, numbers(a))
		require.Equal(t, 1, strings.Count(ann.do(http.MethodGet, "/finance/ar/invoices", nil, nil).Body.String(), ">"+typed+"<"), "its own only")
	})
}
