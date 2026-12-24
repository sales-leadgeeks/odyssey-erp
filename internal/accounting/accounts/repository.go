package accounts

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
)

type Repository interface {
	List(ctx context.Context, companyID int64) ([]Account, error)
	ListBalances(ctx context.Context, scope reports.BalanceScope) ([]reports.AccountBalance, error)
	ListBalancesForPeriod(ctx context.Context, scope reports.BalanceScope, year int, month time.Month) ([]reports.AccountBalance, error)
	ListBalancesForPeriodAndDimensions(ctx context.Context, scope reports.BalanceScope, year int, month time.Month, filter reports.DimensionFilter) ([]reports.AccountBalance, error)
}

// Querier is the one database method the repository needs; *pgxpool.Pool
// satisfies it, and so does pgxmock in tests.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// scopeSQL holds the SQL fragments that apply a reports.BalanceScope to a
// balance query.
type scopeSQL struct {
	// CTE is prefixed to the query and lists the ids of the journal entries
	// that are foreign to the scope's company.
	CTE string
	// EntryFilter is appended to the conditions on journal_entries je (it
	// starts with " AND "): it drops foreign entries in full and, when AsOf is
	// set, entries dated after it.
	EntryFilter string
	// AccountWhere is the outer predicate on accounts a: shared accounts and
	// the company's own accounts stay listed, other companies' do not.
	AccountWhere string
	// Args are the caller's args with the company id (and the as-of date when
	// set) appended.
	Args []any
}

// buildScopeSQL returns the fragments for scope, numbering its placeholders
// after the len(args) arguments the caller already uses.
//
// An entry is foreign to company C when any of its lines has dim_company_id
// set to another company, or posts to an account whose company_id is another
// company; NULL on either column is shared. This predicate MUST stay identical
// to journals txRepository.EntryForeignToCompany
// (internal/accounting/journals/repository.go), which void/reverse uses to
// decide which entries a company owns.
func buildScopeSQL(scope reports.BalanceScope, args []any) scopeSQL {
	out := make([]any, len(args), len(args)+2)
	copy(out, args)
	out = append(out, scope.CompanyID)
	company := fmt.Sprintf("$%d", len(out))
	entry := " AND NOT EXISTS (SELECT 1 FROM foreign_entries fe WHERE fe.je_id = je.id)"
	if !scope.AsOf.IsZero() {
		out = append(out, scope.AsOf)
		entry += fmt.Sprintf(" AND je.date <= $%d", len(out))
	}
	if scope.CashOnly {
		entry += " AND (SELECT NOT BOOL_OR(ca.type = 'EQUITY') OR BOOL_OR(ca.type IN ('ASSET','LIABILITY')) FROM journal_lines cl JOIN accounts ca ON ca.id = cl.account_id WHERE cl.je_id = je.id)"
	}
	return scopeSQL{
		CTE: "WITH foreign_entries AS (SELECT DISTINCT fl.je_id FROM journal_lines fl LEFT JOIN accounts fa ON fa.id = fl.account_id WHERE (fl.dim_company_id IS NOT NULL AND fl.dim_company_id <> " +
			company + ") OR (fa.company_id IS NOT NULL AND fa.company_id <> " + company + "))",
		EntryFilter:  entry,
		AccountWhere: "(a.company_id IS NULL OR a.company_id = " + company + ")",
		Args:         out,
	}
}

func (r *repository) ListBalancesForPeriod(ctx context.Context, scope reports.BalanceScope, year int, month time.Month) ([]reports.AccountBalance, error) {
	return r.ListBalancesForPeriodAndDimensions(ctx, scope, year, month, reports.DimensionFilter{})
}

func (r *repository) ListBalancesForPeriodAndDimensions(ctx context.Context, scope reports.BalanceScope, year int, month time.Month, filter reports.DimensionFilter) ([]reports.AccountBalance, error) {
	start := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	args := []any{start, end}
	where := "WHERE je.status = 'POSTED' AND je.date >= $1 AND je.date < $2"
	if filter.DepartmentID > 0 {
		args = append(args, filter.DepartmentID)
		where += " AND jl.department_id = $" + fmt.Sprint(len(args))
	}
	if filter.CostCenterID > 0 {
		args = append(args, filter.CostCenterID)
		where += " AND jl.cost_center_id = $" + fmt.Sprint(len(args))
	}
	sc := buildScopeSQL(scope, args)
	where += sc.EntryFilter
	rows, err := r.db.Query(ctx, sc.CTE+`
		SELECT a.id, a.code, a.name, a.type,
		       0.0 AS opening,
		       COALESCE(SUM(jl.debit), 0)::double precision AS debit,
		       COALESCE(SUM(jl.credit), 0)::double precision AS credit
		FROM accounts a
		LEFT JOIN (
			SELECT jl.account_id, jl.debit, jl.credit
			FROM journal_lines jl
			JOIN journal_entries je ON je.id = jl.je_id
		`+where+`
		) jl ON a.id = jl.account_id
		WHERE `+sc.AccountWhere+`
		GROUP BY a.id, a.code, a.name, a.type
		ORDER BY a.code`, sc.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	balances := make([]reports.AccountBalance, 0)
	for rows.Next() {
		var balance reports.AccountBalance
		if err := rows.Scan(&balance.ID, &balance.Code, &balance.Name, &balance.Type, &balance.Opening, &balance.Debit, &balance.Credit); err != nil {
			return nil, err
		}
		balances = append(balances, balance)
	}
	return balances, rows.Err()
}

type repository struct {
	db Querier
}

// NewRepository returns the PostgreSQL repository; pass a *pgxpool.Pool.
func NewRepository(db Querier) Repository {
	return &repository{db: db}
}

func (r *repository) List(ctx context.Context, companyID int64) ([]Account, error) {
	rows, err := r.db.Query(ctx, `SELECT id, code, name, type, parent_id, is_active, created_at, updated_at FROM accounts WHERE company_id=$1 OR company_id IS NULL ORDER BY code`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var accounts []Account
	for rows.Next() {
		var a Account
		err := rows.Scan(&a.ID, &a.Code, &a.Name, &a.Type, &a.ParentID, &a.IsActive, &a.CreatedAt, &a.UpdatedAt)
		if err != nil {
			return nil, err
		}
		accounts = append(accounts, a)
	}
	return accounts, rows.Err()
}

func (r *repository) ListBalances(ctx context.Context, scope reports.BalanceScope) ([]reports.AccountBalance, error) {
	// VOID entries are excluded; accounts without lines are kept.
	// The scope's entry conditions sit in the inner join's ON clause, inside
	// the parentheses: an outer WHERE on jl/je would turn the LEFT JOIN into an
	// inner join and drop visible accounts that have no qualifying lines.
	sc := buildScopeSQL(scope, nil)
	opening, debit, credit, earlier := "0", "SUM(jl.debit)", "SUM(jl.credit)", "0"
	if !scope.From.IsZero() {
		sc.Args = append(sc.Args, scope.From, scope.YearStart)
		from, year := fmt.Sprintf("$%d::date", len(sc.Args)-1), fmt.Sprintf("$%d::date", len(sc.Args))
		const result = "a.type IN ('REVENUE','EXPENSE')"
		opening = "SUM(jl.debit - jl.credit) FILTER (WHERE je.date < " + from + " AND NOT (" + result + " AND je.date < " + year + "))"
		debit += " FILTER (WHERE je.date >= " + from + ")"
		credit += " FILTER (WHERE je.date >= " + from + ")"
		earlier = "SUM(jl.debit - jl.credit) FILTER (WHERE " + result + " AND je.date < " + year + ")"
	}
	rows, err := r.db.Query(ctx, sc.CTE+`
		SELECT a.id, a.code, a.name, a.type,
		       COALESCE(`+opening+`, 0)::double precision AS opening,
		       COALESCE(`+debit+`, 0)::double precision AS debit,
		       COALESCE(`+credit+`, 0)::double precision AS credit,
		       COALESCE(SUM(`+earlier+`) OVER (), 0)::double precision AS earlier
		FROM accounts a
		LEFT JOIN (
			journal_lines jl
			JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'`+sc.EntryFilter+`
		) ON a.id = jl.account_id
		WHERE `+sc.AccountWhere+`
		GROUP BY a.id, a.code, a.name, a.type
		ORDER BY a.code
	`, sc.Args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var balances []reports.AccountBalance
	var carried float64 // the same in every row
	for rows.Next() {
		var b reports.AccountBalance
		err := rows.Scan(&b.ID, &b.Code, &b.Name, &b.Type, &b.Opening, &b.Debit, &b.Credit, &carried)
		if err != nil {
			return nil, err
		}
		balances = append(balances, b)
	}
	if carried != 0 {
		balances = append(balances, reports.EarlierEarnings(carried))
	}
	return balances, rows.Err()
}
