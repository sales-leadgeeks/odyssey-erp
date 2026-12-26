//go:build integration

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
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
		_, second := open("Second", "IDR", bca)
		page, _ = open("second", "IDR", bca)
		require.Contains(t, page, "exists already")
		require.Contains(t, move(main, second, "received", "7"), "The currency is the same")
		require.Contains(t, move(main, second, "date", "1999-01-01"), "No accounting period is open", "without a journal as well")
		f.exec(`UPDATE bank_accounts SET is_active=FALSE WHERE id=$1`, second)
		require.Contains(t, move(main, second), "is not active")
		require.Contains(t, c.do(http.MethodGet, fmt.Sprintf("/finance/banking/accounts/%d", second), nil, nil).Body.String(), "nothing can be recorded")
		f.exec(`DELETE FROM bank_accounts WHERE id=$1`, second)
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
		f.exec(`UPDATE fx_daily_rates SET rate=0.001 WHERE quote_currency='USD'`)
		require.Contains(t, withRate("-2.50"), "worth nothing")
		f.exec(`UPDATE fx_daily_rates SET rate=16000.4 WHERE quote_currency='USD'`)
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
	// An earlier release had the reference in another place as well, and did not know every
	// name of the columns.
	f.exec(`UPDATE bank_transactions SET external_reference=reference WHERE bank_account_id=$1 AND reference='R1'`, account)
	f.exec(`UPDATE bank_transactions SET description='Imported bank statement' WHERE bank_account_id=$1 AND description='Later'`, account)
	_, page = upload(c, file)
	require.Contains(t, page, "<strong>0</strong>")
	_, page = upload(c, "date,amount\n"+day+",7.00\n"+day+",\"-100,000.00\"\n")
	require.Contains(t, page, "<strong>0</strong>", "written in another way")
	_, page = upload(c, "date,amount,description,reference\n"+day+",-100000,ATM,N1\n"+day+",-100000,ATM,N2\n"+day+",-100000,ATM,N3\n"+day+",-2500,Another fee,\n")
	require.Contains(t, page, "<strong>2</strong>", "a third withdrawal, and a fee of another kind")

	row := func(description string) string {
		return f.text(`SELECT id::text FROM bank_transactions WHERE bank_account_id=$1 AND description=$2 ORDER BY id LIMIT 1`, account, description)
	}
	state := func(id string) string {
		return f.text(`SELECT status||' '||COALESCE((SELECT STRING_AGG(a.name||' '||TRIM_SCALE(l.debit-l.credit),', ' ORDER BY a.name) FROM journal_lines l JOIN accounts a ON a.id=l.account_id WHERE l.je_id=t.gl_journal_id),'-') FROM bank_transactions t WHERE id=$1::uuid`, id)
	}
	fee := row("Monthly fee")
	book := func(id string, contra int64) string {
		_, page := c.tell("/finance/banking/pending", url.Values{"row": {id}, "contra_account_id": {fmt.Sprint(contra)}, "bank_account_id": {fmt.Sprint(account)}})
		return page
	}
	require.Equal(t, http.StatusNotFound, x.do(http.MethodPost, "/finance/banking/pending", url.Values{"row": {fee}, "contra_account_id": {fmt.Sprint(fees)}}, nil).Code)
	require.Contains(t, book(fee, bank), "Choose an active ledger account")
	require.Equal(t, "PENDING -", state(fee))
	require.Contains(t, book(fee, fees), "Transactions posted")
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

// statementCounter counts what is sent to the database.
type statementCounter struct{ atomic.Int64 }

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.Add(1)
	return ctx
}
func (*statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestReferencesThatRepeat: a payment and its fee have one reference, and some banks write
// the same word for every payment.
func TestReferencesThatRepeat(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	ledger := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "R"+f.suffix[6:])
	id := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','IDR',$2) RETURNING id`, company, ledger)
	service := banking.NewService(f.pool, slog.New(slog.DiscardHandler), nil, nil)
	account, err := service.Account(t.Context(), company, id)
	require.NoError(t, err)
	take := func(name, content string) string {
		entries, err := banking.ParseStatement(name, []byte(content), "IDR")
		require.NoError(t, err)
		got, err := service.ImportStatement(t.Context(), account, entries, name, "")
		require.NoError(t, err)
		return fmt.Sprint(got.Imported, " ", got.Skipped)
	}
	now := time.Now().UTC()
	day := now.Format(time.DateOnly)
	row := func(amount, number, name string) string {
		return "<STMTTRN><DTPOSTED>" + now.Format("20060102") + "<TRNAMT>" + amount + "<FITID>" + number + "<NAME>" + name + "</STMTTRN>"
	}
	// The other format has other words.
	require.Equal(t, "2 0", take("t.csv", "date,amount,description,reference\n"+day+",-1000,Transfer,T1\n"+day+",-6.5,Fee,T1\n"))
	require.Equal(t, "0 2", take("t.ofx", "<OFX>"+row("-1000", "T1", "TRSF OUT")+row("-6.50", "T1", "ADM")+"</OFX>"))
	require.Equal(t, "2 0", take("u.csv", "date,amount,description,reference\n"+day+",-2.5,Fee one,T2\n"+day+",-2.5,Fee two,T2\n"))
	require.Equal(t, "0 2", take("u.ofx", "<OFX>"+row("-2.5", "T2", "ADM")+row("-2.50", "T2", "ADM")+"</OFX>"))
	// A word that every payment has is no reference.
	require.Equal(t, "1 0", take("v.csv", "date,amount,description,reference\n"+day+",51000,Toko A,BIFAST\n"))
	require.Equal(t, "1 1", take("w.csv", "date,amount,description,reference\n"+day+",51000,Toko A,BIFAST\n"+day+",51000,Toko B,BIFAST\n"))
}

// TestAnImportIsUndoneUntilItsRowsAreUsed, and nobody loses a payment to a file that
// numbers its rows badly.
func TestAnImportIsUndoneUntilItsRowsAreUsed(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	user := f.user("cashier", company, "finance.gl.view", "finance.gl.edit")
	f.user("reader", company, "finance.gl.view")
	f.user("away", other, "finance.gl.view", "finance.gl.edit")
	c, r, x := f.signIn("cashier"), f.signIn("reader"), f.signIn("away")
	ledger := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "B"+f.suffix[6:])
	fees := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Fees','EXPENSE') RETURNING id`, "F"+f.suffix[6:])
	id := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','IDR',$2) RETURNING id`, company, ledger)
	statements := &statementCounter{}
	config := f.pool.Config()
	config.ConnConfig.Tracer = statements
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	defer pool.Close()
	service := banking.NewService(pool, slog.New(slog.DiscardHandler), nil, nil)
	account, err := service.Account(t.Context(), company, id)
	require.NoError(t, err)
	take := func(name, content string) string {
		entries, err := banking.ParseStatement(name, []byte(content), "IDR")
		require.NoError(t, err)
		planned, err := service.Known(t.Context(), account, entries)
		require.NoError(t, err)
		got, err := service.ImportStatement(t.Context(), account, entries, name, "")
		require.NoError(t, err)
		seen := 0
		for _, known := range planned {
			if known {
				seen++
			}
		}
		require.Equal(t, seen, got.Skipped, "the page announced what the import did")
		return fmt.Sprint(got.Imported, " ", got.Skipped)
	}
	day := f.text(`SELECT GREATEST(start_date,CURRENT_DATE-1)::text FROM accounting_periods WHERE status='OPEN' AND CURRENT_DATE BETWEEN start_date AND end_date ORDER BY id DESC LIMIT 1`)
	row := func(amount, number, name string) string {
		return "<STMTTRN><DTPOSTED>" + strings.ReplaceAll(day, "-", "") + "<TRNAMT>" + amount + "<FITID>" + number + "<NAME>" + name + "</STMTTRN>"
	}
	require.Equal(t, "2 1", take("a.ofx", "<OFX>"+row("-100", "1", "One")+row("-700", "1", "Two")+row("-700", "1", "Two")+"</OFX>"), "one number for two payments, and one of them twice")
	require.Equal(t, "1 1", take("b.ofx", "<OFX>"+row("-100", "1", "One")+row("-5", "1", "The bank starts again")+"</OFX>"))
	require.Equal(t, "2 0", take("c.csv", "date,amount,fitid\n"+day+",10,F1\n"+day+",20,F2\n"))
	require.Equal(t, "1 2", take("c.ofx", "<OFX>"+row("10", "F1", "x")+row("20", "F2", "y")+row("30", "F3", "z")+"</OFX>"), "the same rows in another format")
	require.Equal(t, "Two,One", f.text(`SELECT STRING_AGG(description,',' ORDER BY created_at DESC) FROM bank_transactions WHERE bank_account_id=$1 AND amount IN (-100,-700)`, id), "in the order of the file")

	// Two payments under a number that says nothing, and a withdrawal that gets its number
	// with a later file, which is then told from the next one.
	require.Equal(t, "2 0", take("d.ofx", "<OFX>"+row("-31", "0", "ATM Sudirman")+row("-31", "0", "Parking")+"</OFX>"))
	require.Equal(t, "1 0", take("d.csv", "date,amount,description\n"+day+",-32,ATM\n"))
	require.Equal(t, "0 1", take("d1.csv", "date,amount,description,reference\n"+day+",-32,ATM,N1\n"))
	require.Equal(t, "1 0", take("d2.csv", "date,amount,description,reference\n"+day+",-32,ATM,N2\n"))
	require.Equal(t, "2 0", take("e.csv", "date,amount,description,reference\n"+day+",-33,Admin fee,-\n"+day+",-33,ATM,-\n"))
	require.Equal(t, "1 1", take("e1.csv", "date,amount,description,reference\n"+day+",-33,Parking,-\n"+day+",-33,Admin fee,-\n"), "with the description first")
	require.Equal(t, "ATM,Admin fee,Parking", f.text(`SELECT STRING_AGG(description,',' ORDER BY description COLLATE "C") FROM bank_transactions WHERE bank_account_id=$1 AND amount=-33`, id))

	path := fmt.Sprintf("/finance/banking/accounts/%d", id)
	run := f.id(`SELECT id FROM statement_import_runs WHERE bank_account_id=$1 AND filename='a.ofx'`, id)
	undo := fmt.Sprintf("/finance/banking/imports/%d/undo", run)
	_, page := c.tell(undo, nil)
	require.Contains(t, page, "came from a bank feed", "nobody imported it")
	f.exec(`UPDATE statement_import_runs SET imported_by=$2 WHERE bank_account_id=$1`, id, user)
	listed := func(run int64) bool {
		return strings.Contains(c.do(http.MethodGet, path, nil, nil).Body.String(), fmt.Sprintf("/finance/banking/imports/%d/undo", run))
	}
	worksheet := func(status string) {
		f.exec(`UPDATE bank_statements SET status=$2::bank_statement_status WHERE id=(SELECT bank_statement_id FROM statement_import_runs WHERE id=$1)`, run, status)
	}
	require.True(t, listed(run))
	worksheet("RECONCILED")
	require.False(t, listed(run), "its worksheet is finished")
	worksheet("DRAFT")
	require.Equal(t, http.StatusForbidden, r.do(http.MethodPost, undo, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, x.do(http.MethodPost, undo, nil, nil).Code)
	rows := []string{f.text(`SELECT id::text FROM bank_transactions WHERE import_run_id=$1 ORDER BY amount LIMIT 1`, run), f.text(`SELECT id::text FROM bank_transactions WHERE import_run_id=$1 ORDER BY amount DESC LIMIT 1`, run)}
	post := func(more ...string) string {
		_, page := c.tell("/finance/banking/pending", url.Values{"row": append(more, rows...), "contra_account_id": {fmt.Sprint(fees)}, "bank_account_id": {fmt.Sprint(id)}})
		return page
	}
	require.Contains(t, post(uuid.NewString()), "is not waiting", "all or none")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM journal_lines WHERE account_id=$1`, fees))

	// Undone and posted at once, one of them wins.
	var wg sync.WaitGroup
	wg.Go(func() { post() })
	wg.Go(func() { c.do(http.MethodPost, undo, nil, nil) })
	wg.Wait()
	left, posted := f.id(`SELECT COUNT(*) FROM bank_transactions WHERE import_run_id=$1`, run), f.id(`SELECT COUNT(*) FROM journal_lines WHERE account_id=$1`, fees)
	require.Equal(t, left, posted, "a journal for every row that is left")
	require.Contains(t, []int64{0, 2}, left)
	for range 4 {
		c.do(http.MethodGet, "/profile", nil, nil)
	}
	if left == 0 {
		require.Zero(t, f.id(`SELECT COUNT(*) FROM bank_statements s JOIN statement_import_runs r ON r.bank_statement_id=s.id WHERE r.id=$1`, run))
	}
	next := f.id(`SELECT id FROM statement_import_runs WHERE bank_account_id=$1 AND filename='c.csv'`, id)
	worksheets := func() int64 { return f.id(`SELECT COUNT(*) FROM bank_statements WHERE bank_account_id=$1`, id) }
	before := worksheets()
	_, page = c.tell(fmt.Sprintf("/finance/banking/imports/%d/undo", next), nil)
	require.Contains(t, page, "Import undone")
	c.do(http.MethodPost, fmt.Sprintf("/finance/banking/imports/%d/undo", next), nil, nil) // the audit counts it once
	c.do(http.MethodGet, "/profile", nil, nil)                                             // shows its message
	require.Equal(t, before-1, worksheets())
	require.Equal(t, "2 0", take("c.csv", "date,amount,fitid\n"+day+",10,F1\n"+day+",20,F2\n"), "it can be taken in again")
	last := f.id(`SELECT MAX(id) FROM statement_import_runs WHERE bank_account_id=$1`, id)
	f.exec(`UPDATE statement_import_runs SET imported_by=$2 WHERE id=$1`, last, user)
	_, _ = c.tell("/finance/banking/transactions/"+f.text(`SELECT id::text FROM bank_transactions WHERE import_run_id=$1 LIMIT 1`, last)+"/reconcile", nil)
	_, page = c.tell(fmt.Sprintf("/finance/banking/imports/%d/undo", last), nil)
	require.Contains(t, page, "This import cannot be undone")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='bank_statement.import_undone' AND actor_id=$1 AND meta->>'filename'='c.csv'`, user))

	// Every row of a large file at once, and none of them again.
	var large strings.Builder
	large.WriteString("date,amount,description\n")
	for i := range 60000 {
		fmt.Fprintf(&large, "%s,%d.25,Payment of customer number %d\n", day, i+1, i%997)
	}
	ran := statements.Load()
	require.Equal(t, "60000 0", take("large.csv", large.String()))
	require.Equal(t, "0 60000", take("large.csv", large.String()))
	require.Less(t, statements.Load()-ran, int64(40), "not a statement for every row")
	require.Equal(t, "30000 0", take("equal.csv", "date,amount,description\n"+strings.Repeat(day+",1.11,Toll\n", 30000)))
	require.Equal(t, "1 30000", take("equal.csv", "date,amount,description\n"+strings.Repeat(day+",1.11,Toll\n", 30001)))
}

// TestAFeedBringsEveryPaymentOnce, through the lease and the import that the worker uses.
func TestAFeedBringsEveryPaymentOnce(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	ledger := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, "B"+f.suffix[6:])
	account := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','IDR',$2) RETURNING id`, company, ledger)
	connection := f.id(`INSERT INTO bank_connections(company_id,provider_id,connection_ref) VALUES($1,'suite',$2) RETURNING id`, company, f.suffix)
	f.exec(`INSERT INTO bank_connection_accounts(connection_id,bank_account_id,external_account_id,cursor,starts_on) VALUES($1,$2,'X','',CURRENT_DATE)`, connection, account)
	feed := &feedOfSuite{payments: []string{"P1 -100", "P2 -100", "P2 -100"}, description: "ATM"}
	service := bankfeeds.NewServiceWithProviderRouter(bankfeeds.NewPGRepository(f.pool), banking.NewService(f.pool, slog.New(slog.DiscardHandler), nil, nil), bankfeeds.NewProviderRouter(map[string]bankfeeds.FeedPort{"suite": feed}))
	rows := func() string {
		return f.text(`SELECT COALESCE(STRING_AGG(external_reference||' '||TRIM_SCALE(amount),',' ORDER BY external_reference),'') FROM bank_transactions WHERE bank_account_id=$1`, account)
	}
	require.NoError(t, service.SyncConnection(t.Context(), company, connection))
	require.Equal(t, "P1 -100,P2 -100", rows())
	feed.payments = append(feed.payments, "P3 7")
	var wg sync.WaitGroup
	for range 3 { // whoever does not get the lease leaves it to the other
		wg.Go(func() { _ = service.SyncConnection(t.Context(), company, connection) })
	}
	wg.Wait()
	require.Equal(t, "P1 -100,P2 -100,P3 7", rows())
	// A task that an earlier release has queued names the connection only.
	feed.payments = append(feed.payments, "P4 8")
	require.NoError(t, jobs.NewBankFeedsProcessor(service, nil).ProcessSyncTask(t.Context(), asynq.NewTask(jobs.TypeBankFeedsSync, fmt.Appendf(nil, `{"connection_id":%d}`, connection))))
	require.Equal(t, "P1 -100,P2 -100,P3 7,P4 8", rows())
	// A provider without numbers: its second withdrawal of the day is not the first one.
	at := time.Now().UTC().Truncate(24 * time.Hour)
	bare := banking.NewService(f.pool, slog.New(slog.DiscardHandler), nil, nil)
	target, err := bare.Account(t.Context(), company, account)
	require.NoError(t, err)
	amount := automation.ExactAmount{Amount: money.Must("-50", 2), Currency: "IDR"}
	// The first one came with a file already.
	_, err = bare.ImportStatement(t.Context(), target, []banking.NormalizedStatementEntry{{Date: at, Amount: amount, Description: "ATM"}}, "july.csv", "")
	require.NoError(t, err)
	for i, test := range []struct {
		print string
		known int
	}{{"F1", 1}, {"F2", 0}, {"F1", 1}, {"F2", 1}} {
		got, err := bare.ImportStatement(t.Context(), target, []banking.NormalizedStatementEntry{{Date: at, Amount: amount, Description: "ATM", Fingerprint: test.print}}, fmt.Sprint("feed_sync_run_", i), "")
		require.NoError(t, err)
		require.Equal(t, test.known, got.Skipped, "%d %s", i, test.print)
	}
	run := f.id(`SELECT id FROM statement_import_runs WHERE bank_account_id=$1 AND filename='july.csv'`, account)
	user := f.user("importer", company)
	f.exec(`UPDATE statement_import_runs SET imported_by=$2 WHERE id=$1`, run, user)
	_, err = bare.UndoImport(t.Context(), banking.Actor{UserID: user, CompanyID: company}, run)
	require.ErrorIs(t, err, banking.ErrImportUsed, "the feed does not send the payment again")
	// A provider with numbers sends a payment of the file more than once.
	numbered := []banking.NormalizedStatementEntry{{Date: at, Amount: automation.ExactAmount{Amount: money.Must("-61", 2), Currency: "IDR"}, Description: "Rent"}}
	_, err = bare.ImportStatement(t.Context(), target, numbered, "august.csv", "")
	require.NoError(t, err)
	numbered[0].External, numbered[0].Fingerprint = "X1", "X1"
	for i := range 2 {
		got, err := bare.ImportStatement(t.Context(), target, numbered, fmt.Sprint("feed_sync_run_9", i), "")
		require.NoError(t, err)
		require.Equal(t, 1, got.Skipped)
	}
}

// feedOfSuite is a provider that sends all its payments every time.
type feedOfSuite struct {
	payments    []string
	description string
}

func (*feedOfSuite) ValidateConnection(context.Context, automation.ConnectionRef) error { return nil }
func (f *feedOfSuite) Transactions(_ context.Context, request bankfeeds.SyncRequest) (bankfeeds.TransactionPage, error) {
	var page bankfeeds.TransactionPage
	for _, payment := range f.payments {
		number, amount, _ := strings.Cut(payment, " ")
		exact, err := money.Parse(amount, 2)
		if err != nil {
			return page, err
		}
		page.Transactions = append(page.Transactions, bankfeeds.Transaction{
			Reference: automation.ExternalReference{Connection: request.Connection, ObjectType: "transaction", ObjectID: number},
			Account:   request.Account, Amount: automation.ExactAmount{Amount: exact, Currency: "IDR"}, BookedAt: time.Now(), Description: f.description, ProviderStatus: "BOOKED",
		})
	}
	return page, nil
}

// TestRowsOfSeveralMonthsArePostedAtOnce by two people, in different accounts: posting
// locks the periods, and both take them in one order.
func TestRowsOfSeveralMonthsArePostedAtOnce(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	user := f.user("cashier", company, "finance.gl.view", "finance.gl.edit")
	fees := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Fees','EXPENSE') RETURNING id`, "F"+f.suffix[6:])
	for month := 1; month <= 6; month++ {
		f.period(company, 2094, month)
	}
	service := banking.NewService(f.pool, slog.New(slog.DiscardHandler), journals.NewService(journals.NewRepository(f.pool), shared.NewAuditLogger(f.pool), nil), nil)
	var accounts [2]int64
	for i := range accounts {
		ledger := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,'Bank','ASSET') RETURNING id`, fmt.Sprint("B", i, f.suffix[6:]))
		accounts[i] = f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,$2,'1','IDR',$3) RETURNING id`, company, fmt.Sprint("N", i), ledger)
	}
	for range 6 {
		var wg sync.WaitGroup
		var failed [2]error
		for i, account := range accounts {
			var rows []uuid.UUID
			for month := 1; month <= 6; month++ {
				id := uuid.New()
				f.exec(`INSERT INTO bank_transactions(id,bank_account_id,date,amount,description,status) VALUES($1,$2,MAKE_DATE(2094,$3,5),-1,'x','PENDING')`, id, account, month)
				rows = append(rows, id)
			}
			wg.Go(func() {
				failed[i] = service.Book(t.Context(), banking.Actor{UserID: user, CompanyID: company}, account, rows, fees)
			})
		}
		wg.Wait()
		require.NoError(t, errors.Join(failed[:]...))
	}
	require.EqualValues(t, 72, f.id(`SELECT COUNT(*) FROM journal_lines WHERE account_id=$1`, fees))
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
		// Reconciled before the statement came, it can still be matched.
		_, _ = c.tell("/finance/banking/transactions/"+own+"/reconcile", nil)
		for _, wrong := range []string{less, elsewhere, row, uuid.NewString()} {
			_, page = match(wrong)
			require.Contains(t, page, "Choose a transaction that was recorded in this account with the same amount")
			require.Equal(t, "PENDING RECONCILED CLEARED", state())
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

		// Taking it back parts them again, from either side; what was reconciled alone comes back too.
		undo := func(id string) (int, string) {
			return c.tell("/finance/banking/transactions/"+id+"/unreconcile", nil)
		}
		_, page = undo(row)
		require.Contains(t, page, "The reconciliation was taken back")
		require.Equal(t, "PENDING CLEARED CLEARED", state(), "as it was before anybody reconciled it")
		_, page = undo(row)
		require.Contains(t, page, "is not reconciled")
		_, _ = match(own)
		require.Equal(t, "MATCHED RECONCILED CLEARED", state())
		f.exec(`UPDATE bank_transactions SET reconciled_from=NULL WHERE id=$1::uuid`, own) // by an earlier release
		_, _ = undo(own)
		require.Equal(t, "PENDING CLEARED CLEARED", state())
		_, page = c.tell("/finance/banking/transactions/"+row+"/reconcile", nil)
		require.Contains(t, page, "A transaction of the same amount is recorded in this account")
		require.Equal(t, "PENDING CLEARED CLEARED", state(), "both would count")
		f.exec(`UPDATE bank_transactions SET amount=-251 WHERE id=$1::uuid`, own)
		_, _ = c.tell("/finance/banking/transactions/"+row+"/reconcile", nil)
		f.exec(`UPDATE bank_transactions SET amount=-250 WHERE id=$1::uuid`, own)
		require.Equal(t, "RECONCILED CLEARED CLEARED", state(), "in the ledger through another document")
		_, _ = undo(row)
		require.Equal(t, "PENDING CLEARED CLEARED", state(), "it waits again")
		other, _, _ := f.company("B")
		_, stranger := f.everything("stranger", other)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, "/finance/banking/transactions/"+row+"/unreconcile", nil, nil).Code)
		_, _ = match(own)
		require.Equal(t, "MATCHED RECONCILED CLEARED", state())

		// The bank reports a second payment of the same amount: the entry is taken.
		twin := f.text(`INSERT INTO bank_transactions(bank_account_id,date,amount,description,status) VALUES($1,$2,-250,'BY BANK 2','PENDING') RETURNING id::text`, account, day)
		require.NotContains(t, c.do(http.MethodGet, path, nil, nil).Body.String(), `<option value="`+own+`">`)
		row = twin
		_, page = match(own)
		require.Contains(t, page, "Choose a transaction that was recorded")
		f.exec(`DELETE FROM bank_transactions WHERE id=$1::uuid`, twin)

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
	_, repairs, found := strings.Cut(string(migration), "\nUPDATE ")
	require.True(t, found)
	repairs, _, found = strings.Cut(repairs, "\n\nCREATE INDEX")
	require.True(t, found)
	for range 2 { // they may be repeated, the schema is there already
		_, err = f.pool.Exec(t.Context(), "UPDATE "+repairs)
		require.NoError(t, err)
	}
	journalOf := func(id string) string {
		return f.text(`SELECT COALESCE(gl_journal_id,0)::text FROM bank_transactions WHERE id=$1::uuid`, id)
	}
	require.Equal(t, fmt.Sprint(own, " ", paid, " ", 0), journalOf(posted)+" "+journalOf(settled)+" "+journalOf(imported))
}
