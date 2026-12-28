// Package aging says what customers and suppliers owe on a day, and for how long.
package aging

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Buckets are the open amounts by the days they are overdue, in the currency of the company.
type Buckets struct {
	NotDue, Days30, Days60, Days90, Older float64
	// Unused is money of payments that settles no invoice. It is owed the other way.
	Unused float64
	// Advances is money for which there was no invoice yet. It is on an account of its own, so it is not in the total.
	// Its VAT is on yet another one.
	Advances, AdvancesVAT float64
}

// Bucket is one of them with its name.
type Bucket struct {
	Label  string
	Amount float64
}

// List returns the buckets, the youngest first.
func (b Buckets) List() []Bucket {
	buckets := []Bucket{{"Belum jatuh tempo / Not due", b.NotDue}, {"1–30 hari / days", b.Days30}, {"31–60 hari / days", b.Days60}, {"61–90 hari / days", b.Days90}, {"Lebih dari 90 hari / Over 90 days", b.Older}}
	if b.Unused != 0 {
		buckets = append(buckets, Bucket{"Dana yang belum dipakai / Money not used yet", -b.Unused})
	}
	return buckets
}

// Total is everything that is open, less money that is not used. The control account shows the same.
func (b Buckets) Total() float64 {
	return b.NotDue + b.Days30 + b.Days60 + b.Days90 + b.Older - b.Unused
}

// Receivables is what customers of a company owe at the end of a day. A branch limits it to
// invoices of deliveries from its warehouses.
func Receivables(ctx context.Context, db sqlc.DBTX, companyID int64, branchID *int64, day time.Time) (Buckets, error) {
	return receivables(ctx, db, companyID, branchID, nil, day)
}

// OfCustomer returns what one customer owes a company at the end of a day, in the currency of the company.
func OfCustomer(ctx context.Context, db sqlc.DBTX, companyID, customerID int64, day time.Time) (Buckets, error) {
	return receivables(ctx, db, companyID, nil, &customerID, day)
}

func receivables(ctx context.Context, db sqlc.DBTX, companyID int64, branchID, customerID *int64, day time.Time) (Buckets, error) {
	row, err := sqlc.New(db).OpenReceivables(ctx, sqlc.OpenReceivablesParams{AsOf: date(day), CompanyID: companyID, BranchID: optional(branchID), CustomerID: optional(customerID)})
	open := Buckets{NotDue: row.NotDue, Days30: row.Days30, Days60: row.Days60, Days90: row.Days90, Older: row.Older}
	if err == nil && branchID == nil { // money of customers has no branch
		var money sqlc.UnusedCustomerMoneyRow
		money, err = sqlc.New(db).UnusedCustomerMoney(ctx, sqlc.UnusedCustomerMoneyParams{AsOf: date(day), CompanyID: companyID, CustomerID: optional(customerID)})
		open.Unused, open.Advances, open.AdvancesVAT = money.Amount, money.Advances, money.AdvancesVat
	}
	return open, err
}

// Payables is what a company owes its suppliers at the end of a day. A branch limits it to
// invoices of receipts in its warehouses.
func Payables(ctx context.Context, db sqlc.DBTX, companyID int64, branchID *int64, day time.Time) (Buckets, error) {
	row, err := sqlc.New(db).OpenPayables(ctx, sqlc.OpenPayablesParams{AsOf: date(day), CompanyID: companyID, BranchID: optional(branchID)})
	open := Buckets{NotDue: row.NotDue, Days30: row.Days30, Days60: row.Days60, Days90: row.Days90, Older: row.Older}
	if err == nil && branchID == nil {
		var money sqlc.UnusedSupplierMoneyRow
		money, err = sqlc.New(db).UnusedSupplierMoney(ctx, sqlc.UnusedSupplierMoneyParams{AsOf: date(day), CompanyID: companyID})
		open.Unused, open.Advances, open.AdvancesVAT = money.Amount, money.Advances, money.AdvancesVat
	}
	return open, err
}

func date(day time.Time) pgtype.Date { return pgtype.Date{Time: day, Valid: true} }

func optional(id *int64) pgtype.Int8 {
	if id == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *id, Valid: true}
}
