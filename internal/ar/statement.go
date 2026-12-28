package ar

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// StatementCustomer is a customer that a statement can be about.
type StatementCustomer struct {
	ID         int64
	Code, Name string
}

// StatementKind is what an entry of a statement is.
type StatementKind int32

// The kinds, in the order in which they are listed within a day.
const (
	StatementInvoice StatementKind = iota + 1
	StatementCreditNote
	StatementPayment
	StatementReversal
	StatementVoid
	StatementRefund
	StatementAdvance
)

// Label names the kind.
func (k StatementKind) Label() string {
	switch k {
	case StatementInvoice:
		return "Faktur / Invoice"
	case StatementCreditNote:
		return "Nota kredit / Credit note"
	case StatementPayment:
		return "Pembayaran / Payment"
	case StatementReversal:
		return "Pembalikan pembayaran / Payment reversed"
	case StatementVoid:
		return "Faktur dibatalkan / Invoice voided"
	case StatementRefund:
		return "Dana dikembalikan / Money paid back"
	case StatementAdvance:
		return "Uang muka / Advance"
	}
	return ""
}

// StatementEntry is an invoice, which adds to what is owed, or a payment or credit note,
// which is below zero. Balance is what is owed after it.
type StatementEntry struct {
	Day             time.Time
	Kind            StatementKind
	Number          string
	InvoiceID       int64
	AdvanceID       int64 // when an advance came
	Amount, Balance float64
}

// Statement is what happened between a company and a customer in one currency.
type Statement struct {
	Currency         string
	Opening, Closing float64
	Advances         float64 // of the balance at the end: paid before there is an invoice, and not used yet
	Entries          []StatementEntry
}

// StatementCustomers lists the customers of a company.
func (r *Repository) StatementCustomers(ctx context.Context, companyID int64) ([]StatementCustomer, error) {
	rows, err := sqlc.New(r.pool).ARStatementCustomers(ctx, companyID)
	if err != nil {
		return nil, err
	}
	customers := make([]StatementCustomer, len(rows))
	for i, row := range rows {
		customers[i] = StatementCustomer(row)
	}
	return customers, nil
}

// Statements returns the statements of a customer of a company over some days, one for each currency.
func (r *Repository) Statements(ctx context.Context, companyID, customerID int64, from, to time.Time) ([]Statement, error) {
	rows, err := sqlc.New(r.pool).ARStatement(ctx, sqlc.ARStatementParams{CustomerID: customerID, CompanyID: pgtype.Int8{Int64: companyID, Valid: true}, FromDate: pgtype.Date{Time: from, Valid: true}, ToDate: pgtype.Date{Time: to, Valid: true}})
	if err != nil {
		return nil, err
	}
	var statements []Statement
	for _, row := range rows {
		if row.Kind == 0 { // the first of its currency
			statements = append(statements, Statement{Currency: row.Currency, Opening: row.Balance, Closing: row.Balance})
			continue
		}
		s := &statements[len(statements)-1]
		s.Closing = row.Balance
		entry := StatementEntry{Day: row.Day.Time, Kind: StatementKind(row.Kind), Number: row.Number, InvoiceID: row.InvoiceID, Amount: row.Amount, Balance: row.Balance}
		if entry.Kind == StatementAdvance {
			entry.AdvanceID = row.ID
		}
		s.Entries = append(s.Entries, entry)
	}
	advances, err := sqlc.New(r.pool).ARStatementAdvances(ctx, sqlc.ARStatementAdvancesParams{ToDate: pgtype.Date{Time: to, Valid: true}, CompanyID: companyID, CustomerID: customerID})
	if err != nil {
		return nil, err
	}
	for _, advance := range advances {
		for i := range statements {
			if statements[i].Currency == advance.Currency {
				statements[i].Advances = advance.Amount
			}
		}
	}
	return statements, nil
}

// StatementCustomers lists the customers of companyID.
func (s *Service) StatementCustomers(ctx context.Context, companyID int64) ([]StatementCustomer, error) {
	return s.repo.StatementCustomers(ctx, companyID)
}

// Statements returns the statements of a customer of companyID. A customer of another
// company is not found.
func (s *Service) Statements(ctx context.Context, companyID, customerID int64, from, to time.Time) ([]Statement, error) {
	owner, err := s.repo.CustomerCompanyID(ctx, customerID)
	if err != nil {
		return nil, err
	}
	if owner != companyID {
		return nil, ErrCustomerNotFound
	}
	return s.repo.Statements(ctx, companyID, customerID, from, to)
}
