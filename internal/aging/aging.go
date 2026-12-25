// Package aging says what customers and suppliers owe on a day, and for how long.
package aging

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Buckets are the open amounts by the days they are overdue, in the currency of the company.
type Buckets struct{ NotDue, Days30, Days60, Days90, Older float64 }

// Bucket is one of them with its name.
type Bucket struct {
	Label  string
	Amount float64
}

// List returns the buckets, the youngest first.
func (b Buckets) List() []Bucket {
	return []Bucket{{"Belum jatuh tempo / Not due", b.NotDue}, {"1–30 hari / days", b.Days30}, {"31–60 hari / days", b.Days60}, {"61–90 hari / days", b.Days90}, {"Lebih dari 90 hari / Over 90 days", b.Older}}
}

// Total is everything that is open.
func (b Buckets) Total() float64 { return b.NotDue + b.Days30 + b.Days60 + b.Days90 + b.Older }

// Receivables is what customers of a company owe at the end of a day. A branch limits it to
// invoices of deliveries from its warehouses.
func Receivables(ctx context.Context, db sqlc.DBTX, companyID int64, branchID *int64, day time.Time) (Buckets, error) {
	row, err := sqlc.New(db).OpenReceivables(ctx, sqlc.OpenReceivablesParams{AsOf: date(day), CompanyID: companyID, BranchID: branch(branchID)})
	return Buckets(row), err
}

// Payables is what a company owes its suppliers at the end of a day. A branch limits it to
// invoices of receipts in its warehouses.
func Payables(ctx context.Context, db sqlc.DBTX, companyID int64, branchID *int64, day time.Time) (Buckets, error) {
	row, err := sqlc.New(db).OpenPayables(ctx, sqlc.OpenPayablesParams{AsOf: date(day), CompanyID: companyID, BranchID: branch(branchID)})
	return Buckets(row), err
}

func date(day time.Time) pgtype.Date { return pgtype.Date{Time: day, Valid: true} }

func branch(id *int64) pgtype.Int8 {
	if id == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *id, Valid: true}
}
