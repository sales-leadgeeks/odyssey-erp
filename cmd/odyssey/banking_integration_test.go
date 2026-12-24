//go:build integration

package main

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestMoneyMovesBetweenBankAccounts with its journal, in any currency, once.
func TestMoneyMovesBetweenBankAccounts(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		f.user("cashier", company, "finance.gl.view", "finance.gl.edit")
		f.user("reader", company, "finance.gl.view")
		f.user("away", other, "finance.gl.view", "finance.gl.edit")
		c, r, x := f.signIn("cashier"), f.signIn("reader"), f.signIn("away")
		ledger := func(code, kind string) int64 {
			return f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$1,$2::account_type) RETURNING id`, code+f.suffix[6:], kind)
		}
		bca, dollars, fees := ledger("B1", "ASSET"), ledger("B2", "ASSET"), ledger("F", "EXPENSE")
		group := ledger("G", "ASSET")
		f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, group)
		open := func(name, currency string, account int64) (string, int64) {
			_, page := c.tell("/finance/banking/accounts", url.Values{"name": {name}, "account_number": {"1"}, "currency": {currency}, "initial_balance": {"1000.50"}, "gl_account_id": {fmt.Sprint(account)}})
			return page, f.id(`SELECT COALESCE(MAX(id),0) FROM bank_accounts WHERE company_id=$1 AND name=$2`, company, name)
		}
		page, main := open("Main", "IDR", bca)
		require.Contains(t, page, "Bank account added")
		_, foreign := open("Dollars", "USD", dollars)
		page, none := open("Wrong", "IDR", fees)
		require.Contains(t, page, "needs an asset account")
		require.Zero(t, none)
		_, none = open("Closed", "IDR", group)
		require.Zero(t, none, "an inactive account takes no postings")
		require.Regexp(t, `<option value="`+fmt.Sprint(bca)+`">`, c.do(http.MethodGet, "/finance/banking/accounts", nil, nil).Body.String())

		day := f.text(`SELECT GREATEST(start_date,CURRENT_DATE-1)::text FROM accounting_periods WHERE status='OPEN' AND CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id DESC LIMIT 1`)
		balance := func(account int64) string {
			return f.text(`SELECT TRIM_SCALE(b.initial_balance+COALESCE(SUM(t.amount),0))::text FROM bank_accounts b LEFT JOIN bank_transactions t ON t.bank_account_id=b.id WHERE b.id=$1 GROUP BY b.id`, account)
		}
		booked := func(account int64) string {
			return f.text(`SELECT TRIM_SCALE(COALESCE(SUM(debit-credit),0))::text FROM journal_lines WHERE account_id=$1`, account)
		}
		record := func(c *sweepClient, more ...string) string {
			form := url.Values{"date": {day}, "amount": {"-25000.25"}, "description": {"Admin fee"}, "contra_account_id": {fmt.Sprint(fees)}, "request": {uuid.NewString()}}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			_, page := c.tell(fmt.Sprintf("/finance/banking/accounts/%d/transactions", main), form)
			return page
		}
		once := uuid.NewString()
		require.Contains(t, record(c, "request", once), "Transaction recorded and posted")
		require.Contains(t, record(c, "request", once), "has been recorded already")
		require.Contains(t, record(c, "amount", "1.234"), "at most two decimals")
		require.Contains(t, record(c, "date", ""), "Enter the date")
		require.Contains(t, record(c, "contra_account_id", fmt.Sprint(bca)), "Choose an active ledger account")
		require.Contains(t, record(c, "date", "1999-01-01"), "No accounting period is open")
		require.Equal(t, "-23999.75 -25000.25 25000.25", balance(main)+" "+booked(bca)+" "+booked(fees))

		move := func(from, to int64, more ...string) string {
			form := url.Values{"from_account_id": {fmt.Sprint(from)}, "to_account_id": {fmt.Sprint(to)}, "date": {day}, "amount": {"1500000"}, "description": {"Exchange"}, "request": {uuid.NewString()}}
			for i := 0; i < len(more); i += 2 {
				form.Set(more[i], more[i+1])
			}
			_, page := c.tell("/finance/banking/transfer", form)
			return page
		}
		require.Contains(t, move(main, main), "Choose two different accounts")
		require.Contains(t, move(main, foreign), "enter the received amount")
		request := uuid.NewString()
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { move(main, foreign, "received", "100", "request", request) })
		}
		wg.Wait()
		for range 4 {
			c.do(http.MethodGet, "/profile", nil, nil)
		}
		require.Equal(t, "-1523999.75 1100.5", balance(main)+" "+balance(foreign), "each in its own currency, once")
		require.Equal(t, "-1525000.25 1500000", booked(bca)+" "+booked(dollars), "the ledger in that of the company")
		f.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD' OR base_currency='USD'`)
		require.Contains(t, move(foreign, main, "amount", "10", "received", "151000.10"), "Transfer recorded", "the received rupiahs say what it is worth")
		require.Equal(t, "1348999.9", booked(dollars))

		record(c, "contra_account_id", fmt.Sprint(fees), "amount", "-1") // the ledger account of the rupiahs
		withRate := func(amount string) string {
			_, page := c.tell(fmt.Sprintf("/finance/banking/accounts/%d/transactions", foreign), url.Values{"date": {day}, "amount": {amount}, "description": {"Wire fee"}, "contra_account_id": {fmt.Sprint(fees)}, "request": {uuid.NewString()}})
			return page
		}
		before := booked(fees)
		require.NotContains(t, withRate("-2.50"), "Transaction recorded", "without a rate nobody knows what it is worth")
		require.Equal(t, before, booked(fees))
		f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source) VALUES('IDR','USD',$1::date,16000.4,'MANUAL')`, day)
		require.Contains(t, withRate("-2.50"), "Transaction recorded and posted")
		require.Equal(t, "40001 1308998.9", f.text(`SELECT TRIM_SCALE(SUM(debit-credit)-$2::numeric)::text FROM journal_lines WHERE account_id=$1`, fees, before)+" "+booked(dollars))

		require.Equal(t, http.StatusForbidden, r.do(http.MethodPost, "/finance/banking/transfer", url.Values{}, nil).Code)
		require.Equal(t, http.StatusNotFound, x.do(http.MethodGet, fmt.Sprintf("/finance/banking/accounts/%d", main), nil, nil).Code)
		require.GreaterOrEqual(t, x.do(http.MethodPost, "/finance/banking/transfer", url.Values{"from_account_id": {fmt.Sprint(main)}, "to_account_id": {fmt.Sprint(foreign)}, "amount": {"1"}, "date": {day}, "description": {"x"}, "received": {"1"}}, nil).Code, 400)
	})
}

// TestAStatementIsCheckedImportedAndPosted: nothing is saved before the user has seen it,
// a file comes in once, and every row finds its way to the ledger or is matched.
func TestAStatementIsCheckedImportedAndPosted(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	f.user("cashier", company, "finance.gl.view", "finance.gl.edit")
	f.user("away", other, "finance.gl.view", "finance.gl.edit")
	c, x := f.signIn("cashier"), f.signIn("away")
	bank := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "B"+f.suffix[6:])
	fees := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Fees','EXPENSE') RETURNING id`, "F"+f.suffix[6:])
	account := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','IDR',$2) RETURNING id`, company, bank)
	path := fmt.Sprintf("/finance/banking/accounts/%d", account)
	day := f.text(`SELECT GREATEST(start_date,CURRENT_DATE-1)::text FROM accounting_periods WHERE status='OPEN' AND CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id DESC LIMIT 1`)
	upload := func(c *sweepClient, content string) (int, string) {
		var body bytes.Buffer
		form := multipart.NewWriter(&body)
		require.NoError(t, form.WriteField("csrf_token", c.csrf))
		part, err := form.CreateFormFile("statement", "july.csv")
		require.NoError(t, err)
		_, _ = part.Write([]byte(content))
		require.NoError(t, form.Close())
		w := c.sendAs(form.FormDataContentType(), http.MethodPost, path+"/import", body.String())
		return w.Code, w.Body.String()
	}
	confirm := func(page string) string {
		found := regexp.MustCompile(`name="content" value="([^"]+)"`).FindStringSubmatch(page)
		require.NotNil(t, found, "there is something to confirm")
		_, page = c.tell(path+"/import", url.Values{"filename": {"july.csv"}, "content": {strings.ReplaceAll(found[1], "&#43;", "+")}})
		return page
	}
	count := func() int64 { return f.id(`SELECT COUNT(*) FROM bank_transactions WHERE bank_account_id=$1`, account) }
	file := "date,amount,description,reference\n" + day + ",9000.50,<b>Deposit</b>,R1\n" + day + ",-2500,Monthly fee,\n" + day + ",-100000,ATM,\n" + day + ",-100000,ATM,\n"
	code, page := upload(c, file)
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, page, "<strong>4</strong>")
	require.Contains(t, page, "&lt;b&gt;Deposit&lt;/b&gt;")
	require.Zero(t, count(), "seen, not saved")
	require.Contains(t, confirm(page), "4 new, 0 known")
	require.EqualValues(t, 4, count())
	code, page = upload(c, file+day+",7,Later,\n")
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, page, "<strong>1</strong>")
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() { confirm(page) })
	}
	wg.Wait()
	require.EqualValues(t, 5, count())
	require.EqualValues(t, 5, f.id(`SELECT COUNT(*) FROM bank_statement_lines l JOIN bank_statements s ON s.id=l.statement_id WHERE s.bank_account_id=$1`, account))
	code, page = upload(c, "date,amount\n"+day+",1\n"+day+",one\n")
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, page, "Line 3")
	require.EqualValues(t, 5, count(), "all or nothing")
	code, _ = upload(x, file)
	require.Equal(t, http.StatusNotFound, code)
	// One that an earlier release imported has the reference in another place, or the
	// amount as the file wrote it in its fingerprint.
	f.exec(`UPDATE bank_transactions SET external_reference=reference,fingerprint=NULL WHERE bank_account_id=$1 AND reference='R1'`, account)
	f.exec(`UPDATE bank_transactions SET fingerprint=ENCODE(SHA256(($1::text||'|'||date||'|-2500|')::bytea),'hex') WHERE bank_account_id=$1 AND description='Monthly fee'`, account)
	_, page = upload(c, file)
	require.Contains(t, page, "<strong>0</strong>")
	_, page = upload(c, "date,amount\n"+day+",7.00\n"+day+",\"-100,000.00\"\n")
	require.Contains(t, page, "<strong>0</strong>", "written in another way")

	row := func(description string) string {
		return f.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND description=$2 ORDER BY id LIMIT 1`, account, description)
	}
	state := func(id string) string {
		return f.text(`SELECT status||' '||COALESCE((SELECT STRING_AGG(a.name||' '||TRIM_SCALE(l.debit-l.credit),', ' ORDER BY a.name) FROM journal_lines l JOIN accounts a ON a.id=l.account_id WHERE l.je_id=t.gl_journal_id),'-') FROM bank_transactions t WHERE id=$1::uuid`, id)
	}
	fee := row("Monthly fee")
	book := func(id string, contra int64) string {
		_, page := c.tell("/finance/banking/pending/"+id, url.Values{"contra_account_id": {fmt.Sprint(contra)}, "bank_account_id": {fmt.Sprint(account)}})
		return page
	}
	require.Equal(t, http.StatusNotFound, x.do(http.MethodPost, "/finance/banking/pending/"+fee, url.Values{"contra_account_id": {fmt.Sprint(fees)}}, nil).Code)
	require.Contains(t, book(fee, bank), "Choose an active ledger account")
	require.Equal(t, "PENDING -", state(fee))
	require.Contains(t, book(fee, fees), "Transaction posted")
	require.Equal(t, "CLEARED Bank -2500, Fees 2500", state(fee))
	require.Contains(t, book(fee, fees), "is not waiting")
	_, page = c.tell("/finance/banking/transactions/"+fee+"/reconcile", nil)
	require.Contains(t, page, "Transaction reconciled")
	require.Equal(t, "RECONCILED Bank -2500, Fees 2500", state(fee), "it keeps its journal")
	_, _ = c.tell("/finance/banking/transactions/"+row("<b>Deposit</b>")+"/reconcile", nil)
	require.Equal(t, "RECONCILED -", state(row("<b>Deposit</b>")), "another document has recorded it")
	_, page = c.tell("/finance/banking/transactions/"+fee+"/reconcile", nil)
	require.Contains(t, page, "has been reconciled already")
}

// TestMoneyThatWasRecordedBeforeCountsOnce: the bank reports an entry that is in the
// account already, some days later and in other words.
func TestMoneyThatWasRecordedBeforeCountsOnce(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		company, _, _ := f.company("A")
		f.user("cashier", company, "finance.gl.view", "finance.gl.edit")
		c := f.signIn("cashier")
		bank := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "B"+f.suffix[6:])
		fees := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Fees','EXPENSE') RETURNING id`, "F"+f.suffix[6:])
		open := func(name string) int64 {
			return f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id,initial_balance) VALUES($1,$2,'1','IDR',$3,1000) RETURNING id`, company, name, bank)
		}
		account, second := open("Main"), open("Second")
		day := f.text(`SELECT GREATEST(start_date,CURRENT_DATE-1)::text FROM accounting_periods WHERE status='OPEN' AND CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id DESC LIMIT 1`)
		record := func(account int64, amount string) string {
			request := uuid.NewString()
			_, page := c.tell(fmt.Sprintf("/finance/banking/accounts/%d/transactions", account), url.Values{"date": {day}, "amount": {amount}, "description": {"Recorded"}, "contra_account_id": {fmt.Sprint(fees)}, "request": {request}})
			require.Contains(t, page, "Transaction recorded and posted")
			return request
		}
		own, less, elsewhere := record(account, "-250"), record(account, "-249"), record(second, "-250")
		row := f.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status,import_run_id)
			SELECT $1,$2::date+3,-250,'BY BANK','PENDING',(SELECT MAX(id) FROM statement_import_runs) RETURNING id::text`, account, day)
		path := fmt.Sprintf("/finance/banking/accounts/%d", account)
		match := func(with string) (int, string) {
			w := c.do(http.MethodPost, "/finance/banking/transactions/"+row+"/reconcile", url.Values{"same_as": {with}}, nil)
			return w.Code, c.do(http.MethodGet, path, nil, nil).Body.String()
		}
		state := func() string {
			return f.text(`SELECT STRING_AGG(status,' ' ORDER BY amount,description) FROM bank_transactions WHERE bank_account_id=$1`, account)
		}
		page := c.do(http.MethodGet, path, nil, nil).Body.String()
		require.Contains(t, page, `<option value="`+own+`">`)
		require.NotContains(t, page, `<option value="`+less+`">`)
		require.Contains(t, page, "IDR 251,00", "both count until they are matched")
		for _, wrong := range []string{less, elsewhere, row, uuid.NewString()} {
			_, page = match(wrong)
			require.Contains(t, page, "Choose a transaction that was recorded in this account with the same amount")
			require.Equal(t, "PENDING CLEARED CLEARED", state())
		}
		code, _ := match("x")
		require.Equal(t, http.StatusBadRequest, code)
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { match(own) })
		}
		wg.Wait()
		require.Equal(t, "MATCHED RECONCILED CLEARED", state())
		page = c.do(http.MethodGet, path, nil, nil).Body.String()
		require.Contains(t, page, "IDR 501,00")
		require.NotContains(t, page, "IDR 251,00")
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='bank_transaction.matched' AND entity_id=$1`, own))

		// Both accounts have one ledger account, so their transfer has no journal.
		_, page = c.tell("/finance/banking/transfer", url.Values{"from_account_id": {fmt.Sprint(account)}, "to_account_id": {fmt.Sprint(second)}, "date": {day}, "amount": {"70"}, "description": {"Between"}, "request": {uuid.NewString()}})
		require.Contains(t, page, "Transfer recorded")
		row = f.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,$2,-70,'BY BANK','PENDING') RETURNING id::text`, account, day)
		transfer := f.text(`SELECT id::text||' '||COALESCE(gl_journal_id,0) FROM bank_transactions WHERE bank_account_id=$1 AND amount=-70 AND status='CLEARED'`, account)
		require.Contains(t, c.do(http.MethodGet, path, nil, nil).Body.String(), `<option value="`+strings.TrimSuffix(transfer, " 0")+`">`)
	})
}

// TestJournalsOfReconciledTransactionsComeBack runs migration 000172 on data as an
// earlier release left it.
func TestJournalsOfReconciledTransactionsComeBack(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	user := f.user("u", company)
	ledger := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "B"+f.suffix[6:])
	account := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','IDR',$2) RETURNING id`, company, ledger)
	journal := func() int64 {
		return f.id(`INSERT INTO journal_entries(period_id,date,source_module,source_id,memo,posted_by) SELECT id,CURRENT_DATE,'SUITE',gen_random_uuid(),'x',$1 FROM periods WHERE CURRENT_DATE BETWEEN start_date AND end_date LIMIT 1 RETURNING id`, user)
	}
	row := func() string {
		return f.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,CURRENT_DATE,-1,'x','RECONCILED') RETURNING id::text`, account)
	}
	posted, settled, imported := row(), row(), row()
	own, paid := journal(), journal()
	f.exec(`INSERT INTO source_links(module,ref_id,je_id) VALUES('FINANCE.BANKING',$1::uuid,$2)`, posted, own)
	key := "E" + f.suffix
	f.exec(`INSERT INTO payment_settlement_effects(company_id,effect_key,result_id,state,fingerprint,payload) VALUES($1,$2,'R','SETTLED','x','{}')`, company, key)
	f.exec(`INSERT INTO payment_settlement_effect_links(company_id,effect_key,result_id,link_type,entity_type,entity_id) VALUES
		($1,$2,'R','settlement.gl_journal','journal_entry',$3),($1,$2,'R','settlement.bank_transaction','bank_transaction',$4)`, company, key, fmt.Sprint(paid), settled)
	migration, err := os.ReadFile("../../migrations/000172_bank_transaction_journals.up.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = f.pool.Exec(t.Context(), string(migration))
		require.NoError(t, err)
	}
	found := func(id string) string {
		return f.text(`SELECT COALESCE(gl_journal_id,0)::text FROM bank_transactions WHERE id=$1::uuid`, id)
	}
	require.Equal(t, fmt.Sprint(own, " ", paid, " ", 0), found(posted)+" "+found(settled)+" "+found(imported))
}
