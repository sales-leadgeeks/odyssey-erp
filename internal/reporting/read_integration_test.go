//go:build integration

package reporting_test

import (
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

func connect(t *testing.T) *pgxpool.Pool {
	t.Helper()
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	pool, err := pgxpool.New(context.Background(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

// TestEveryDatasetCanBeRead: with all its columns, and the way in which a new report has them.
func TestEveryDatasetCanBeRead(t *testing.T) {
	pool := connect(t)
	reader := reporting.NewReader(pool)
	var company int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT MIN(id) FROM companies`).Scan(&company))
	for _, set := range reporting.Datasets {
		all := set.NewDefinition()
		all.Columns, all.Alone = nil, true
		for _, c := range set.Offers() {
			all.Columns = append(all.Columns, c.Key)
		}
		all.Period = reporting.Period{Word: reporting.Dates, From: shared.BusinessToday().AddDate(-1, 0, 0).Format(time.DateOnly), Until: shared.BusinessToday().Format(time.DateOnly)}
		for _, def := range []reporting.Definition{set.NewDefinition(), all} {
			result, err := reader.Read(t.Context(), company, set.Opens[:1], def)
			require.NoError(t, err, set.Key)
			require.GreaterOrEqual(t, len(result.Columns), len(def.Columns), set.Key)
			t.Logf("%s: %d rows of %d", set.Key, len(result.Rows), result.Read)
		}
		_, err := reader.Read(t.Context(), company, []string{"report.run", "org.view"}, set.NewDefinition())
		require.ErrorIs(t, err, reporting.ErrNotAllowed, set.Key)
	}
}

// totalsOf are the totals of a report, as "column amount" with the currency or unit behind it.
func totalsOf(t *testing.T, reader *reporting.Reader, company int64, def reporting.Definition) map[string]string {
	t.Helper()
	set, ok := reporting.Find(def.Dataset)
	require.True(t, ok)
	result, err := reader.Read(t.Context(), company, set.Opens, def)
	require.NoError(t, err)
	out := map[string]string{}
	for _, line := range result.Totals {
		for i, c := range result.Columns {
			if !line[i].Some {
				continue
			}
			key := c.Key
			for j, in := range result.Columns {
				if in.Key == c.In && c.In != "" {
					key += " " + line[j].Text
				}
			}
			out[key] = exact(line[i].Number.String())
		}
	}
	return out
}

func exact(number string) string {
	if strings.Contains(number, ".") {
		number = strings.TrimRight(strings.TrimRight(number, "0"), ".")
	}
	return number
}

func in2026(dataset string, columns ...string) reporting.Definition {
	return reporting.Definition{Dataset: dataset, Columns: columns, Period: reporting.Period{Word: reporting.Dates, From: "2026-01-01", Until: "2026-12-31"}}
}

// TestRealisticReportsAgreeWithTheBooks: what a report adds up to is in the ledger, in the stock, and on the pages that
// were there before. The company of the demonstration data buys in dollars as well.
func TestRealisticReportsAgreeWithTheBooks(t *testing.T) {
	pool := connect(t)
	reader := reporting.NewReader(pool)
	reader.SetNow(func() time.Time { return time.Date(2026, 12, 31, 5, 0, 0, 0, time.UTC) })
	text := func(query string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, pool.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return exact(out)
	}
	var company int64
	require.NoError(t, pool.QueryRow(t.Context(), `SELECT id FROM companies WHERE name='PT Nusantara Teknik Perkasa'`).Scan(&company))
	booked := func(accounts string, modules ...string) string {
		t.Helper()
		return text(`SELECT COALESCE(SUM(l.debit-l.credit),0)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id JOIN accounts a ON a.id=l.account_id
			WHERE e.company_id=$1 AND e.status='POSTED' AND e.date BETWEEN '2026-01-01' AND '2026-12-31' AND a.code ~ $2 AND ($3='' OR e.source_module=ANY(STRING_TO_ARRAY($3,',')))`, company, accounts, strings.Join(modules, ","))
	}

	invoiced := in2026("sales", "customer", "product", "quantity", "net", "tax", "net_base")
	invoiced.Filters = []reporting.Filter{{Column: "customer", How: reporting.Has, Value: "p"}} // the till has no customers
	sales := totalsOf(t, reader, company, invoiced)
	require.Equal(t, booked("^4", "AR.INVOICE", "AR.CREDIT_NOTE"), "-"+sales["net_base"], sales)
	require.Equal(t, booked("^2210", "AR.INVOICE", "AR.CREDIT_NOTE"), "-"+sales["tax IDR"])
	require.NotEqual(t, "0", sales["net_base"])

	purchases := totalsOf(t, reader, company, in2026("purchases", "supplier", "net", "tax", "net_base"))
	require.Equal(t, booked("^13", "PROCUREMENT.AP_INVOICE", "PROCUREMENT.AP_DEBIT_NOTE"), purchases["net_base"], purchases)
	require.Equal(t, "22000", purchases["net USD"], "dollars are not added to rupiah")
	require.NotEmpty(t, purchases["net IDR"])
	require.Equal(t, booked("^1410", "PROCUREMENT.AP_INVOICE", "PROCUREMENT.AP_DEBIT_NOTE"), purchases["tax IDR"])

	// The demonstration data credits an invoice that was paid in full already, once for a customer and once by a supplier.
	// The ledger has that and the pages of the ageing do not; the report says the same as they.
	for name, page := range map[string]func(context.Context, sqlc.DBTX, int64, *int64, time.Time) (aging.Buckets, error){"receivables": aging.Receivables, "payables": aging.Payables} {
		for _, day := range []string{"2026-04-30", "2026-06-15", "2026-12-31"} {
			at, err := time.Parse(time.DateOnly, day)
			require.NoError(t, err)
			buckets, err := page(t.Context(), pool, company, nil, at)
			require.NoError(t, err)
			want, got := map[string]string{}, map[string]string{}
			for _, bucket := range buckets.List() {
				if bucket.Amount != 0 {
					want[bucket.Label] = strconv.FormatFloat(bucket.Amount, 'f', -1, 64)
				}
			}
			set, _ := reporting.Find(name)
			result, err := reader.Read(t.Context(), company, set.Opens, reporting.Definition{Dataset: name, Columns: []string{"age", "open_base"}, Period: reporting.Period{Word: reporting.Dates, From: day, Until: day}})
			require.NoError(t, err)
			for _, row := range result.Rows {
				got[result.Columns[0].Words[row[0].Text]] = exact(row[1].Number.String())
			}
			require.Equal(t, want, got, "%s on %s", name, day)
			require.NotEmpty(t, got)
		}
	}
	owed := totalsOf(t, reader, company, in2026("payables", "supplier", "open", "open_base"))
	require.NotEmpty(t, owed["open USD"])

	ledger := totalsOf(t, reader, company, in2026("ledger", "account", "debit", "credit", "net", "result"))
	require.Equal(t, "0", ledger["net"])
	require.Equal(t, text(`SELECT SUM(l.debit)::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$1 AND e.status='POSTED' AND e.date BETWEEN '2026-01-01' AND '2026-12-31'`, company), ledger["debit"])
	require.Equal(t, text(`SELECT SUM(net)::text FROM monthly_results WHERE company_id=$1 AND period LIKE '2026-%'`, company), ledger["result"])
	budget := totalsOf(t, reader, company, in2026("budget", "account", "planned", "actual", "difference"))
	require.Equal(t, text(`SELECT (SUM(revenue)+SUM(cogs)+SUM(opex))::text FROM monthly_results WHERE company_id=$1 AND period LIKE '2026-%'`, company), budget["actual"])

	stock := text(`SELECT SUM(ROUND(b.qty*b.avg_cost,2))::text FROM inventory_balances b JOIN warehouses w ON w.id=b.warehouse_id JOIN branches r ON r.id=w.branch_id WHERE r.company_id=$1`, company)
	turnover := totalsOf(t, reader, company, in2026("stock-turnover", "sku", "closing_value", "cost", "came_in", "turns"))
	require.Equal(t, stock, turnover["closing_value"])
	require.NotEqual(t, "0", turnover["cost"], "something was sold")
	require.NotEmpty(t, turnover["turns"])
	require.Equal(t, stock, totalsOf(t, reader, company, in2026("idle-stock", "sku", "value", "idle_days"))["value"])

	require.Equal(t, text(`SELECT COUNT(*)::text FROM hr_employees WHERE company_id=$1 AND status='ACTIVE' AND hire_date<='2026-12-31' AND (termination_date IS NULL OR termination_date>='2026-12-31')`, company),
		totalsOf(t, reader, company, in2026("headcount", "department", "people"))["people"])
}
