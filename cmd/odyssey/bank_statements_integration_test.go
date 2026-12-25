//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestStatementsOfAllAccounts: there is one way to import a statement, at its account. The list shows those of every
// account, and marking one as checked changes nothing else.
func TestStatementsOfAllAccounts(t *testing.T) {
	for _, profile := range releaseProfiles {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, customer, _ := f.company("A")
			other, stranger, _ := f.company("B")
			_, c := f.everything("clerk", company)
			_, foreign := f.everything("stranger", other)
			f.user("reader", company, "finance.gl.view")
			reader := f.signIn("reader")
			account := func(company int64, name, currency string) int64 {
				ledger := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Bank','ASSET',$2) RETURNING id`, name+f.suffix[4:], company)
				return f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,$2,$3,$4,$5) RETURNING id`, company, name, f.suffix, currency, ledger)
			}
			first, second, theirs := account(company, "Aa", "IDR"), account(company, "Bb", "USD"), account(other, "Zz", "IDR")
			statement := func(account int64, amounts ...float64) int64 {
				id := f.id(`INSERT INTO bank_statements(bank_account_id,statement_date,status) VALUES($1,'2026-05-04','DRAFT') RETURNING id`, account)
				for _, amount := range amounts {
					f.exec(`INSERT INTO bank_statement_lines(statement_id,trx_date,description,amount) VALUES($1,'2026-05-04','<b>row</b>',$2)`, id, amount)
				}
				return id
			}
			ours, hidden := statement(second, 1250.75, -50.25), statement(theirs, 99)
			const page = "/accounting/banks/statements"
			at := fmt.Sprintf("%s/%d", page, ours)

			list := reader.do(http.MethodGet, page, nil, nil).Body.String()
			require.Contains(t, list, at)
			require.Contains(t, list, "USD 1.250,75")
			require.Contains(t, list, "USD 50,25")
			require.NotContains(t, list, fmt.Sprintf("%s/%d", page, hidden))
			require.NotContains(t, list, ">Zz")

			// The file is chosen at the account, which knows what it has already.
			w := c.do(http.MethodPost, page+"/import", url.Values{"bank_account_id": {fmt.Sprint(second)}}, nil)
			require.Equal(t, http.StatusSeeOther, w.Code)
			require.Equal(t, fmt.Sprintf("/finance/banking/accounts/%d", second), w.Header().Get("Location"))
			require.Contains(t, c.do(http.MethodGet, w.Header().Get("Location"), nil, nil).Body.String(), "Choose the file here, at its account.")
			_, said := c.tell(page+"/import", nil)
			require.Contains(t, said, "Choose the file here, at its account.")
			require.Contains(t, said, fmt.Sprintf("/finance/banking/accounts/%d", second), "without an account, all of them")

			require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, page+"/import", url.Values{"bank_account_id": {fmt.Sprint(theirs)}}, nil).Code)

			// An invoice that an earlier release proposed is shown, if it is one of the company.
			mine := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,1250.75,'POSTED',NOW()) RETURNING id`, "MINE"+f.suffix, customer)
			others := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,50.25,'POSTED',NOW()) RETURNING id`, "THEIRS"+f.suffix, stranger)
			f.exec(`UPDATE bank_statement_lines SET matched_doc_type='AR_INVOICE',matched_doc_id=CASE WHEN amount>0 THEN $2::bigint ELSE $3::bigint END WHERE statement_id=$1`, ours, mine, others)
			detail := reader.do(http.MethodGet, at, nil, nil).Body.String()
			require.Contains(t, detail, "MINE"+f.suffix)
			require.NotContains(t, detail, "THEIRS"+f.suffix)
			require.Contains(t, detail, "&lt;b&gt;row&lt;/b&gt;")

			require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, at+"/confirm", nil, nil).Code)
			require.Equal(t, http.StatusNotFound, foreign.do(http.MethodGet, at, nil, nil).Code)
			require.Equal(t, http.StatusNotFound, foreign.do(http.MethodPost, at+"/confirm", nil, nil).Code)
			for _, nothing := range []string{"/0", "/-7", "/abc"} {
				require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, page+nothing, nil, nil).Code, nothing)
			}
			for range 2 {
				_, said = c.tell(at+"/confirm", nil)
				require.Contains(t, said, "The statement is marked as checked")
			}
			require.Equal(t, "RECONCILED 1", f.text(`SELECT status||' '||(SELECT COUNT(*) FROM audit_logs WHERE action='bank_statement.checked' AND entity_id=bank_statements.id::text AND company_id=$2) FROM bank_statements WHERE id=$1`, ours, company))
			require.Zero(t, f.id(`SELECT COUNT(*) FROM bank_transactions WHERE bank_account_id=$1`, second))

			// Newer ones do not hide it: there is a page for the older, and one for each account.
			f.exec(`INSERT INTO bank_statements(bank_account_id,statement_date,status) SELECT $1,'2026-06-01'::date+n,'DRAFT' FROM GENERATE_SERIES(1,100) n`, first)
			list = reader.do(http.MethodGet, page, nil, nil).Body.String()
			require.NotContains(t, list, at+`"`)
			require.Contains(t, list, "?account=0&amp;page=2")
			last := reader.do(http.MethodGet, page+"?page=2", nil, nil).Body.String()
			require.Contains(t, last, at+`"`)
			require.NotContains(t, last, "page=3")
			require.Contains(t, reader.do(http.MethodGet, fmt.Sprintf("%s?account=%d", page, second), nil, nil).Body.String(), at+`"`)
			require.NotContains(t, reader.do(http.MethodGet, fmt.Sprintf("%s?account=%d", page, theirs), nil, nil).Body.String(), fmt.Sprintf("%s/%d\"", page, hidden))
		})
	}
}
