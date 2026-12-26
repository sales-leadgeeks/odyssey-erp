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
FROM periods WHERE id=ledger_period_of($2,$1::date) AND ledger_period_status(id,ARRAY[$2::bigint])='OPEN'`, date, companyID).
		Scan(&period.ID, &period.Code, &period.StartDate, &period.EndDate, &period.Status, &period.ClosedAt, &period.LockedBy, &period.CreatedAt, &period.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return Period{}, shared.ErrInvalidPeriod
		}
		return Period{}, err
	}
	return period, nil
}

// Hold locks the months of some days, the earliest first. Whoever posts in several of them, and not in their order, does
// it before the first journal: a journal locks its month until the end of the transaction, for all companies.
func Hold(ctx context.Context, tx pgx.Tx, companyID int64, days ...time.Time) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM periods WHERE id IN (SELECT ledger_period_of($1,d) FROM unnest($2::date[]) d) ORDER BY start_date,id FOR UPDATE`, companyID, days)
	return err
}

// HoldLater is Hold for a payment on a day, and for the later days of invoices that it settles: the exchange difference
// is realised there. Mostly there are none, and nothing has to be held.
func HoldLater(ctx context.Context, tx pgx.Tx, companyID int64, paid time.Time, invoiced ...*time.Time) error {
	days := []time.Time{paid}
	for _, day := range invoiced {
		if day != nil && day.After(paid) {
			days = append(days, *day)
		}
	}
	if len(days) == 1 {
		return nil
	}
	return Hold(ctx, tx, companyID, days...)
}
