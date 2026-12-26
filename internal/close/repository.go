package close

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository persists period close state.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

// NewRepository constructs a Repository using the provided pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// attempts is how often something is tried when others write the same month of the ledger, which all
// companies share.
const attempts = 10

// WithTx executes fn inside a repeatable-read transaction, again if another one was in the way.
func (r *Repository) WithTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	return r.withTx(ctx, pgx.RepeatableRead, fn)
}

func (r *Repository) withTx(ctx context.Context, level pgx.TxIsoLevel, fn func(context.Context, pgx.Tx) error) error {
	if r == nil || r.pool == nil {
		return fmt.Errorf("close: repository not initialised")
	}
	for attempt := 1; ; attempt++ {
		err := r.once(ctx, level, fn)
		if attempt == attempts || !inTheWay(err) {
			return err
		}
		select { // of several that collided, not all come back at the same moment
		case <-ctx.Done():
			return err
		case <-time.After(rand.N(time.Duration(attempt) * 20 * time.Millisecond)):
		}
	}
}

// inTheWay says that somebody else wrote the same month at the same time, and another try finds it.
func inTheWay(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "40001" || pgErr.Code == "40P01" || pgErr.Code == "23505" && pgErr.ConstraintName == "periods_code_key")
}

func (r *Repository) once(ctx context.Context, level pgx.TxIsoLevel, fn func(context.Context, pgx.Tx) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: level})
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	if err = fn(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

// ListPeriods returns paginated periods for a company.
func (r *Repository) ListPeriods(ctx context.Context, companyID int64, limit, offset int) ([]Period, error) {
	rows, err := r.queries.ListPeriods(ctx, sqlc.ListPeriodsParams{
		CompanyID: companyID,
		Limit:     int32(limit),
		Offset:    int32(offset),
	})
	if err != nil {
		return nil, err
	}

	periods := make([]Period, 0, len(rows))
	for _, row := range rows {
		p := Period{
			ID:           row.ID,
			PeriodID:     row.PeriodID,
			CompanyID:    row.CompanyID,
			Name:         row.Name,
			StartDate:    row.StartDate.Time,
			EndDate:      row.EndDate.Time,
			Status:       PeriodStatus(row.Status),
			SoftClosedBy: int8ToPointer(row.SoftClosedBy),
			SoftClosedAt: timeToPointer(row.SoftClosedAt),
			ClosedBy:     int8ToPointer(row.ClosedBy),
			ClosedAt:     timeToPointer(row.ClosedAt),
			LatestRunID:  row.LatestRunID,
			CreatedAt:    row.CreatedAt.Time,
			UpdatedAt:    row.UpdatedAt.Time,
		}
		if len(row.Metadata) > 0 {
			_ = json.Unmarshal(row.Metadata, &p.Metadata)
		}
		periods = append(periods, p)
	}
	return periods, nil
}

// LoadPeriod fetches a period of the company by its accounting_periods.id.
func (r *Repository) LoadPeriod(ctx context.Context, companyID, id int64) (Period, error) {
	row, err := r.queries.LoadPeriod(ctx, sqlc.LoadPeriodParams{CompanyID: companyID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Period{}, ErrPeriodNotFound
		}
		return Period{}, err
	}
	return mapPeriod(row), nil
}

// LoadPeriodForUpdate locks a period row.
// Explicit tx usage requires we use q.WithTx(tx) or create new queries from tx.
func (r *Repository) LoadPeriodForUpdate(ctx context.Context, tx pgx.Tx, companyID, id int64) (Period, error) {
	q := sqlc.New(tx)
	row, err := q.LoadPeriodForUpdate(ctx, sqlc.LoadPeriodForUpdateParams{CompanyID: companyID, ID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return Period{}, ErrPeriodNotFound
	}
	if err != nil {
		return Period{}, err
	}
	return mapPeriodForUpdate(row), nil
}

// InsertPeriod gives a company a closing row for a month of the ledger, which it makes if nobody keeps
// that month yet. In a month that the ledger itself has closed the row is closed, too.
func (r *Repository) InsertPeriod(ctx context.Context, tx pgx.Tx, in CreatePeriodInput) (Period, error) {
	q := sqlc.New(tx)
	start, end := pgtype.Date{Time: in.StartDate, Valid: true}, pgtype.Date{Time: in.EndDate, Valid: true}
	if other, err := q.OtherCalendar(ctx, sqlc.OtherCalendarParams{CompanyID: in.CompanyID, StartDate: start, EndDate: end}); err != nil {
		return Period{}, err
	} else if other {
		return Period{}, ErrOtherCalendar
	}
	month, err := q.InsertLedgerMonth(ctx, sqlc.InsertLedgerMonthParams{Code: in.Name, StartDate: start, EndDate: end})
	if err != nil {
		return Period{}, err
	}
	status := PeriodStatusOpen
	switch month.Status {
	case "LOCKED":
		status = PeriodStatusHardClosed
	case "CLOSED":
		status = PeriodStatusSoftClosed
	}
	metaBytes, _ := json.Marshal(in.Metadata)
	now := time.Now()
	id, err := q.InsertAccountingPeriod(ctx, sqlc.InsertAccountingPeriodParams{
		PeriodID:  month.ID,
		CompanyID: in.CompanyID,
		Name:      in.Name,
		StartDate: start,
		EndDate:   end,
		Status:    sqlc.AccountingPeriodStatus(status),
		Metadata:  metaBytes,
		CreatedAt: pgtype.Timestamptz{Time: now, Valid: true},
		UpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.ConstraintName == "uq_accounting_periods_book" || pgErr.ConstraintName == "uq_accounting_period_name") {
		return Period{}, ErrPeriodOverlap // somebody pressed the button twice
	}
	if err != nil {
		return Period{}, err
	}
	return Period{ID: id, PeriodID: month.ID, CompanyID: in.CompanyID, Name: in.Name, StartDate: in.StartDate, EndDate: in.EndDate, Status: status, Metadata: in.Metadata, CreatedAt: now, UpdatedAt: now}, nil
}

// DeletePeriod removes a month of a company that nothing refers to.
func (r *Repository) DeletePeriod(ctx context.Context, tx pgx.Tx, period Period) error {
	q := sqlc.New(tx)
	if err := shared.Changed(q.TouchLedgerMonth(ctx, sqlc.TouchLedgerMonthParams{ID: period.ID, CompanyID: period.CompanyID})); err != nil { // a posting may be under way
		return err
	}
	used, err := q.PeriodInUse(ctx, sqlc.PeriodInUseParams{ID: period.ID, CompanyID: period.CompanyID})
	if err != nil {
		return err
	}
	if used {
		return ErrPeriodInUse
	}
	if err := q.DeleteAccountingPeriod(ctx, sqlc.DeleteAccountingPeriodParams{ID: period.ID, CompanyID: period.CompanyID}); err != nil {
		return err
	}
	return q.DeleteLedgerMonth(ctx, period.PeriodID)
}

// UpdatePeriodStatus changes the state of a month for its company. Postings that are under way hold the
// month of the ledger; it is written first, so that this waits for them.
func (r *Repository) UpdatePeriodStatus(ctx context.Context, tx pgx.Tx, companyID, periodID int64, status PeriodStatus, actorID int64) error {
	q := sqlc.New(tx)
	if err := shared.Changed(q.TouchLedgerMonth(ctx, sqlc.TouchLedgerMonthParams{ID: periodID, CompanyID: companyID})); err != nil {
		return err
	}
	return shared.Changed(q.UpdateAccountingPeriodStatus(ctx, sqlc.UpdateAccountingPeriodStatusParams{
		CompanyID:    companyID,
		ID:           periodID,
		Status:       sqlc.AccountingPeriodStatus(status),
		SoftClosedBy: int8FromInt64(actorID),
	}))
}

// PeriodRangeConflict reports whether a company already has a period overlapping the provided range.
func (r *Repository) PeriodRangeConflict(ctx context.Context, companyID int64, startDate, endDate time.Time) (bool, error) {
	_, err := r.queries.PeriodRangeConflict(ctx, sqlc.PeriodRangeConflictParams{
		CompanyID:   companyID,
		Daterange:   pgtype.Date{Time: startDate, Valid: true},
		Daterange_2: pgtype.Date{Time: endDate, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// PeriodHasActiveRun returns true when a period already has an in-progress run.
func (r *Repository) PeriodHasActiveRun(ctx context.Context, tx pgx.Tx, companyID, periodID int64) (bool, error) {
	q := sqlc.New(tx)
	_, err := q.PeriodHasActiveRun(ctx, sqlc.PeriodHasActiveRunParams{PeriodID: periodID, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// InsertCloseRun creates a new close run row.
func (r *Repository) InsertCloseRun(ctx context.Context, tx pgx.Tx, in StartCloseRunInput) (CloseRun, error) {
	q := sqlc.New(tx)
	row, err := q.InsertCloseRun(ctx, sqlc.InsertCloseRunParams{
		CompanyID: in.CompanyID,
		PeriodID:  in.PeriodID,
		CreatedBy: in.ActorID,
		Notes:     pgtype.Text{String: in.Notes, Valid: true},
	})
	if err = openRunError(err); err != nil {
		return CloseRun{}, err
	}

	return CloseRun{
		ID:          row.ID,
		CompanyID:   row.CompanyID,
		PeriodID:    row.PeriodID,
		Status:      RunStatus(row.Status),
		CreatedBy:   row.CreatedBy,
		CreatedAt:   row.CreatedAt.Time,
		CompletedAt: timeToPointer(row.CompletedAt),
		Notes:       row.Notes.String,
	}, nil
}

// InsertChecklistItems seeds checklist entries for a run.
func (r *Repository) InsertChecklistItems(ctx context.Context, tx pgx.Tx, runID int64, defs []ChecklistDefinition) ([]ChecklistItem, error) {
	q := sqlc.New(tx)
	var items []ChecklistItem
	for _, def := range defs {
		row, err := q.InsertChecklistItem(ctx, sqlc.InsertChecklistItemParams{
			PeriodCloseRunID: runID,
			Code:             def.Code,
			Label:            def.Label,
		})
		if err != nil {
			return nil, err
		}
		items = append(items, mapChecklistItem(row))
	}
	return items, nil
}

// LoadCloseRun fetches a run without checklist details.
func (r *Repository) LoadCloseRun(ctx context.Context, companyID, id int64) (CloseRun, error) {
	row, err := r.queries.LoadCloseRun(ctx, sqlc.LoadCloseRunParams{CompanyID: companyID, ID: id})
	if err != nil {
		return CloseRun{}, err
	}
	return mapRun(row), nil
}

// LoadCloseRunForUpdate locks the run row for state transitions.
func (r *Repository) LoadCloseRunForUpdate(ctx context.Context, tx pgx.Tx, companyID, id int64) (CloseRun, error) {
	q := sqlc.New(tx)
	row, err := q.LoadCloseRunForUpdate(ctx, sqlc.LoadCloseRunForUpdateParams{CompanyID: companyID, ID: id})
	if err != nil {
		return CloseRun{}, err
	}
	return mapRunForUpdate(row), nil
}

// LoadCloseRunWithChecklist returns a run with checklist items.
func (r *Repository) LoadCloseRunWithChecklist(ctx context.Context, companyID, id int64) (CloseRun, error) {
	run, err := r.LoadCloseRun(ctx, companyID, id)
	if err != nil {
		return CloseRun{}, err
	}

	itemsRows, err := r.queries.ListChecklistItems(ctx, id)
	if err != nil {
		return CloseRun{}, err
	}

	items := make([]ChecklistItem, len(itemsRows))
	for i, row := range itemsRows {
		items[i] = mapChecklistItem(row)
	}
	run.Checklist = items
	return run, nil
}

// UpdateChecklistStatus updates a checklist item state.
func (r *Repository) UpdateChecklistStatus(ctx context.Context, tx pgx.Tx, in ChecklistUpdateInput) (ChecklistItem, error) {
	q := sqlc.New(tx)
	row, err := q.UpdateChecklistStatus(ctx, sqlc.UpdateChecklistStatusParams{
		ID:      in.ItemID,
		Status:  sqlc.PeriodCloseChecklistStatus(in.Status),
		Comment: in.Comment,
	})
	if err != nil {
		return ChecklistItem{}, err
	}
	return mapChecklistItem(row), nil
}

// LockChecklistItemRun returns the owning run id while locking the checklist row.
func (r *Repository) LockChecklistItemRun(ctx context.Context, tx pgx.Tx, itemID int64) (int64, error) {
	q := sqlc.New(tx)
	return q.LockChecklistItemRun(ctx, itemID)
}

// ChecklistCompletionState returns whether all checklist tasks are in a terminal state.
func (r *Repository) ChecklistCompletionState(ctx context.Context, tx pgx.Tx, runID int64) (bool, error) {
	q := sqlc.New(tx)
	pending, err := q.CountPendingChecklistItems(ctx, runID)
	if err != nil {
		return false, err
	}
	return pending == 0, nil
}

// ResetChecklist returns every item of a run to PENDING.
func (r *Repository) ResetChecklist(ctx context.Context, tx pgx.Tx, runID int64) error {
	return sqlc.New(tx).ResetCloseRunChecklist(ctx, runID)
}

// CancelOtherRuns cancels every run of the period but the one given.
func (r *Repository) CancelOtherRuns(ctx context.Context, tx pgx.Tx, companyID, periodID, runID int64) (int64, error) {
	return sqlc.New(tx).CancelOtherCloseRuns(ctx, sqlc.CancelOtherCloseRunsParams{CompanyID: companyID, PeriodID: periodID, RunID: runID})
}

// CancelRun marks a run cancelled and keeps the reason with its notes.
func (r *Repository) CancelRun(ctx context.Context, tx pgx.Tx, companyID, runID int64, reason string) error {
	return sqlc.New(tx).CancelCloseRun(ctx, sqlc.CancelCloseRunParams{ID: runID, CompanyID: companyID, Reason: reason})
}

// UpdateRunStatus sets the run status and completion timestamp.
func (r *Repository) UpdateRunStatus(ctx context.Context, tx pgx.Tx, companyID, runID int64, status RunStatus) error {
	q := sqlc.New(tx)
	return openRunError(shared.Changed(q.UpdateRunStatus(ctx, sqlc.UpdateRunStatusParams{
		CompanyID: companyID,
		ID:        runID,
		Status:    sqlc.PeriodCloseRunStatus(status),
	})))
}

// openRunError names the refusal of a second open run for a period.
func openRunError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "uq_period_close_runs_open" {
		return ErrActiveRunExists
	}
	return err
}

// Mappers

func mapPeriod(row sqlc.LoadPeriodRow) Period {
	p := Period{
		ID:           row.ID,
		PeriodID:     row.PeriodID,
		CompanyID:    row.CompanyID,
		Name:         row.Name,
		StartDate:    row.StartDate.Time,
		EndDate:      row.EndDate.Time,
		Status:       PeriodStatus(row.Status),
		SoftClosedBy: int8ToPointer(row.SoftClosedBy),
		SoftClosedAt: timeToPointer(row.SoftClosedAt),
		ClosedBy:     int8ToPointer(row.ClosedBy),
		ClosedAt:     timeToPointer(row.ClosedAt),
		LatestRunID:  row.LatestRunID,
		CreatedAt:    row.CreatedAt.Time,
		UpdatedAt:    row.UpdatedAt.Time,
	}
	if len(row.Metadata) > 0 {
		_ = json.Unmarshal(row.Metadata, &p.Metadata)
	}
	return p
}

func mapPeriodForUpdate(row sqlc.LoadPeriodForUpdateRow) Period {
	p := Period{
		ID:           row.ID,
		PeriodID:     row.PeriodID,
		CompanyID:    row.CompanyID,
		Name:         row.Name,
		StartDate:    row.StartDate.Time,
		EndDate:      row.EndDate.Time,
		Status:       PeriodStatus(row.Status),
		SoftClosedBy: int8ToPointer(row.SoftClosedBy),
		SoftClosedAt: timeToPointer(row.SoftClosedAt),
		ClosedBy:     int8ToPointer(row.ClosedBy),
		ClosedAt:     timeToPointer(row.ClosedAt),
		LatestRunID:  row.LatestRunID,
		CreatedAt:    row.CreatedAt.Time,
		UpdatedAt:    row.UpdatedAt.Time,
	}
	if len(row.Metadata) > 0 {
		_ = json.Unmarshal(row.Metadata, &p.Metadata)
	}
	return p
}

func mapRun(row sqlc.LoadCloseRunRow) CloseRun {
	return CloseRun{
		ID:          row.ID,
		CompanyID:   row.CompanyID,
		PeriodID:    row.PeriodID,
		Status:      RunStatus(row.Status),
		CreatedBy:   row.CreatedBy,
		CreatedAt:   row.CreatedAt.Time,
		CompletedAt: timeToPointer(row.CompletedAt),
		Notes:       row.Notes.String,
	}
}

func mapRunForUpdate(row sqlc.LoadCloseRunForUpdateRow) CloseRun {
	return CloseRun{
		ID:          row.ID,
		CompanyID:   row.CompanyID,
		PeriodID:    row.PeriodID,
		Status:      RunStatus(row.Status),
		CreatedBy:   row.CreatedBy,
		CreatedAt:   row.CreatedAt.Time,
		CompletedAt: timeToPointer(row.CompletedAt),
		Notes:       row.Notes.String,
	}
}

func mapChecklistItem(row sqlc.PeriodCloseChecklistItem) ChecklistItem {
	return ChecklistItem{
		ID:          row.ID,
		RunID:       row.PeriodCloseRunID,
		Code:        row.Code,
		Label:       row.Label,
		Status:      ChecklistStatus(row.Status),
		AssignedTo:  int8ToPointer(row.AssignedTo),
		CompletedAt: timeToPointer(row.CompletedAt),
		Comment:     row.Comment.String,
		CreatedAt:   row.CreatedAt.Time,
		UpdatedAt:   row.UpdatedAt.Time,
	}
}

// Helpers

func int8ToPointer(i pgtype.Int8) *int64 {
	if !i.Valid {
		return nil
	}
	v := i.Int64
	return &v
}

func int8FromInt64(i int64) pgtype.Int8 {
	if i == 0 {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: i, Valid: true}
}

func timeToPointer(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}
