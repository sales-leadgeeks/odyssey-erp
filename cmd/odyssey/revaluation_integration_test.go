//go:build integration

package main

import (
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestForeignCurrencyIsRevalued: at the end of a month what is open in foreign currencies is worth what its rate says,
// and on the next day the books go on as before.
func TestForeignCurrencyIsRevalued(t *testing.T) {
	const page = "/accounting/revaluations"
	m := newMoneyAround(t, "ar", "USD")
	month := m.id(`SELECT p.id FROM periods p WHERE p.end_date<CURRENT_DATE AND p.id=ledger_period_of($1,p.end_date) AND ledger_period_status(p.id,ARRAY[$1::bigint])='OPEN' ORDER BY p.end_date DESC LIMIT 1`, m.company)
	end, err := time.Parse(time.DateOnly, m.text(`SELECT end_date::text FROM periods WHERE id=$1`, month))
	require.NoError(t, err)
	for key, kind := range map[string]string{"gain": "REVENUE", "loss": "EXPENSE"} {
		m.mapping("FX", "fx.revaluation."+key, m.id(`INSERT INTO accounts(code,name,type) VALUES($1::text||$2,'Suite',$3) RETURNING id`, key, m.suffix[8:], kind))
	}
	of := func(key string) int64 {
		return m.id(`SELECT account_id FROM account_mappings WHERE module='FX' AND key='fx.revaluation.'||$1::text`, key)
	}
	gains, losses := of("gain"), of("loss")

	// In the middle of the month: a customer owes 100 at 10,000 and paid 20 too much for another invoice at 11,000; a
	// supplier is owed 50 at 10,000. What is in rupiah, came later or was settled does not count.
	middle := end.AddDate(0, 0, -10).Format(time.DateOnly)
	then := func(table string, id int64) {
		column := map[bool]string{true: "paid_at", false: "posted_at"}[table == "ar_payments"]
		m.exec(`UPDATE `+table+` SET `+column+`=$2::date WHERE id=$1`, id, middle)
	}
	m.rated(10000)
	owed := m.post("100", 0)
	then("ar_invoices", owed)
	m.rated(11000)
	settled := m.post("10", 0)
	then("ar_invoices", settled)
	money := m.paid(settled, "30", "10")
	then("ar_payments", money)
	later := m.post("77", 0)
	m.rated(10000)
	m.side = "ap"
	bill := m.post("50", 0)
	then("ap_invoices", bill)
	m.currency = "IDR"
	then("ap_invoices", m.post("999", 0))
	m.side, m.currency = "ar", "USD"

	show := func(who *sweepClient, path string) (int, string) {
		w := who.do(http.MethodGet, path, nil, nil)
		return w.Code, w.Body.String()
	}
	preview := fmt.Sprintf("%s?month=%d", page, month)
	form := url.Values{"period_id": {fmt.Sprint(month)}}
	code, body := show(m.clerk, preview)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, body, "There is no exchange rate for this currency yet")
	require.Equal(t, http.StatusBadRequest, m.clerk.do(http.MethodPost, page, form, nil).Code)
	rate := func(value int) {
		m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD' AND rate_date=$1::date`, end.Format(time.DateOnly))
		m.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',$1::date,$2,'MANUAL',NOW())`, end.Format(time.DateOnly), value)
	}
	rate(12000)
	defer m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	code, body = show(m.clerk, preview)
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, "IDR 200.000,00") // 100 x 2,000 more to get
	require.Contains(t, body, "IDR 120.000,00") // 50 x 2,000 and 20 x 1,000 more to give
	require.NotContains(t, body, m.text(`SELECT number FROM ar_invoices WHERE id=$1`, later))
	require.NotContains(t, body, m.text(`SELECT number FROM ar_invoices WHERE id=$1`, settled)+"<")

	old := m.post("5", 0)
	then("ar_invoices", old)
	m.exec(`UPDATE ar_invoices SET fx_rate=1,fx_rate_source='INTERNAL' WHERE id=$1`, old)
	_, body = show(m.clerk, preview)
	require.Contains(t, body, "an earlier release did not record its rate")
	require.Contains(t, body, m.text(`SELECT number FROM ar_invoices WHERE id=$1`, old))
	require.Contains(t, body, "IDR 200.000,00", "it is left out")
	m.exec(`UPDATE ar_invoices SET status='VOID',voided_at=posted_at WHERE id=$1`, old)

	// Whoever may only look does not post, and another company sees nothing of it.
	m.httpSuite.user("reader", m.company, "finance.gl.view")
	reader := m.signIn("reader")
	code, body = show(reader, preview)
	require.Equal(t, http.StatusOK, code)
	require.NotContains(t, body, `name="period_id"`)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, page, form, nil).Code)
	require.Equal(t, 1, m.atOnce("clerk", page, form), "a double click posts once")

	run := m.id(`SELECT id FROM fx_revaluation_runs WHERE company_id=$1`, m.company)
	books := func(day time.Time) string {
		return m.text(`SELECT COALESCE(string_agg(x.name||' '||x.amount,', ' ORDER BY x.name),'') FROM (SELECT CASE l.account_id WHEN $3 THEN 'AR' WHEN $4 THEN 'AP' WHEN $5 THEN 'gain' WHEN $6 THEN 'loss' END AS name,SUM(l.debit-l.credit)::bigint AS amount
			FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND e.source_module LIKE 'FX.REVALUATION%' AND e.date<=$2::date GROUP BY l.account_id HAVING SUM(l.debit-l.credit)<>0) x`, m.company, day.Format(time.DateOnly), m.ledger["AR"], m.ledger["AP"], gains, losses)
	}
	require.Equal(t, "AP -100000, AR 180000, gain -200000, loss 120000", books(end))
	require.Empty(t, books(end.AddDate(0, 0, 1)), "and gone on the next day")
	require.Empty(t, books(end.AddDate(0, 0, -1)))
	at := fmt.Sprintf("%s/%d", page, run)
	code, body = show(m.clerk, at)
	require.Equal(t, http.StatusOK, code)
	require.Contains(t, body, m.text(`SELECT number FROM ar_payments WHERE id=$1`, money))
	require.NotContains(t, body, "have changed since")
	require.Contains(t, m.clerk.do(http.MethodPost, page, form, nil).Body.String(), "This month has been revalued")
	other, _, _ := m.httpSuite.company("B")
	_, stranger := m.everything("stranger", other)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, at, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, at+"/undo", url.Values{"reason": {"x"}}, nil).Code)
	require.Contains(t, stranger.do(http.MethodPost, page, form, nil).Body.String(), "Nothing was open in a foreign currency")

	// A better rate comes in: undo it and post again. Not once the month is closed.
	rate(13000)
	_, body = show(m.clerk, at)
	require.Contains(t, body, "have changed since")
	require.Contains(t, m.clerk.do(http.MethodPost, at+"/undo", url.Values{"reason": {" "}}, nil).Body.String(), "Give a reason")
	m.exec(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$1,code,start_date,end_date,'SOFT_CLOSED' FROM periods WHERE id=$2`, m.company, month)
	require.Contains(t, m.clerk.do(http.MethodPost, at+"/undo", url.Values{"reason": {"rate"}}, nil).Body.String(), "have to exist and be open")
	require.Contains(t, m.clerk.do(http.MethodGet, at, nil, nil).Body.String(), "Reason for undoing it")
	m.exec(`UPDATE accounting_periods SET status='OPEN' WHERE company_id=$1 AND period_id=$2`, m.company, month)
	m.clerk.do(http.MethodPost, at+"/undo", url.Values{"reason": {"a better rate"}}, nil)
	require.Empty(t, books(end))
	_, body = show(m.clerk, at)
	require.Contains(t, body, "a better rate")
	require.NotContains(t, body, `name="reason"`)
	require.Contains(t, m.clerk.do(http.MethodPost, at+"/undo", url.Values{"reason": {"x"}}, nil).Body.String(), "has been undone")
	require.Equal(t, http.StatusSeeOther, m.clerk.do(http.MethodPost, page, form, nil).Code)
	require.Equal(t, "AP -150000, AR 260000, gain -300000, loss 190000", books(end))
	require.Empty(t, books(end.AddDate(0, 0, 1)))
	require.Equal(t, "post 2, undo 1", m.text(`SELECT string_agg(action||' '||n,', ' ORDER BY action) FROM (SELECT action,COUNT(*) AS n FROM audit_logs WHERE entity='fx_revaluation' AND entity_id IN (SELECT id::text FROM fx_revaluation_runs WHERE company_id=$1) GROUP BY action) x`, m.company))

	// The month of today is not over.
	now := m.id(`SELECT ledger_period_of($1,CURRENT_DATE)`, m.company)
	if m.text(`SELECT (end_date>CURRENT_DATE)::text FROM periods WHERE id=$1`, now) == "true" {
		require.Contains(t, m.clerk.do(http.MethodPost, page, url.Values{"period_id": {fmt.Sprint(now)}}, nil).Body.String(), "the month is not over")
	}
}

// lastMonth is the last one that is over, with its last day.
func (m *moneyAround) lastMonth() (int64, time.Time) {
	id := m.id(`SELECT p.id FROM periods p WHERE p.end_date<CURRENT_DATE AND p.id=ledger_period_of($1,p.end_date) AND ledger_period_status(p.id,ARRAY[$1::bigint])='OPEN' ORDER BY p.end_date DESC LIMIT 1`, m.company)
	end, err := time.Parse(time.DateOnly, m.text(`SELECT end_date::text FROM periods WHERE id=$1`, id))
	require.NoError(m.t, err)
	return id, end
}

// revaluedOn makes sure that gains and losses have accounts.
func (m *moneyAround) revaluedOn() {
	for key, kind := range map[string]string{"gain": "REVENUE", "loss": "EXPENSE"} {
		m.mapping("FX", "fx.revaluation."+key, m.id(`INSERT INTO accounts(code,name,type) VALUES($1::text||$2,'Suite',$3) RETURNING id`, key, m.suffix[8:], kind))
	}
}

// dated gives an invoice of today, and its journal, another day.
func (m *moneyAround) dated(id int64, day time.Time) {
	m.exec(`UPDATE `+m.side+`_invoices SET posted_at=$2::date+INTERVAL '10 hours' WHERE id=$1`, id, day.Format(time.DateOnly))
	m.exec(`UPDATE journal_entries SET date=$2::date,period_id=ledger_period_of($1,$2::date) WHERE id=(SELECT MAX(id) FROM journal_entries WHERE company_id=$1 AND source_module LIKE '%INVOICE')`, m.company, day.Format(time.DateOnly))
}

// TestACentOfWhatIsSettled: two payments of a month add up to an invoice, but the first is reversed in the next month before
// the second is written down. So nobody takes the cent that rounding has left, and at the end of the month nothing is open,
// while the ledger carries it.
func TestACentOfWhatIsSettled(t *testing.T) {
	for side, booked := range map[string]string{"ar": "-0.01", "ap": "0.01"} {
		t.Run(side, func(t *testing.T) {
			m := newMoneyAround(t, side, "USD")
			m.revaluedOn()
			month, end := m.lastMonth()
			next := end.AddDate(0, 0, 1)
			defer m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
			m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
			m.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) SELECT 'IDR','USD',CURRENT_DATE-n,15000.37,'MANUAL',NOW() FROM generate_series(0,70) n`)
			control := func(day time.Time) string {
				return m.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::numeric(18,2)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id=$2 AND e.date<=$3::date`, m.company, m.ledger[strings.ToUpper(side)], day.Format(time.DateOnly))
			}
			pay := func(invoice int64, amount string) int64 {
				before := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + side + `_payments`)
				m.does("/finance/"+side+"/payments", url.Values{"supplier_id": {fmt.Sprint(m.supplier)}, "amount": {amount}, "paid_at": {end.Format(time.DateOnly)}, "method": {"TRANSFER"}, side + "_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {amount}, "currency": {"USD"}})
				id := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + side + `_payments`)
				require.Greater(t, id, before)
				return id
			}
			invoice := m.post("33.33", 0)
			m.dated(invoice, end)
			first := pay(invoice, "11.15")
			require.True(t, m.does(fmt.Sprintf("/finance/%s/payment-reversals/%d", side, first), url.Values{"day": {next.Format(time.DateOnly)}, "reason": {"x"}}))
			pay(invoice, "22.18")
			require.Equal(t, booked, control(end), "499,962.33 less 167,254.13 and 332,708.21")
			after := control(next)

			page := "/accounting/revaluations"
			w := m.clerk.do(http.MethodPost, page, url.Values{"period_id": {fmt.Sprint(month)}}, nil)
			require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
			require.Equal(t, "0.00", control(end))
			require.Equal(t, after, control(next))
			require.Equal(t, "0 0.01 0", m.text(`SELECT TRIM_SCALE(l.amount)||' '||TRIM_SCALE(ABS(l.carried))||' '||TRIM_SCALE(l.value) FROM fx_revaluation_lines l JOIN fx_revaluation_runs r ON r.id=l.run_id WHERE r.company_id=$1`, m.company))
			require.Equal(t, http.StatusOK, m.clerk.do(http.MethodGet, w.Header().Get("Location"), nil, nil).Code)
			require.Equal(t, http.StatusSeeOther, m.clerk.do(http.MethodPost, w.Header().Get("Location")+"/undo", url.Values{"reason": {"x"}}, nil).Code)
			require.Equal(t, booked, control(end))
		})
	}
}

// TestTheLedgerIsWhatTheRatesSay: random documents before and after the end of a month, paid, credited and reversed on
// any day. On the last day receivables and payables are worth what the rate says, and on the next day what they were.
// What happens depends on the day as well, as so many days have passed since the month: several rounds, so that a cent
// does not wait for a certain day.
func TestTheLedgerIsWhatTheRatesSay(t *testing.T) {
	kinds := map[string]bool{}
	for seed := range int64(10) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { theLedgerIsWhatTheRatesSay(t, seed, kinds) })
	}
	require.Len(t, kinds, 4, "invoices and unused money, of customers and of suppliers")
}

func theLedgerIsWhatTheRatesSay(t *testing.T, seed int64, kinds map[string]bool) {
	m := newMoneyAround(t, "ar", "USD")
	m.revaluedOn()
	month, end := m.lastMonth()
	defer m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	random := rand.New(rand.NewSource(seed))
	m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	since := int(shared.BusinessToday().Sub(end).Hours() / 24)
	for back := range since + 25 {
		m.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',CURRENT_DATE-$1::int,$2::numeric,'MANUAL',NOW())`, back, fmt.Sprintf("%.2f", 15000+random.Float64()*2000))
	}
	control := func(day time.Time) string {
		return m.text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::numeric(18,2)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND l.account_id IN ($2,$3) AND e.date<=$4::date`, m.company, m.ledger["AR"], m.ledger["AP"], day.Format(time.DateOnly))
	}
	invoices, payments := map[string][]int64{}, map[string][]int64{}
	for range 90 {
		m.side = []string{"ar", "ap"}[random.Intn(2)]
		day := end.AddDate(0, 0, random.Intn(since+20)-19)
		mine := invoices[m.side]
		amount := fmt.Sprintf("%.2f", 1+random.Float64()*300)
		switch n := random.Intn(8); {
		case n < 3 || len(mine) < 3:
			id := m.post(amount, 0)
			m.dated(id, day)
			invoices[m.side] = append(mine, id)
		case n < 6:
			invoice := mine[random.Intn(len(mine))]
			var open float64
			require.NoError(t, m.pool.QueryRow(t.Context(), `SELECT balance::float8 FROM invoice_balances WHERE side=$1 AND id=$2`, m.side, invoice).Scan(&open))
			if open < 1 {
				continue
			}
			if random.Intn(2) == 0 {
				open = float64(int(open*random.Float64()*100)+1) / 100
			}
			part := fmt.Sprintf("%.2f", open)
			total := fmt.Sprintf("%.2f", open+float64(random.Intn(3)*random.Intn(3000))/100)
			before := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + m.side + `_payments`)
			m.does("/finance/"+m.side+"/payments", url.Values{"supplier_id": {fmt.Sprint(m.supplier)}, "amount": {total}, "paid_at": {day.Format(time.DateOnly)}, "method": {"TRANSFER"}, m.side + "_invoice_id": {fmt.Sprint(invoice)}, "allocation_amount": {part}, "currency": {"USD"}})
			if id := m.id(`SELECT COALESCE(MAX(id),0) FROM ` + m.side + `_payments`); id != before {
				payments[m.side] = append(payments[m.side], id)
			}
		case n == 6:
			m.credited(mine[random.Intn(len(mine))], amount)
		default:
			if paid := payments[m.side]; len(paid) > 0 {
				m.does(fmt.Sprintf("/finance/%s/payment-reversals/%d", m.side, paid[random.Intn(len(paid))]), url.Values{"day": {day.Format(time.DateOnly)}, "reason": {"x"}})
			}
		}
	}
	next := end.AddDate(0, 0, 1)
	before, after := control(end), control(next)
	w := m.clerk.do(http.MethodPost, "/accounting/revaluations", url.Values{"period_id": {fmt.Sprint(month)}}, nil)
	require.Equal(t, http.StatusSeeOther, w.Code, w.Body.String())
	lines := func(column string) string {
		return m.text(`SELECT SUM(CASE WHEN l.kind IN ('AR_INVOICE','AP_CREDIT') THEN l.` + column + ` ELSE -l.` + column + ` END)::text FROM fx_revaluation_lines l JOIN fx_revaluation_runs r ON r.id=l.run_id WHERE r.company_id=` + fmt.Sprint(m.company))
	}
	require.Equal(t, before, lines("carried"))
	require.Equal(t, control(end), lines("value"))
	require.NotEqual(t, before, control(end))
	require.Equal(t, after, control(next))
	for _, kind := range strings.Split(m.text(`SELECT STRING_AGG(DISTINCT kind,' ') FROM fx_revaluation_lines l JOIN fx_revaluation_runs r ON r.id=l.run_id WHERE r.company_id=$1`, m.company), " ") {
		kinds[kind] = true
	}

	// Money that came before the day of its invoice is unused until then.
	m.side = "ar"
	early := m.post("50", 0)
	money := m.paid(early, "50", "50")
	m.dated(early, next)
	m.exec(`UPDATE ar_payments SET paid_at=$2::date WHERE id=$1`, money, end.Format(time.DateOnly))
	unused := func(day time.Time) string {
		return m.text(`SELECT amount::numeric(18,2)::text FROM unused_money($2::date) WHERE side='ar' AND payment_id=$1`, money, day.Format(time.DateOnly))
	}
	require.Equal(t, "50.00 0.00", unused(end)+" "+unused(next))
}

// TestCompaniesRevalueAtOnce: they share the months, and none of them waits for another in a circle.
func TestCompaniesRevalueAtOnce(t *testing.T) {
	m := newMoneyAround(t, "ar", "USD")
	m.revaluedOn()
	month, end := m.lastMonth()
	m.rated(16000)
	defer m.exec(`DELETE FROM fx_daily_rates WHERE quote_currency='USD'`)
	m.exec(`INSERT INTO fx_daily_rates(base_currency,quote_currency,rate_date,rate,source,fetched_at) VALUES('IDR','USD',$1::date,17000,'MANUAL',NOW())`, end.Format(time.DateOnly))
	type place struct {
		company int64
		clerk   *sweepClient
	}
	places := make([]place, 4)
	for i := range places {
		company, customer, _ := m.httpSuite.company(fmt.Sprint("R", i))
		_, c := m.everything(fmt.Sprint("clerk", i), company)
		id := m.id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at) VALUES('X-'||nextval('ar_invoices_id_seq')||$1,$2,'USD',100,100,'DRAFT',NOW()) RETURNING id`, m.suffix, customer)
		c.do(http.MethodPost, fmt.Sprintf("/finance/ar/invoices/%d/post", id), nil, nil)
		m.exec(`UPDATE ar_invoices SET posted_at=$2::date WHERE id=$1`, id, end.Format(time.DateOnly))
		places[i] = place{company, c}
	}
	for range 6 {
		var wg sync.WaitGroup
		for _, p := range places {
			wg.Go(func() {
				assert.Equal(t, http.StatusSeeOther, p.clerk.do(http.MethodPost, "/accounting/revaluations", url.Values{"period_id": {fmt.Sprint(month)}}, nil).Code)
				run := m.id(`SELECT id FROM fx_revaluation_runs WHERE company_id=$1 AND undone_at IS NULL`, p.company)
				assert.Equal(t, http.StatusSeeOther, p.clerk.do(http.MethodPost, fmt.Sprintf("/accounting/revaluations/%d/undo", run), url.Values{"reason": {"x"}}, nil).Code)
			})
		}
		wg.Wait()
	}
}
