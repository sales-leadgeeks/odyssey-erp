package accounts

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	pgxmock "github.com/pashagolub/pgxmock/v4"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
)

const wantForeignCTE = "WITH foreign_entries AS (SELECT DISTINCT fl.je_id FROM journal_lines fl LEFT JOIN accounts fa ON fa.id = fl.account_id WHERE (fl.dim_company_id IS NOT NULL AND fl.dim_company_id <> $%d) OR (fa.company_id IS NOT NULL AND fa.company_id <> $%d))"

func TestBuildScopeSQL(t *testing.T) {
	asOf := time.Date(2031, time.January, 31, 0, 0, 0, 0, time.UTC)
	start := time.Date(2031, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	antiJoin := " AND NOT EXISTS (SELECT 1 FROM foreign_entries fe WHERE fe.je_id = je.id)"
	cases := []struct {
		name       string
		scope      reports.BalanceScope
		args       []any
		companyPos int
		wantEntry  string
		wantArgs   []any
	}{
		{"company only", reports.BalanceScope{CompanyID: 7}, nil, 1, antiJoin, []any{int64(7)}},
		{"company and as-of", reports.BalanceScope{CompanyID: 7, AsOf: asOf}, nil, 1, antiJoin + " AND je.date <= $2", []any{int64(7), asOf}},
		{"after month window", reports.BalanceScope{CompanyID: 7}, []any{start, end}, 3, antiJoin, []any{start, end, int64(7)}},
		{"after month window and both dimensions with as-of", reports.BalanceScope{CompanyID: 9, AsOf: asOf}, []any{start, end, int64(11), int64(12)}, 5, antiJoin + " AND je.date <= $6", []any{start, end, int64(11), int64(12), int64(9), asOf}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]any(nil), tc.args...)
			got := buildScopeSQL(tc.scope, tc.args)
			if want := sprintfPos(wantForeignCTE, tc.companyPos); got.CTE != want {
				t.Errorf("CTE = %q\nwant %q", got.CTE, want)
			}
			if got.EntryFilter != tc.wantEntry {
				t.Errorf("EntryFilter = %q, want %q", got.EntryFilter, tc.wantEntry)
			}
			if want := sprintfPos("(a.company_id IS NULL OR a.company_id = $%d)", tc.companyPos); got.AccountWhere != want {
				t.Errorf("AccountWhere = %q, want %q", got.AccountWhere, want)
			}
			if len(got.Args) != len(tc.wantArgs) {
				t.Fatalf("Args = %#v, want %#v", got.Args, tc.wantArgs)
			}
			for i := range got.Args {
				if got.Args[i] != tc.wantArgs[i] {
					t.Errorf("Args[%d] = %#v, want %#v", i, got.Args[i], tc.wantArgs[i])
				}
			}
			for i := range in {
				if tc.args[i] != in[i] {
					t.Errorf("caller args mutated at %d", i)
				}
			}
		})
	}
}

func sprintfPos(format string, pos int) string {
	n := strings.Count(format, "%d")
	vals := make([]any, n)
	for i := range vals {
		vals[i] = pos
	}
	return fmt.Sprintf(format, vals...)
}

// ListBalances has one more column: the earnings of earlier years.
var balanceColumns = []string{"id", "code", "name", "type", "opening", "debit", "credit"}

// scopedQueryMatcher checks that the SQL starts with the foreign_entries CTE,
// contains every fragment in mustContain and, when absent is set, not that.
// WithArgs then checks the exact argument list (count included), so a case
// without as-of proves that no date argument is sent.
func scopedQueryMatcher(t *testing.T, absent string, mustContain ...string) pgxmock.QueryMatcher {
	t.Helper()
	return pgxmock.QueryMatcherFunc(func(_ string, actual string) error {
		if !strings.HasPrefix(actual, "WITH foreign_entries AS (") {
			return errors.New("SQL does not start with the foreign_entries CTE: " + actual)
		}
		if absent != "" && strings.Contains(actual, absent) {
			return fmt.Errorf("SQL unexpectedly contains %q: %s", absent, actual)
		}
		for _, s := range mustContain {
			if !strings.Contains(actual, s) {
				return fmt.Errorf("SQL missing %q: %s", s, actual)
			}
		}
		return nil
	})
}

func TestListBalancesScopedSQL(t *testing.T) {
	asOf := time.Date(2031, time.January, 31, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		scope    reports.BalanceScope
		args     []any
		contains []string
		absent   string
	}{
		{"company only", reports.BalanceScope{CompanyID: 7}, []any{int64(7)},
			[]string{"je.status = 'POSTED' AND NOT EXISTS (SELECT 1 FROM foreign_entries fe WHERE fe.je_id = je.id)\n", ") ON a.id = jl.account_id\n\t\tWHERE (a.company_id IS NULL OR a.company_id = $1)"},
			"je.date <="},
		{"with as-of", reports.BalanceScope{CompanyID: 7, AsOf: asOf}, []any{int64(7), asOf},
			[]string{"je.status = 'POSTED' AND NOT EXISTS (SELECT 1 FROM foreign_entries fe WHERE fe.je_id = je.id) AND je.date <= $2\n", "WHERE (a.company_id IS NULL OR a.company_id = $1)"},
			""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := pgxmock.NewConn(pgxmock.QueryMatcherOption(scopedQueryMatcher(t, tc.absent, tc.contains...)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close(context.Background()) }()
			db.ExpectQuery("").WithArgs(tc.args...).
				WillReturnRows(pgxmock.NewRows(append(slices.Clone(balanceColumns), "earlier")).AddRow(int64(1), "1100", "Kas", "ASSET", 0.0, 10.0, 0.0, 0.0))
			got, err := NewRepository(db).ListBalances(context.Background(), tc.scope)
			if err != nil {
				t.Fatalf("ListBalances() err = %v", err)
			}
			if len(got) != 1 || got[0].Code != "1100" || got[0].Debit != 10 {
				t.Fatalf("ListBalances() = %#v", got)
			}
			if err := db.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestListBalancesForPeriodAndDimensionsScopedSQL(t *testing.T) {
	start := time.Date(2031, time.January, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	asOf := time.Date(2031, time.January, 20, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name     string
		scope    reports.BalanceScope
		filter   reports.DimensionFilter
		args     []any
		absent   string
		contains []string
	}{
		{"company only", reports.BalanceScope{CompanyID: 7}, reports.DimensionFilter{}, []any{start, end, int64(7)}, "je.date <=",
			[]string{"WHERE je.status = 'POSTED' AND je.date >= $1 AND je.date < $2 AND NOT EXISTS (SELECT 1 FROM foreign_entries fe WHERE fe.je_id = je.id)\n", ") jl ON a.id = jl.account_id\n\t\tWHERE (a.company_id IS NULL OR a.company_id = $3)", "fl.dim_company_id <> $3"}},
		{"dimensions and as-of", reports.BalanceScope{CompanyID: 7, AsOf: asOf}, reports.DimensionFilter{DepartmentID: 11, CostCenterID: 12}, []any{start, end, int64(11), int64(12), int64(7), asOf}, "",
			[]string{"AND jl.department_id = $3 AND jl.cost_center_id = $4 AND NOT EXISTS (SELECT 1 FROM foreign_entries fe WHERE fe.je_id = je.id) AND je.date <= $6\n", "WHERE (a.company_id IS NULL OR a.company_id = $5)", "fa.company_id <> $5"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := pgxmock.NewConn(pgxmock.QueryMatcherOption(scopedQueryMatcher(t, tc.absent, tc.contains...)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close(context.Background()) }()
			db.ExpectQuery("").WithArgs(tc.args...).
				WillReturnRows(pgxmock.NewRows(balanceColumns).AddRow(int64(1), "4100", "Pendapatan", "REVENUE", 0.0, 0.0, 30.0))
			got, err := NewRepository(db).ListBalancesForPeriodAndDimensions(context.Background(), tc.scope, 2031, time.January, tc.filter)
			if err != nil {
				t.Fatalf("ListBalancesForPeriodAndDimensions() err = %v", err)
			}
			if len(got) != 1 || got[0].Credit != 30 {
				t.Fatalf("ListBalancesForPeriodAndDimensions() = %#v", got)
			}
			if err := db.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
