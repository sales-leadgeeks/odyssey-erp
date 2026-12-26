//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestPaymentsNameTheirBankAccount: the money of a payment goes through the ledger account of the bank account, and its
// movement is there when the statement arrives.
func TestPaymentsNameTheirBankAccount(t *testing.T) {
	for _, side := range []string{"ap", "ar"} {
		t.Run(side, func(t *testing.T) {
			m := newMoneyAround(t, side, "IDR")
			m.rated(16000)
			sign := map[string]int64{"ap": -1, "ar": 1}[side]
			m.banks()
			rupiah, ledger := m.bank, m.ledgered
			m.currency = "USD"
			m.banks()
			dollars := m.bank
			m.bank, m.currency = 0, "IDR"
			elsewhere, _, _ := m.httpSuite.company("B")
			theirs := m.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Theirs','1','IDR',$2) RETURNING id`, elsewhere, ledger)

			list := "/finance/" + side + "/payments"
			invoice := m.post("250000", 0)
			page := m.clerk.do(http.MethodGet, list+"/new", nil, nil).Body.String()
			require.Contains(t, page, `name="bank_account_id"`)
			require.NotContains(t, page, "Theirs")
			form := func(bank int64) url.Values {
				return url.Values{"supplier_id": {fmt.Sprint(m.supplier)}, "amount": {"300000"}, "paid_at": {time.Now().Format(time.DateOnly)}, "method": {"TRANSFER"}, side + "_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {"250000"}, "bank_account_id": {fmt.Sprint(bank)}}
			}
			payments := func() int64 {
				return m.id(`SELECT COUNT(*) FROM `+side+`_payments WHERE bank_account_id IS NOT NULL AND company_id=$1`, m.company)
			}
			m.clerk.quiet()
			refused := m.clerk.do(http.MethodPost, list, form(dollars), nil)
			require.Contains(t, refused.Body.String(), "This bank account is in another currency")
			require.Contains(t, refused.Body.String(), fmt.Sprintf(`<option value="%d" selected`, dollars), "what was chosen stays")
			require.Equal(t, http.StatusBadRequest, m.clerk.do(http.MethodPost, list, form(theirs), nil).Code)
			m.exec(`UPDATE bank_accounts SET is_active=FALSE WHERE id=$1`, rupiah)
			require.Contains(t, m.clerk.do(http.MethodPost, list, form(rupiah), nil).Body.String(), "is not active")
			m.exec(`UPDATE bank_accounts SET is_active=TRUE WHERE id=$1`, rupiah)
			require.EqualValues(t, 0, payments())
			require.EqualValues(t, 0, m.balance(m.ledger["CASH"]))

			require.Equal(t, http.StatusSeeOther, m.clerk.do(http.MethodPost, list, form(rupiah), nil).Code)
			payment := m.id(`SELECT MAX(id) FROM ` + side + `_payments`)
			require.EqualValues(t, 300000*sign, m.balance(ledger))
			require.EqualValues(t, 0, m.balance(m.ledger["CASH"]))

			// The statement has it two days later: the page offers what was recorded, and both are the same money.
			m.exec(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,CURRENT_DATE,$2,'TRSF E-BANKING','PENDING')`, rupiah, 300000*sign)
			account := fmt.Sprintf("/finance/banking/accounts/%d", rupiah)
			number := m.text(`SELECT number FROM `+side+`_payments WHERE id=$1`, payment)
			require.Contains(t, m.clerk.do(http.MethodGet, account, nil, nil).Body.String(), number)
			row, recorded := m.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND status='PENDING'`, rupiah), m.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND status='CLEARED'`, rupiah)
			_, said := m.clerk.tell("/finance/banking/transactions/"+row+"/reconcile", url.Values{"same_as": {recorded}})
			require.Equal(t, "MATCHED RECONCILED", m.text(`SELECT (SELECT status FROM bank_transactions WHERE id=$1::uuid)||' '||(SELECT status FROM bank_transactions WHERE id=$2::uuid)`, row, recorded), said)

			// What was too much goes back through the same account, unless somebody chooses another.
			credit := fmt.Sprintf("/finance/%s/credits/%d", side, payment)
			require.Contains(t, m.clerk.do(http.MethodGet, credit, nil, nil).Body.String(), fmt.Sprintf(`<option value="%d" selected`, rupiah))
			require.True(t, m.does(credit+"/refund", url.Values{"amount": {"20000"}, "note": {"x"}, "bank_account_id": {fmt.Sprint(rupiah)}}))
			require.EqualValues(t, 280000*sign, m.balance(ledger))
			refund := m.id(`SELECT MAX(id) FROM ` + side + `_payments`)
			require.True(t, m.does(fmt.Sprintf("%s/refunds/%d/reverse", credit, refund), url.Values{"note": {"x"}}))
			require.True(t, m.does(credit+"/refund", url.Values{"amount": {"10000"}, "note": {"x"}, "bank_account_id": {"0"}}))
			require.EqualValues(t, -10000*sign, m.balance(m.ledger["CASH"]))
			require.True(t, m.does(fmt.Sprintf("%s/refunds/%d/reverse", credit, m.id(`SELECT MAX(id) FROM `+side+`_payments`)), url.Values{"note": {"x"}}))
			require.True(t, m.does(fmt.Sprintf("/finance/%s/payment-reversals/%d", side, payment), url.Values{"reason": {"x"}}))
			require.EqualValues(t, 0, m.balance(ledger))
			require.EqualValues(t, 0, m.balance(m.ledger["CASH"]))
			require.Equal(t, "0.00", m.text(`SELECT SUM(amount)::text FROM bank_transactions WHERE bank_account_id=$1 AND status<>'MATCHED'`, rupiah))
			require.EqualValues(t, 4, m.id(`SELECT COUNT(DISTINCT gl_journal_id) FROM bank_transactions WHERE bank_account_id=$1`, rupiah))
		})
	}
}

// TestMoneyInTheBankIsRevalued: what is on an account in dollars is worth what the rate of the last day says, and goes on
// from there. What was gained on money that has left comes with the next revaluation.
func TestMoneyInTheBankIsRevalued(t *testing.T) {
	const page = "/accounting/revaluations"
	m := newMoneyAround(t, "ar", "USD")
	m.revaluedOn()
	m.banks()
	last, end := m.lastMonth()
	before := m.id(`SELECT id FROM periods WHERE id=ledger_period_of($1,$2::date)`, m.company, end.AddDate(0, 0, 1).AddDate(0, -1, -1).Format(time.DateOnly))
	first, err := time.Parse(time.DateOnly, m.text(`SELECT end_date::text FROM periods WHERE id=$1`, before))
	require.NoError(t, err)
	require.Equal(t, "OPEN", m.text(`SELECT ledger_period_status($1,ARRAY[$2::bigint])`, before, m.company))
	defer m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	rate := func(day time.Time, value int) {
		m.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',$1::date,$2,'MANUAL',NOW())`, day.Format(time.DateOnly), value)
	}
	rate(first.AddDate(0, 0, -10), 10000)
	rate(first, 12000)
	rate(first.AddDate(0, 0, 10), 13000)
	rate(end, 14000)
	gains := m.id(`SELECT account_id FROM account_mappings WHERE module='FX' AND key='fx.revaluation.gain'`)
	earlier := m.balance(gains)
	contra := m.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Suite','EQUITY') RETURNING id`, "Q"+m.suffix[6:])
	move := func(day time.Time, amount string) {
		t.Helper()
		account := fmt.Sprintf("/finance/banking/accounts/%d", m.bank)
		require.True(t, m.does(account+"/transactions", url.Values{"date": {day.Format(time.DateOnly)}, "amount": {amount}, "description": {"x"}, "contra_account_id": {fmt.Sprint(contra)}}))
	}
	move(first.AddDate(0, 0, -10), "100")
	require.EqualValues(t, 1000000, m.balance(m.ledgered))
	// Rows of a statement that nobody has booked are not in the ledger yet.
	m.exec(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,$2::date,55,'x','PENDING')`, m.bank, first.Format(time.DateOnly))

	run := func(month int64) string {
		t.Helper()
		preview := m.clerk.do(http.MethodGet, fmt.Sprintf("%s?month=%d", page, month), nil, nil).Body.String()
		require.Contains(t, preview, "Bank account")
		_, body := m.clerk.tell(page, url.Values{"period_id": {fmt.Sprint(month)}})
		require.NotContains(t, body, "What was open then is another")
		return m.text(`SELECT id::text FROM fx_revaluation_runs WHERE company_id=$1 AND period_id=$2 AND undone_at IS NULL`, m.company, month)
	}
	id := run(before)
	require.EqualValues(t, 1200000, m.balance(m.ledgered), "it stays, there is no original rate to go back to")
	require.EqualValues(t, -200000, m.balance(gains)-earlier)
	require.Equal(t, "BANK 100.00 1000000.00 1200000.00", m.text(`SELECT kind||' '||amount||' '||carried||' '||value FROM fx_revaluation_lines WHERE run_id=$1::bigint`, id))

	// It can be taken back and repeated.
	require.True(t, m.does(page+"/"+id+"/undo", url.Values{"reason": {"x"}}))
	require.EqualValues(t, 1000000, m.balance(m.ledgered))
	run(before)
	require.EqualValues(t, 1200000, m.balance(m.ledgered))

	// All of it leaves at 13,000: another 100,000 were gained, which only the empty account knows.
	move(first.AddDate(0, 0, 10), "-100")
	require.EqualValues(t, -100000, m.balance(m.ledgered))
	run(last)
	require.EqualValues(t, 0, m.balance(m.ledgered))
	require.EqualValues(t, -300000, m.balance(gains)-earlier)

	// Money in several currencies on one account of the ledger cannot be told apart.
	m.exec(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id,initial_balance) VALUES($1,'Rupiah','MIXED','IDR',$2,5)`, m.company, m.ledgered)
	require.Contains(t, m.clerk.do(http.MethodGet, fmt.Sprintf("%s?month=%d", page, last), nil, nil).Body.String(), "whose ledger account is also used for other currencies")
}
