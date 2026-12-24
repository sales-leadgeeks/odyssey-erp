package consol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/consol/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository provides persistence helpers for consolidation workloads.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewRepository constructs a consolidation repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// ErrGroupNotFound indicates the consolidation group is missing.
var ErrGroupNotFound = errors.New("consol: group not found")

func init() {
	shared.RegisterUserSafeMessage(ErrNotMember, "Salah satu perusahaan bukan anggota grup ini / One of the companies is not a member of this group")
	shared.RegisterUserSafeMessage(ErrGroupNotFound, "Grup ini tidak ditemukan / This group was not found")
}

// ErrNotMember indicates a company outside the group.
var ErrNotMember = errors.New("consol: company is not a member of the group")

// ErrFxRateNotFound indicates the FX rate for the requested pair/date is missing.
var ErrFxRateNotFound = errors.New("consol: fx rate not found")

// FxRateInput represents a single FX quote to be stored.
type FxRateInput struct {
	AsOf    time.Time
	Pair    string
	Average float64
	Closing float64
}

// MemberRow describes a group member fetched from the database.
type MemberRow struct {
	CompanyID int64
	Name      string
	Enabled   bool
}

// ConsolBalanceByTypeQueryRow is what the members have in one group account, debit less
// credit. LocalAmount adds up their own currencies.
type ConsolBalanceByTypeQueryRow struct {
	GroupAccountID   int64
	GroupAccountCode string
	GroupAccountName string
	AccountType      string
	LocalAmount      float64
	MembersJSON      []byte
}

// month returns the first and last day of a month written as 2026-01. The names that
// companies give their accounting periods do not matter.
func month(text string) (first, last pgtype.Date, err error) {
	day, err := time.Parse("2006-01", text)
	if err != nil {
		return first, last, fmt.Errorf("consol: period %q: %w", text, err)
	}
	return pgtype.Date{Time: day, Valid: true}, pgtype.Date{Time: day.AddDate(0, 1, -1), Valid: true}, nil
}

// Group is a consolidation group to choose from.
type Group struct {
	ID   int64
	Name string
}

// Groups lists the groups that a user may see: those whose members are all among their
// companies, the current one being a member.
func (r *Repository) Groups(ctx context.Context, companies []int64, current int64) ([]Group, error) {
	rows, err := r.queries.ConsolGroupsOf(ctx, sqlc.ConsolGroupsOfParams{Companies: append([]int64{}, companies...), Current: current})
	if err != nil {
		return nil, err
	}
	groups := make([]Group, len(rows))
	for i, row := range rows {
		groups[i] = Group(row)
	}
	return groups, nil
}

// GetGroup fetches minimal metadata for a consolidation group.
func (r *Repository) GetGroup(ctx context.Context, groupID int64) (string, string, error) {
	row, err := r.queries.GetGroup(ctx, groupID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", ErrGroupNotFound
		}
		return "", "", err
	}
	return row.Name, row.ReportingCurrency, nil
}

// GroupReportingCurrency fetches the configured reporting currency for the group.
func (r *Repository) GroupReportingCurrency(ctx context.Context, groupID int64) (string, error) {
	_, ccy, err := r.GetGroup(ctx, groupID)
	return ccy, err
}

// Members returns enabled members for the group.
func (r *Repository) Members(ctx context.Context, groupID int64) ([]MemberRow, error) {
	rows, err := r.queries.Members(ctx, groupID)
	if err != nil {
		return nil, err
	}
	members := make([]MemberRow, len(rows))
	for i, row := range rows {
		members[i] = MemberRow{
			CompanyID: row.CompanyID,
			Name:      row.Name,
			Enabled:   row.Enabled,
		}
	}
	return members, nil
}

// MemberCurrencies returns the local currency configured for group members.
func (r *Repository) MemberCurrencies(ctx context.Context, groupID int64) (map[int64]string, error) {
	rows, err := r.queries.MemberCurrencies(ctx, groupID)
	if err != nil {
		return nil, err
	}
	currencies := make(map[int64]string)
	for _, row := range rows {
		currencies[row.CompanyID] = strings.ToUpper(strings.TrimSpace(row.Currency))
	}
	return currencies, nil
}

// ListGroupIDs returns the identifiers for all consolidation groups.
func (r *Repository) ListGroupIDs(ctx context.Context) ([]int64, error) {
	return r.queries.ListGroupIDs(ctx)
}

// ActiveConsolidationPeriod returns the month of the period marked OPEN_CONSOL, or of
// the latest one that has begun when none is.
func (r *Repository) ActiveConsolidationPeriod(ctx context.Context) (string, error) {
	code, err := r.queries.ActiveConsolidationPeriod(ctx)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return code, nil
}

// ConsolBalancesByType returns the movements of some members in a month.
func (r *Repository) ConsolBalancesByType(ctx context.Context, groupID int64, companies []int64, periodCode string) ([]ConsolBalanceByTypeQueryRow, error) {
	first, last, err := month(periodCode)
	if err != nil {
		return nil, err
	}
	return r.amounts(ctx, sqlc.ConsolAmountsParams{GroupID: groupID, Companies: companies, FromDate: first, ToDate: last})
}

// ClosingBalances returns the balances of some members on the last day of a month.
func (r *Repository) ClosingBalances(ctx context.Context, groupID int64, companies []int64, periodCode string) ([]ConsolBalanceByTypeQueryRow, error) {
	_, last, err := month(periodCode)
	if err != nil {
		return nil, err
	}
	return r.amounts(ctx, sqlc.ConsolAmountsParams{GroupID: groupID, Companies: companies, ToDate: last})
}

func (r *Repository) amounts(ctx context.Context, params sqlc.ConsolAmountsParams) ([]ConsolBalanceByTypeQueryRow, error) {
	rows, err := r.queries.ConsolAmounts(ctx, params)
	if err != nil {
		return nil, err
	}
	result := make([]ConsolBalanceByTypeQueryRow, len(rows))
	for i, row := range rows {
		result[i] = ConsolBalanceByTypeQueryRow{
			GroupAccountID:   row.ID,
			GroupAccountCode: row.Code,
			GroupAccountName: row.Name,
			AccountType:      string(row.Type),
			LocalAmount:      row.Amount,
			MembersJSON:      row.Members,
		}
	}
	return result, nil
}

// Unmapped names the accounts that a statement lacks because no group account takes them
// in: those with a balance on the last day of the period, or, for the result, revenue and
// expenses of the period.
func (r *Repository) Unmapped(ctx context.Context, groupID int64, companies []int64, periodCode string, result bool) ([]string, error) {
	first, last, err := month(periodCode)
	if err != nil {
		return nil, err
	}
	params := sqlc.ConsolUnmappedParams{GroupID: groupID, Companies: companies, ToDate: last, ResultOnly: result}
	if result {
		params.FromDate = first
	}
	rows, err := r.queries.ConsolUnmapped(ctx, params)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, row := range rows {
		missing = append(missing, fmt.Sprintf("%s: akun %s %s belum dipetakan ke akun grup (%.2f) / account %s %s is not mapped to a group account (%.2f)", row.Company, row.Code, row.Name, row.Amount, row.Code, row.Name, row.Amount))
	}
	if len(rows) > 0 && rows[0].Total > int64(len(rows)) {
		more := rows[0].Total - int64(len(rows))
		missing = append(missing, fmt.Sprintf("Dan %d akun lain / And %d other accounts", more, more))
	}
	return missing, nil
}

// WithoutCompany counts the entries up to the end of a month that do not say whose they are.
func (r *Repository) WithoutCompany(ctx context.Context, periodCode string) (int64, error) {
	_, last, err := month(periodCode)
	if err != nil {
		return 0, err
	}
	return r.queries.ConsolWithoutCompany(ctx, last)
}

// ParseMembers decodes the JSON members payload from the materialised view.
func ParseMembers(data []byte) ([]MemberShare, error) {
	if len(data) == 0 {
		return nil, nil
	}
	var raw []struct {
		CompanyID   int64   `json:"company_id"`
		CompanyName string  `json:"company_name"`
		LocalAmount float64 `json:"local_ccy_amt"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, err
	}
	members := make([]MemberShare, 0, len(raw))
	for _, item := range raw {
		members = append(members, MemberShare{
			CompanyID:   item.CompanyID,
			CompanyName: item.CompanyName,
			LocalAmount: item.LocalAmount,
		})
	}
	return members, nil
}

// FxRateForPeriod fetches the FX quote for a given pair and as-of date.
func (r *Repository) FxRateForPeriod(ctx context.Context, asOf time.Time, pair string) (fx.Quote, error) {
	var zero fx.Quote
	pair = strings.ToUpper(strings.TrimSpace(pair))
	if pair == "" {
		return zero, fmt.Errorf("fx pair required")
	}
	if asOf.IsZero() {
		return zero, fmt.Errorf("as of date required")
	}
	asOf = time.Date(asOf.Year(), asOf.Month(), 1, 0, 0, 0, 0, time.UTC)

	row, err := r.queries.FxRateForPeriod(ctx, sqlc.FxRateForPeriodParams{
		AsOfDate: pgtype.Date{Time: asOf, Valid: true},
		Pair:     pair,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return zero, ErrFxRateNotFound
		}
		return zero, err
	}

	avg, _ := row.AverageRate.Float64Value()
	cls, _ := row.ClosingRate.Float64Value()

	return fx.Quote{
		Average: avg.Float64,
		Closing: cls.Float64,
	}, nil
}

// UpsertFxRates persists FX quotes, replacing existing rows when necessary.
func (r *Repository) UpsertFxRates(ctx context.Context, rows []FxRateInput) error {
	if len(rows) == 0 {
		return nil
	}

	// Process sequentially for simplicity with SQLC
	// Or use Batch. SQLC doesn't generate Batch methods automatically in basic mode.
	// But we can iterate. Transactional if needed, but not critical for multi-row upsert correctness per se, though good for atomicity.

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	qtx := r.queries.WithTx(tx)

	for _, row := range rows {
		pair := strings.ToUpper(strings.TrimSpace(row.Pair))
		if pair == "" {
			return fmt.Errorf("fx pair required")
		}
		if row.AsOf.IsZero() {
			return fmt.Errorf("as of date required for pair %s", pair)
		}
		if row.Average <= 0 || row.Closing <= 0 {
			return fmt.Errorf("fx rates must be positive for %s %s", pair, row.AsOf.Format("2006-01"))
		}
		asOf := time.Date(row.AsOf.Year(), row.AsOf.Month(), 1, 0, 0, 0, 0, time.UTC)

		err := qtx.UpsertFxRate(ctx, sqlc.UpsertFxRateParams{
			AsOfDate:    pgtype.Date{Time: asOf, Valid: true},
			Pair:        pair,
			AverageRate: float64ToNumeric(row.Average),
			ClosingRate: float64ToNumeric(row.Closing),
		})
		if err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// Helpers

func float64ToNumeric(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}
