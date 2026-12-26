//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
)

func TestAccountsOfAutomaticPostingsCanBeChosen(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	const page = "/accounting/account-mappings"
	admin := f.user("admin", company, "finance.gl.view", "finance.gl.edit", "org.edit")
	f.user("accountant", company, "finance.gl.view", "finance.gl.edit")
	account := func(code, kind string, owner any) string {
		return fmt.Sprint(f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,$2::account_type,$3) RETURNING id`, code+f.suffix[8:], kind, owner))
	}
	bank, private, sales := account("BANK", "ASSET", nil), account("OWN", "ASSET", company), account("SALES", "REVENUE", nil)
	// Other tests of this database post through them.
	kept := "kept" + f.suffix[8:]
	f.exec(`CREATE TABLE ` + kept + ` AS SELECT module,key,account_id FROM account_mappings`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.Background(), `DELETE FROM account_mappings; INSERT INTO account_mappings(module,key,account_id) SELECT * FROM `+kept+`; DROP TABLE `+kept)
		require.NoError(t, err)
	})
	f.exec(`DELETE FROM account_mappings WHERE key='ar.payment.cash'`)
	mapped := func() string {
		return f.text(`SELECT COALESCE((SELECT account_id::text FROM account_mappings WHERE module='AR' AND key='ar.payment.cash'),'')`)
	}
	form := func(id string) url.Values { return url.Values{"AR:ar.payment.cash": {id}, "AR:ar.invoice.ar": {""}} }
	receivable := f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.ar'`)

	c := f.signIn("accountant")
	body := c.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, body, "AR:ar.payment.cash-missing")
	require.NotContains(t, body, "OWN"+f.suffix[8:], "all companies post through it")
	require.Equal(t, http.StatusForbidden, c.do(http.MethodPost, page, form(bank), nil).Code)
	require.Empty(t, mapped())

	c = f.signIn("admin")
	for _, wrong := range []string{private, sales, "999999999"} {
		w := c.do(http.MethodPost, page, form(wrong), nil)
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), "cannot receive this posting")
		require.Empty(t, mapped())
	}
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, form(bank), nil).Code)
	require.Equal(t, bank, mapped())
	require.Equal(t, receivable, f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.ar'`), "left empty, it stays")
	c.do(http.MethodPost, page, form(bank), nil)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='account_mapping' AND entity_id='AR:ar.payment.cash' AND actor_id=$1 AND meta->>'to'=$2`, admin, bank), "saving the same again changes nothing")
	require.NotContains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "AR:ar.payment.cash-missing")

	// Two have the page open. The second changes something else, and does not
	// take back what the first has saved; on the same account it is told.
	till := account("TILL", "ASSET", nil)
	opened := func(cash, revenue string) url.Values {
		return url.Values{"opened:AR:ar.payment.cash": {bank}, "AR:ar.payment.cash": {cash}, "opened:AR:ar.invoice.revenue": {f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.revenue'`)}, "AR:ar.invoice.revenue": {revenue}}
	}
	second := opened(bank, sales)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, opened(till, ""), nil).Code)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, second, nil).Code)
	require.Equal(t, till, mapped())
	require.Equal(t, sales, f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.revenue'`))
	sales2 := account("SALES2", "REVENUE", nil)
	w := c.do(http.MethodPost, page, opened(account("SAFE", "ASSET", nil), sales2), nil)
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "changed the marked account")
	require.Contains(t, w.Body.String(), "Changed by somebody else")
	require.Contains(t, w.Body.String(), `<option value="`+sales2+`" selected>`, "the other choice is still on the page")
	require.Equal(t, till, mapped())
	require.Equal(t, sales, f.text(`SELECT account_id::text FROM account_mappings WHERE key='ar.invoice.revenue'`))

	// An account that is not active any more takes no postings.
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1::bigint`, till)
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "AR:ar.payment.cash-missing")
	_, err := mappings.NewRepository(f.pool).Get(context.Background(), company, "AR", "ar.payment.cash")
	require.ErrorIs(t, err, accountingshared.ErrMappingNotFound)
}

// TestACompanyPostsToItsOwnAccounts: what it chooses for itself takes the place of what holds for all, and nobody else
// notices. Without a choice, or after taking it back, the account of all companies is used.
func TestACompanyPostsToItsOwnAccounts(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	first, customer, _ := f.company("A")
	second, theirs, _ := f.company("B")
	const page = "/accounting/account-mappings?own=1"
	accountant := f.user("accountant", first, "finance.gl.view", "finance.gl.edit", "finance.ar.view", "finance.ar.post", "finance.ar.edit")
	f.user("reader", first, "finance.gl.view")
	account := func(code, kind string, owner any) int64 {
		return f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,$1,$2::account_type,$3) RETURNING id`, code+f.suffix[8:], kind, owner)
	}
	general, sales := account("GEN", "ASSET", nil), account("SAL", "REVENUE", nil)
	mine, foreign := account("MINE", "ASSET", first), account("FOREIGN", "ASSET", second)
	kept := "keep" + f.suffix[8:]
	f.exec(`CREATE TABLE ` + kept + ` AS SELECT * FROM account_mappings`)
	t.Cleanup(func() {
		_, err := f.pool.Exec(context.Background(), `DELETE FROM account_mappings; INSERT INTO account_mappings SELECT * FROM `+kept+`; DROP TABLE `+kept)
		require.NoError(t, err)
	})
	f.exec(`DELETE FROM account_mappings WHERE key IN ('ar.invoice.ar','ar.invoice.revenue')`)
	f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES('AR','ar.invoice.ar',$1),('AR','ar.invoice.revenue',$2)`, general, sales)
	used := func(company, customer int64) string {
		t.Helper()
		id := f.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES('M-'||nextval('ar_invoices_id_seq')||$1,$2,'IDR',100,100,'POSTED',NOW(),NOW()) RETURNING id`, f.suffix, customer)
		hooks := integration.NewHooks(journals.NewService(journals.NewRepository(f.pool), nil, nil), periods.NewRepository(f.pool), mappings.NewRepository(f.pool))
		now := time.Now()
		if err := pgx.BeginFunc(t.Context(), f.pool, func(tx pgx.Tx) error {
			return hooks.CreateARPostingJournalTx(t.Context(), tx, &ar.ARInvoice{ID: id, Number: "M", Total: 100, Currency: "IDR", PostedAt: &now, PostedBy: &accountant})
		}); err != nil {
			return err.Error()
		}
		return f.text(`SELECT a.name||' '||e.company_id FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id JOIN accounts a ON a.id=l.account_id WHERE l.debit>0 AND e.company_id=$1 ORDER BY e.id DESC LIMIT 1`, company)
	}
	name := func(code string, company int64) string { return fmt.Sprint(code, f.suffix[8:], " ", company) }
	require.Equal(t, name("GEN", first), used(first, customer))

	c := f.signIn("accountant")
	form := func(opened, id int64) url.Values {
		value := ""
		if id != 0 {
			value = fmt.Sprint(id)
		}
		return url.Values{"own": {"1"}, "opened:AR:ar.invoice.ar": {fmt.Sprint(opened)}, "AR:ar.invoice.ar": {value}}
	}
	body := c.do(http.MethodGet, page, nil, nil).Body.String()
	require.Contains(t, body, "= GEN"+f.suffix[8:])
	require.Contains(t, body, "MINE"+f.suffix[8:])
	require.NotContains(t, body, "FOREIGN"+f.suffix[8:])
	require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, page, form(0, foreign), nil).Code)
	require.Equal(t, http.StatusForbidden, f.signIn("reader").do(http.MethodPost, page, form(0, mine), nil).Code)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, form(0, mine), nil).Code)
	require.Equal(t, name("MINE", first), used(first, customer))
	require.Equal(t, name("GEN", second), used(second, theirs), "nobody else")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='account_mapping' AND entity_id='AR:ar.invoice.ar' AND company_id=$1 AND actor_id=$2`, first, accountant))
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), fmt.Sprintf(`<option value="%d" selected>`, mine))

	// Its own account is switched off: the books of the others are not used in silence.
	f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, mine)
	require.Contains(t, used(first, customer), "mapping not found")
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), `AR:ar.invoice.ar-missing`)
	require.Equal(t, http.StatusConflict, c.do(http.MethodPost, page, form(general, 0), nil).Code, "somebody else has changed it")
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, form(mine, 0), nil).Code)
	require.Equal(t, name("GEN", first), used(first, customer))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM account_mappings WHERE company_id=$1`, first))
}

// TestARateCanBeEntered: a document in a foreign currency waits for one.
func TestARateCanBeEntered(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.11-finance")
	company, _, _ := f.company("A")
	const page = "/accounting/exchange-rates"
	admin := f.user("admin", company, "finance.gl.view", "finance.fx.override", "org.edit")
	f.user("accountant", company, "finance.gl.view", "finance.gl.edit")
	f.exec(`DELETE FROM fx_daily_rates`)
	today := time.Now().Format("2006-01-02")
	form := func(quote, day, rate, reason string) url.Values {
		return url.Values{"base": {"IDR"}, "quote": {quote}, "date": {day}, "rate": {rate}, "reason": {reason}}
	}
	c := f.signIn("accountant")
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "No rates yet")
	require.Equal(t, http.StatusForbidden, c.do(http.MethodPost, page, form("USD", today, "16300.5", "BI"), nil).Code)

	c = f.signIn("admin")
	for name, wrong := range map[string]url.Values{
		"three-letter code":    form("DOLLAR", today, "1", "x"),
		"another currency":     form("IDR", today, "1", "x"),
		"rate is too large":    form("USD", today, "99999999999999", "x"),
		"from 2000 up to":      form("USD", "1900-01-01", "1", "x"),
		"another currency,":    {"base": {"XXX"}, "quote": {"USD"}, "date": {today}, "rate": {"1"}, "reason": {"x"}},
		"date from 2000":       form("USD", time.Now().AddDate(0, 0, 2).Format("2006-01-02"), "1", "x"),
		"more than zero":       form("USD", today, "0", "x"),
		"plain number":         form("USD", today, "NaN", "x"),
		"reason for this rate": form("USD", today, "1", " "),
	} {
		w := c.do(http.MethodPost, page, wrong, nil)
		require.Equal(t, http.StatusBadRequest, w.Code, name)
		require.Contains(t, w.Body.String(), name)
	}
	require.Zero(t, f.id(`SELECT COUNT(*) FROM fx_daily_rates`))

	f.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE,16000,'EXCHANGERATE_API',NOW()+INTERVAL '1 minute')`)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, form("usd", today, "16300.5", "BI"), nil).Code)
	require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, page, form("USD", today, "16310", "BI, corrected"), nil).Code)
	require.Contains(t, c.do(http.MethodGet, page, nil, nil).Body.String(), "16310 IDR")
	quote, err := fx.Resolver{Repo: fx.NewRepository(f.pool)}.Resolve(t.Context(), "IDR", "USD", time.Now())
	require.NoError(t, err)
	require.Equal(t, "16310.0000000000", quote.Rate.String(), "it goes before the one that was fetched")
	require.Equal(t, "- 16300.5000000000, 16300.5000000000 16310.0000000000", f.text(`SELECT STRING_AGG(COALESCE(meta->>'from','-')||' '||(meta->>'to'), ', ' ORDER BY id) FROM audit_logs WHERE entity='fx_rate' AND actor_id=$1`, admin))
}
