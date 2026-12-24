package journals

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Repository encapsulates DB operations for journals.
// It also needs access to periods for transaction-safe checks.
type Repository interface {
	List(ctx context.Context, companyID int64) ([]JournalEntry, error)
	// Tx Operations are internal or exposed via specific service methods
	WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error
}

type ExistingTxRepository interface {
	TxRepositoryFor(pgx.Tx) TxRepository
}

// TxRepository exposes methods available within a transaction
type TxRepository interface {
	InsertJournalEntry(ctx context.Context, in PostingInput) (JournalEntry, error)
	InsertJournalLines(ctx context.Context, entryID int64, lines []PostingLineInput) error
	LinkSource(ctx context.Context, module string, ref uuid.UUID, entryID int64) error
	GetJournalWithLines(ctx context.Context, entryID int64) (JournalEntry, []JournalLine, error)
	UpdateJournalStatus(ctx context.Context, entryID int64, status JournalStatus) error
	// TouchJournal writes the journal_entries row (updated_at only) so that a
	// concurrent void/reverse of the same entry conflicts under REPEATABLE READ.
	TouchJournal(ctx context.Context, entryID int64) error
	// SourceLinked reports whether a source_links row exists for (module, ref).
	SourceLinked(ctx context.Context, module string, ref uuid.UUID) (bool, error)
	// SourceEntry returns the entry posted for (module, ref),
	// ErrJournalNotFound when there is none.
	SourceEntry(ctx context.Context, module string, ref uuid.UUID) (int64, error)
	// EntryForeignToCompany reports whether any line of the entry names another
	// company through journal_lines.dim_company_id or accounts.company_id.
	// NULL on either column is treated as shared.
	EntryForeignToCompany(ctx context.Context, entryID, companyID int64) (bool, error)

	// Period operations needed within journal transactions
	GetPeriodForUpdate(ctx context.Context, periodID int64) (periods.Period, error)
	GetNextOpenPeriodAfter(ctx context.Context, date time.Time) (periods.Period, error)
}

type repository struct {
	db *pgxpool.Pool
}

func NewRepository(db *pgxpool.Pool) Repository {
	return &repository{db: db}
}

func (r *repository) List(ctx context.Context, companyID int64) ([]JournalEntry, error) {
	rows, err := r.db.Query(ctx, `SELECT id, number, period_id, date, source_module, source_id, memo, posted_by, posted_at, status, created_at, updated_at FROM journal_entries je
		WHERE NOT EXISTS (SELECT 1 FROM journal_lines l JOIN accounts a ON a.id = l.account_id
			WHERE l.je_id = je.id AND (l.dim_company_id <> $1 OR a.company_id <> $1)) ORDER BY number DESC`, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []JournalEntry
	for rows.Next() {
		var e JournalEntry
		var sourceID pgtype.UUID
		var memo pgtype.Text
		var postedBy pgtype.Int8
		err := rows.Scan(&e.ID, &e.Number, &e.PeriodID, &e.Date, &e.SourceModule, &sourceID, &memo, &postedBy, &e.PostedAt, &e.Status, &e.CreatedAt, &e.UpdatedAt)
		if err != nil {
			return nil, err
		}
		if sourceID.Valid {
			e.SourceID = uuid.UUID(sourceID.Bytes)
		}
		if memo.Valid {
			e.Memo = memo.String
		}
		if postedBy.Valid {
			e.PostedBy = postedBy.Int64
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (r *repository) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx, err := r.db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return err
	}
	wrapper := &txRepository{tx: tx}
	if err := fn(ctx, wrapper); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

func (r *repository) TxRepositoryFor(tx pgx.Tx) TxRepository { return &txRepository{tx: tx} }

type txRepository struct {
	tx pgx.Tx
}

// Tx exposes the underlying transaction so the service can write audit rows
// in the same commit. Reached through an optional interface.
func (r *txRepository) Tx() pgx.Tx { return r.tx }

func (r *txRepository) InsertJournalEntry(ctx context.Context, in PostingInput) (JournalEntry, error) {
	row := r.tx.QueryRow(ctx, `INSERT INTO journal_entries (period_id, date, source_module, source_id, memo, posted_by, status, company_id)
VALUES ($1,$2,$3,$4,$5,$6,'POSTED',$7) RETURNING id, number, posted_at, created_at, updated_at`, in.PeriodID, in.Date, in.SourceModule, in.SourceID, in.Memo, nullInt(in.PostedBy), nullInt(in.CompanyID))
	var entry JournalEntry
	entry.CompanyID = in.CompanyID
	entry.PeriodID = in.PeriodID
	entry.Date = in.Date
	entry.SourceModule = in.SourceModule
	entry.SourceID = in.SourceID
	entry.Memo = in.Memo
	entry.PostedBy = in.PostedBy
	entry.Status = JournalStatusPosted
	if err := row.Scan(&entry.ID, &entry.Number, &entry.PostedAt, &entry.CreatedAt, &entry.UpdatedAt); err != nil {
		return JournalEntry{}, err
	}
	return entry, nil
}

func (r *txRepository) InsertJournalLines(ctx context.Context, entryID int64, lines []PostingLineInput) error {
	for _, line := range lines {
		debit, credit := decimalOrFloat(line.DebitDecimal, line.Debit), decimalOrFloat(line.CreditDecimal, line.Credit)
		if _, err := r.tx.Exec(ctx, `INSERT INTO journal_lines (je_id, account_id, debit, credit, dim_company_id, dim_branch_id, dim_warehouse_id, department_id, cost_center_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, entryID, line.AccountID, debit, credit, nullIntPtr(line.CompanyID), nullIntPtr(line.BranchID), nullIntPtr(line.Warehouse), nullIntPtr(line.DepartmentID), nullIntPtr(line.CostCenterID)); err != nil {
			return err
		}
	}
	return nil
}

func decimalOrFloat(d fx.Decimal, legacy float64) any {
	if !d.IsZero() {
		return d.String()
	}
	return toNumeric(legacy)
}

func (r *txRepository) LinkSource(ctx context.Context, module string, ref uuid.UUID, entryID int64) error {
	_, err := r.tx.Exec(ctx, `INSERT INTO source_links (module, ref_id, je_id) VALUES ($1,$2,$3)`, module, ref, entryID)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "uq_source_links" {
			return shared.ErrSourceConflict
		}
		return err
	}
	return nil
}

func (r *txRepository) GetJournalWithLines(ctx context.Context, entryID int64) (JournalEntry, []JournalLine, error) {
	var entry JournalEntry
	var sourceID pgtype.UUID
	var memo pgtype.Text
	var postedBy pgtype.Int8
	err := r.tx.QueryRow(ctx, `SELECT id, number, period_id, date, source_module, source_id, memo, posted_by, posted_at, status, created_at, updated_at, COALESCE(company_id,0)
FROM journal_entries WHERE id=$1`, entryID).
		Scan(&entry.ID, &entry.Number, &entry.PeriodID, &entry.Date, &entry.SourceModule, &sourceID, &memo, &postedBy, &entry.PostedAt, &entry.Status, &entry.CreatedAt, &entry.UpdatedAt, &entry.CompanyID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return JournalEntry{}, nil, shared.ErrJournalNotFound
		}
		return JournalEntry{}, nil, err
	}
	if sourceID.Valid {
		entry.SourceID = uuid.UUID(sourceID.Bytes)
	}
	if memo.Valid {
		entry.Memo = memo.String
	}
	if postedBy.Valid {
		entry.PostedBy = postedBy.Int64
	}
	rows, err := r.tx.Query(ctx, `SELECT id, je_id, account_id, debit, credit, dim_company_id, dim_branch_id, dim_warehouse_id, department_id, cost_center_id, created_at, updated_at
FROM journal_lines WHERE je_id=$1 ORDER BY id ASC`, entryID)
	if err != nil {
		return JournalEntry{}, nil, err
	}
	defer rows.Close()
	var lines []JournalLine
	for rows.Next() {
		var line JournalLine
		if err := rows.Scan(&line.ID, &line.JournalID, &line.AccountID, &line.Debit, &line.Credit, &line.DimCompanyID, &line.DimBranchID, &line.DimWarehouseID, &line.DepartmentID, &line.CostCenterID, &line.CreatedAt, &line.UpdatedAt); err != nil {
			return JournalEntry{}, nil, err
		}
		lines = append(lines, line)
	}
	return entry, lines, rows.Err()
}

func (r *txRepository) UpdateJournalStatus(ctx context.Context, entryID int64, status JournalStatus) error {
	cmd, err := r.tx.Exec(ctx, `UPDATE journal_entries SET status=$2, updated_at=NOW() WHERE id=$1`, entryID, status)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return shared.ErrJournalNotFound
	}
	return nil
}

func (r *txRepository) TouchJournal(ctx context.Context, entryID int64) error {
	cmd, err := r.tx.Exec(ctx, `UPDATE journal_entries SET updated_at=NOW() WHERE id=$1`, entryID)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return shared.ErrJournalNotFound
	}
	return nil
}

func (r *txRepository) SourceLinked(ctx context.Context, module string, ref uuid.UUID) (bool, error) {
	var exists bool
	err := r.tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_links WHERE module=$1 AND ref_id=$2)`, module, ref).Scan(&exists)
	return exists, err
}

// SourceEntry implements TxRepository.
func (r *txRepository) SourceEntry(ctx context.Context, module string, ref uuid.UUID) (int64, error) {
	var id int64
	err := r.tx.QueryRow(ctx, `SELECT je_id FROM source_links WHERE module=$1 AND ref_id=$2`, module, ref).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, shared.ErrJournalNotFound
	}
	return id, err
}

// EntryForeignToCompany reports whether any line of the entry is tagged to
// another company or posts to another company's account (NULL is shared).
// This predicate MUST stay identical to the foreign_entries CTE built by
// buildScopeSQL in internal/accounting/accounts/repository.go, which keeps
// foreign entries out of Trial Balance, Balance Sheet, Cash Flow and P&L.
func (r *txRepository) EntryForeignToCompany(ctx context.Context, entryID, companyID int64) (bool, error) {
	var foreign bool
	err := r.tx.QueryRow(ctx, `SELECT EXISTS(
SELECT 1 FROM journal_lines jl
LEFT JOIN accounts a ON a.id = jl.account_id
WHERE jl.je_id=$1
  AND ((jl.dim_company_id IS NOT NULL AND jl.dim_company_id <> $2)
    OR (a.company_id IS NOT NULL AND a.company_id <> $2)))`, entryID, companyID).Scan(&foreign)
	return foreign, err
}

// GetPeriodForUpdate locks a ledger period and returns its status. A period
// hard-closed in close management reads as LOCKED whatever its own row says,
// so no caller has to consult close management separately. Closing updates both
// rows in one transaction, so the lock taken here also orders it against
// postings.
func (r *txRepository) GetPeriodForUpdate(ctx context.Context, periodID int64) (periods.Period, error) {
	var p periods.Period
	err := r.tx.QueryRow(ctx, `SELECT id, code, start_date, end_date,
  CASE WHEN EXISTS (SELECT 1 FROM accounting_periods ap WHERE ap.period_id=periods.id AND ap.status='HARD_CLOSED') THEN 'LOCKED' ELSE status END,
  closed_at, locked_by, created_at, updated_at
FROM periods WHERE id=$1 FOR UPDATE`, periodID).
		Scan(&p.ID, &p.Code, &p.StartDate, &p.EndDate, &p.Status, &p.ClosedAt, &p.LockedBy, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return periods.Period{}, shared.ErrInvalidPeriod
		}
		return periods.Period{}, err
	}
	return p, nil
}

func (r *txRepository) GetNextOpenPeriodAfter(ctx context.Context, date time.Time) (periods.Period, error) {
	var p periods.Period
	err := r.tx.QueryRow(ctx, `SELECT id, code, start_date, end_date, status, closed_at, locked_by, created_at, updated_at
FROM periods WHERE status='OPEN' AND start_date >= $1 ORDER BY start_date ASC LIMIT 1`, date).
		Scan(&p.ID, &p.Code, &p.StartDate, &p.EndDate, &p.Status, &p.ClosedAt, &p.LockedBy, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return periods.Period{}, shared.ErrInvalidPeriod
		}
		return periods.Period{}, err
	}
	return p, nil
}

// Helpers
func nullInt(val int64) any {
	if val == 0 {
		return nil
	}
	return val
}

func nullIntPtr(val *int64) any {
	if val == nil {
		return nil
	}
	if *val == 0 {
		return nil
	}
	return *val
}

func toNumeric(v float64) any {
	return fmt.Sprintf("%.2f", v)
}
