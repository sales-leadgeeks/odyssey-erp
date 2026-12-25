package periods

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

type Repository interface {
	FindOpenPeriodByDate(ctx context.Context, companyID int64, date time.Time) (Period, error)
	// Additional methods can be added as needed
}

type db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type repository struct {
	db db
}

func NewRepository(db db) Repository {
	return &repository{db: db}
}

// OnTx returns the repository reading on the transaction.
func (r *repository) OnTx(tx pgx.Tx) Repository { return &repository{db: tx} }

// FindOpenPeriodByDate returns the month of a date if the company has not closed it.
func (r *repository) FindOpenPeriodByDate(ctx context.Context, companyID int64, date time.Time) (Period, error) {
	var period Period
	err := r.db.QueryRow(ctx, `SELECT id, code, start_date, end_date, status, closed_at, locked_by, created_at, updated_at
FROM periods WHERE $1 BETWEEN start_date AND end_date AND ledger_period_status(id,ARRAY[$2::bigint])='OPEN' ORDER BY start_date LIMIT 1`, date, companyID).
		Scan(&period.ID, &period.Code, &period.StartDate, &period.EndDate, &period.Status, &period.ClosedAt, &period.LockedBy, &period.CreatedAt, &period.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Period{}, shared.ErrInvalidPeriod
		}
		return Period{}, err
	}
	return period, nil
}
