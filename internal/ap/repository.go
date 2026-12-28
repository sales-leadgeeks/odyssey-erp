package ap

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Repository defines AP data access.
type Repository interface {
	WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error

	// GetAPInvoice finds an invoice of the company, ErrInvoiceNotFound otherwise.
	GetAPInvoice(ctx context.Context, companyID, id int64) (APInvoice, error)
	GetAPInvoiceWithDetails(ctx context.Context, companyID, id int64) (APInvoiceWithDetails, error)
	// CompanyOfAPInvoice is for tasks that name the invoice only.
	CompanyOfAPInvoice(ctx context.Context, id int64) (int64, error)
	ListAPInvoices(ctx context.Context, req ListAPInvoicesRequest) ([]APInvoice, error)
	// Aging is what a company owes its suppliers at the end of a day.
	Aging(ctx context.Context, companyID int64, day time.Time) (aging.Buckets, error)

	ListAPPayments(ctx context.Context, companyID int64) ([]APPayment, error)
	// PaymentInCompany reports whether a payment settles an invoice of the
	// company, or is on account with one of its suppliers.
	GetAPPaymentWithDetails(ctx context.Context, companyID, id int64) (APPaymentWithDetails, error)

	CreateAPDebitNotesFromReturn(ctx context.Context, input CreateAPDebitNoteFromReturnInput) ([]APDebitNote, error)
	GetAPDebitNote(ctx context.Context, companyID, id int64) (*APDebitNote, error)
	GetAPDebitNoteWithDetails(ctx context.Context, companyID, id int64) (*APDebitNoteWithDetails, error)
	ListAPDebitNotes(ctx context.Context, req ListAPDebitNotesRequest) ([]APDebitNote, error)
	PostAPDebitNote(ctx context.Context, companyID, id, invoiceID, postedBy int64, amount, net float64, untax func(ctx context.Context, tx pgx.Tx, net fx.Decimal) error, free Freer, journal func(context.Context, pgx.Tx) error) error
	VoidAPDebitNote(ctx context.Context, companyID, id, voidedBy int64, reason string) error

	// Q1 Additions
	CheckDuplicateInvoice(ctx context.Context, companyID, supplierID int64, docNumber string) (bool, error)

	// Q2 Additions
	GetActiveMatchingPolicy(ctx context.Context, companyID, supplierID, categoryID *int64) (*MatchingPolicy, error)
	// OrderFacts returns the lines of an order by id, with what has come and was billed.
	// FreightFacts are the freight charges that an invoice is for, as orders of one piece each.
	FreightFacts(ctx context.Context, companyID, invoiceID int64) (map[int64]OrderFact, error)
	OrderFacts(ctx context.Context, poID int64) (map[int64]OrderFact, error)
	// BilledUnits returns by line in which units an invoice can be written.
	BilledUnits(ctx context.Context, companyID, invoiceID int64) (map[int64]LineUnits, error)
	ListMatchingPolicies(ctx context.Context, companyID int64) ([]MatchingPolicy, error)
	// SuppliersOf lists the suppliers that a company may choose, by name.
	SuppliersOf(ctx context.Context, companyID int64) ([]SupplierChoice, error)
	// Standing returns what the last comparison of an invoice is worth, nil if there is none.
	Standing(ctx context.Context, companyID, invoiceID int64) (*Standing, error)
	// FilledInBy returns who has changed what an invoice bills.
	FilledInBy(ctx context.Context, companyID *int64, invoiceID int64) ([]int64, error)

	// Q3 Additions
	GetAPException(ctx context.Context, id int64) (APException, error)
	ListAPExceptions(ctx context.Context, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error)
	GetAPExceptionForCompany(ctx context.Context, companyID, id int64) (APException, error)
	ListAPExceptionsForCompany(ctx context.Context, companyID int64, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error)
	ListAPExceptionResolutionEventsForCompany(ctx context.Context, companyID, exceptionID int64) ([]APExceptionResolutionEvent, error)
	GetLatestMatchingRun(ctx context.Context, invoiceID int64) (*MatchingRun, error)

	// Worker idempotency (rc.9)
	// AcquireProcessingLock takes a non-blocking, transaction-scoped advisory
	// lock that serializes ProcessInvoice per invoice. acquired=false means
	// another worker holds it. release must be called when acquired is true.
	AcquireProcessingLock(ctx context.Context, invoiceID int64) (release func(), acquired bool, err error)
	// ExceptionExists reports whether an exception of exceptionType exists for
	// the invoice and matching run (nil matches a NULL run), in any status.
	ExceptionExists(ctx context.Context, invoiceID int64, matchingRunID *int64, exceptionType string) (bool, error)
}

// TxRepository defines operations within a transaction.
type TxRepository interface {
	CreateAPInvoice(ctx context.Context, input CreateAPInvoiceInput) (int64, error)
	CreateAPInvoiceLine(ctx context.Context, input CreateAPInvoiceLineInput, invoiceID int64) error
	UpdateAPStatus(ctx context.Context, companyID, id int64, status APInvoiceStatus) error
	PostAPInvoice(ctx context.Context, input PostAPInvoiceInput) error
	VoidAPInvoice(ctx context.Context, input VoidAPInvoiceInput) error

	// LockInvoices locks the invoices in id order and returns their status and
	// what is still open after payments and debit notes, read under the lock.
	// Whatever pays, credits or voids an invoice starts with it.
	LockInvoices(ctx context.Context, ids []int64) (map[int64]LockedInvoice, error)
	// PGXTx is the transaction, for the ledger and the audit log.
	PGXTx() pgx.Tx

	CreateAPPayment(ctx context.Context, input CreateAPPaymentInput) (int64, error)
	CreatePaymentAllocation(ctx context.Context, input PaymentAllocationInput, paymentID int64) error

	// HoldOrder makes the bills of an order wait for each other, so that a receipt gets one bill (BilledByReceipt).
	// FactsOfOrder counts what is posted: two drafts for a whole order are possible, and the comparison with the order
	// holds the second back.
	HoldOrder(ctx context.Context, companyID, poID int64) error
	// HoldFreight locks posted freight charges and returns them, those included that an invoice is for already.
	HoldFreight(ctx context.Context, companyID int64, ids []int64) ([]FreightCharge, error)
	BilledByReceipt(ctx context.Context, grnID int64) (bool, error)
	FactsOfOrder(ctx context.Context, poID int64) (map[int64]OrderFact, error)

	// Helper for generating numbers
	GenerateAPInvoiceNumber(ctx context.Context, companyID int64) (string, error)
	GenerateAPPaymentNumber(ctx context.Context, companyID int64) (string, error)

	// Q2 Additions
	CreateMatchingRun(ctx context.Context, run MatchingRun) (int64, error)
	CreateMatchingRunLine(ctx context.Context, line MatchingRunLine) error
	CloseSupersededExceptions(ctx context.Context, invoiceID int64, actorID *int64) error
	// HoldForPosting locks an invoice and its order until the transaction ends, and returns
	// what its last comparison is worth under these locks.
	HoldForPosting(ctx context.Context, companyID, invoiceID int64) (APInvoiceStatus, *Standing, error)
	SaveBill(ctx context.Context, in BilledInvoice, supplierID int64, lines map[int64]amounts, sum amounts) error
	CreateMatchingPolicy(ctx context.Context, in PolicyInput) (int64, error)
	EndMatchingPolicy(ctx context.Context, companyID, id int64) (bool, error)

	// Q3 Additions
	CreateAPException(ctx context.Context, exc APException) (int64, error)
	UpdateAPExceptionStatus(ctx context.Context, id int64, status string, resolvedBy *int64) error
	UpdateAPExceptionStatusForCompany(ctx context.Context, companyID, id int64, status string, resolvedBy *int64) error
	ResolveAPExceptionForCompany(ctx context.Context, companyID, id int64, status string, resolvedBy int64, comment string) error
}

// Ensure implementation
var _ Repository = (*pgRepository)(nil)
var _ TxRepository = (*pgTxRepository)(nil)

type pgRepository struct {
	pool *pgxpool.Pool
	q    *sqlc.Queries
}

func NewRepository(pool *pgxpool.Pool) Repository {
	return &pgRepository{
		pool: pool,
		q:    sqlc.New(pool),
	}
}

func (r *pgRepository) WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	qTx := r.q.WithTx(tx)
	txRepo := &pgTxRepository{q: qTx, tx: tx}

	if err := fn(ctx, txRepo); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

func (r *pgRepository) PostAPInvoiceWithValuation(ctx context.Context, input PostAPInvoiceInput, v APInvoiceValuation) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var status string
	if err = tx.QueryRow(ctx, `SELECT status FROM ap_invoices WHERE id=$1 FOR UPDATE`, input.InvoiceID).Scan(&status); err != nil {
		return err
	}
	if status != string(APStatusDraft) {
		return ErrInvalidStatus
	}
	_, err = tx.Exec(ctx, `UPDATE ap_invoices SET original_currency_amount=$2, base_currency=$3, base_amount=$4, fx_rate=$5, fx_rate_date=$6, fx_rate_source=$7, fx_rate_locked_at=$8, status='POSTED', posted_at=NOW(), posted_by=$9, updated_at=NOW() WHERE id=$1`, input.InvoiceID, v.OriginalAmount.String(), v.BaseCurrency, v.BaseAmount.String(), v.Rate.String(), v.RateDate, v.Source, v.LockedAt, input.PostedBy)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *pgRepository) CheckDuplicateInvoice(ctx context.Context, companyID, supplierID int64, docNumber string) (bool, error) {
	_, err := r.q.CheckDuplicateInvoice(ctx, sqlc.CheckDuplicateInvoiceParams{
		CompanyID:              companyID,
		SupplierID:             supplierID,
		SupplierDocumentNumber: toNullString(&docNumber),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *pgRepository) GetActiveMatchingPolicy(ctx context.Context, companyID, supplierID, categoryID *int64) (*MatchingPolicy, error) {
	pol, err := r.q.GetActiveMatchingPolicy(ctx, sqlc.GetActiveMatchingPolicyParams{
		CompanyID:  toNullInt64(companyID),
		SupplierID: toNullInt64(supplierID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrMatchingPolicyNotFound
		}
		return nil, err
	}
	return &MatchingPolicy{
		ID:                  pol.ID,
		Name:                pol.Name,
		CompanyID:           toInt64Ptr(pol.CompanyID),
		SupplierID:          toInt64Ptr(pol.SupplierID),
		CategoryID:          toInt64Ptr(pol.CategoryID),
		QtyTolerancePct:     numericToFloat(pol.QtyTolerancePct),
		PriceTolerancePct:   numericToFloat(pol.PriceTolerancePct),
		TaxTolerancePct:     numericToFloat(pol.TaxTolerancePct),
		FreightTolerancePct: numericToFloat(pol.FreightTolerancePct),
		TotalToleranceAmt:   numericToFloat(pol.TotalToleranceAmt),
		RequireReceipt:      pol.RequireReceipt,
		AutoPost:            pol.AutoPost,
	}, nil
}

func (r *pgRepository) OrderFacts(ctx context.Context, poID int64) (map[int64]OrderFact, error) {
	return orderFacts(ctx, r.q, poID)
}

func (tx *pgTxRepository) FactsOfOrder(ctx context.Context, poID int64) (map[int64]OrderFact, error) {
	return orderFacts(ctx, tx.q, poID)
}

// BilledUnits implements Repository.
func (r *pgRepository) BilledUnits(ctx context.Context, companyID, invoiceID int64) (map[int64]LineUnits, error) {
	rows, err := r.q.UnitsOfInvoice(ctx, sqlc.UnitsOfInvoiceParams{InvoiceID: invoiceID, CompanyID: companyID})
	of := map[int64]LineUnits{}
	for _, row := range rows {
		line := of[row.ID]
		line.Base = row.Base
		if row.UnitID != 0 {
			line.Further = append(line.Further, units.Unit{ID: row.UnitID, Name: row.Unit, Num: row.Num, Den: row.Den})
		}
		of[row.ID] = line
	}
	return of, err
}

func orderFacts(ctx context.Context, q *sqlc.Queries, poID int64) (map[int64]OrderFact, error) {
	rows, err := q.GetOrderFacts(ctx, poID)
	if err != nil {
		return nil, err
	}
	facts := make(map[int64]OrderFact, len(rows))
	for _, row := range rows {
		fact := OrderFact{POLineID: row.PoLineID, ProductID: row.ProductID, Product: row.Product, Service: row.IsService, Unit: units.Unit{ID: row.UnitID, Name: row.Unit, Num: row.Num, Den: row.Den}}
		texts := []string{row.Price, row.TaxPct, row.Ordered, row.Received, row.Billed, row.LineOrdered, row.LineBilled, row.UnitPrice, row.LineValue}
		for i, value := range []*fx.Decimal{&fact.Price, &fact.TaxPct, &fact.Ordered, &fact.Received, &fact.Billed, &fact.LineOrdered, &fact.LineBilled, &fact.UnitPrice, &fact.LineValue} {
			if *value, err = fx.ParseDecimal(texts[i]); err != nil {
				return nil, fmt.Errorf("ap: line %d of order %d: %w", row.PoLineID, poID, err)
			}
		}
		facts[row.PoLineID] = fact
	}
	return facts, nil
}

func (r *pgRepository) ListMatchingPolicies(ctx context.Context, companyID int64) ([]MatchingPolicy, error) {
	rows, err := r.q.ListMatchingPolicies(ctx, companyID)
	if err != nil {
		return nil, err
	}
	policies := make([]MatchingPolicy, len(rows))
	for i, row := range rows {
		policies[i] = MatchingPolicy{ID: row.ID, Name: row.Name, CompanyID: toInt64Ptr(row.CompanyID), SupplierID: toInt64Ptr(row.SupplierID), SupplierName: row.SupplierName,
			QtyTolerancePct: numericToFloat(row.QtyTolerancePct), PriceTolerancePct: numericToFloat(row.PriceTolerancePct), TaxTolerancePct: numericToFloat(row.TaxTolerancePct), TotalToleranceAmt: numericToFloat(row.TotalToleranceAmt),
			RequireReceipt: row.RequireReceipt, AutoPost: row.AutoPost, EffectiveFrom: row.EffectiveFrom.Time}
		if row.EffectiveTo.Valid {
			policies[i].EffectiveTo = &row.EffectiveTo.Time
		}
	}
	return policies, nil
}

func (r *pgRepository) SuppliersOf(ctx context.Context, companyID int64) ([]SupplierChoice, error) {
	rows, err := r.q.SuppliersOfCompany(ctx, companyID)
	if err != nil {
		return nil, err
	}
	suppliers := make([]SupplierChoice, len(rows))
	for i, row := range rows {
		suppliers[i] = SupplierChoice(row)
	}
	return suppliers, nil
}

func (r *pgRepository) Standing(ctx context.Context, companyID, invoiceID int64) (*Standing, error) {
	return standing(r.q.MatchingStanding(ctx, sqlc.MatchingStandingParams{CompanyID: companyID, InvoiceID: invoiceID}))
}

func standing(row sqlc.MatchingStandingRow, err error) (*Standing, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := &Standing{RunID: row.RunID, Status: row.Status, Automatic: row.ActionRecommended == "AUTO_POST", Describes: row.Describes, Moved: row.Moved || !row.PolicyCounts, MoreArrived: row.MoreArrived, Accepted: row.Accepted}
	if s.Total, err = fx.ParseDecimal(row.Total); err != nil {
		return nil, err
	}
	s.Tax, err = fx.ParseDecimal(row.TaxAmount)
	return s, err
}

func (r *pgRepository) FilledInBy(ctx context.Context, companyID *int64, invoiceID int64) ([]int64, error) {
	return r.q.FilledInBy(ctx, sqlc.FilledInByParams{ID: invoiceID, CompanyID: toNullInt64(companyID)})
}

func (r *pgRepository) GetAPException(ctx context.Context, id int64) (APException, error) {
	row, err := r.q.GetAPException(ctx, id)
	if err != nil {
		return APException{}, err
	}
	return mapAPException(row), nil
}

func (r *pgRepository) GetAPExceptionForCompany(ctx context.Context, companyID, id int64) (APException, error) {
	if companyID <= 0 {
		return APException{}, ErrExceptionCompanyScopeRequired
	}
	row, err := r.q.GetAPExceptionForCompany(ctx, sqlc.GetAPExceptionForCompanyParams{
		CompanyID:   companyID,
		ExceptionID: id,
	})
	if err != nil {
		return APException{}, err
	}
	return mapAPException(row), nil
}

func mapAPException(row sqlc.ApException) APException {
	var sla *time.Time
	if row.SlaDueAt.Valid {
		sla = &row.SlaDueAt.Time
	}
	var resolvedAt *time.Time
	if row.ResolvedAt.Valid {
		resolvedAt = &row.ResolvedAt.Time
	}
	return APException{
		ID:              row.ID,
		APInvoiceID:     row.ApInvoiceID,
		APMatchingRunID: toInt64Ptr(row.ApMatchingRunID),
		ExceptionType:   row.ExceptionType,
		Severity:        row.Severity,
		Status:          row.Status,
		OwnerID:         toInt64Ptr(row.OwnerID),
		SLADueAt:        sla,
		Reason:          row.Reason,
		Evidence:        toStringPtr(row.Evidence),
		Comments:        row.Comments,
		CreatedAt:       row.CreatedAt.Time,
		UpdatedAt:       row.UpdatedAt.Time,
		ResolvedAt:      resolvedAt,
		ResolvedBy:      toInt64Ptr(row.ResolvedBy),
	}
}

func (r *pgRepository) ListAPExceptions(ctx context.Context, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error) {
	rows, err := r.q.ListAPExceptions(ctx, sqlc.ListAPExceptionsParams{
		Column1: status,
		Column2: ownerID,
		Column3: invoiceID,
		Limit:   int32(limit),
		Offset:  int32(offset),
	})
	if err != nil {
		return nil, err
	}
	var res []APException
	for _, row := range rows {
		var sla *time.Time
		if row.SlaDueAt.Valid {
			sla = &row.SlaDueAt.Time
		}
		var resolvedAt *time.Time
		if row.ResolvedAt.Valid {
			resolvedAt = &row.ResolvedAt.Time
		}
		res = append(res, APException{
			ID:              row.ID,
			APInvoiceID:     row.ApInvoiceID,
			APMatchingRunID: toInt64Ptr(row.ApMatchingRunID),
			ExceptionType:   row.ExceptionType,
			Severity:        row.Severity,
			Status:          row.Status,
			OwnerID:         toInt64Ptr(row.OwnerID),
			SLADueAt:        sla,
			Reason:          row.Reason,
			Evidence:        toStringPtr(row.Evidence),
			Comments:        row.Comments,
			CreatedAt:       row.CreatedAt.Time,
			UpdatedAt:       row.UpdatedAt.Time,
			ResolvedAt:      resolvedAt,
			ResolvedBy:      toInt64Ptr(row.ResolvedBy),
		})
	}
	return res, nil
}

func (r *pgRepository) ListAPExceptionsForCompany(ctx context.Context, companyID int64, status string, ownerID, invoiceID int64, limit, offset int) ([]APException, error) {
	if companyID <= 0 {
		return nil, ErrExceptionCompanyScopeRequired
	}
	rows, err := r.q.ListAPExceptionsForCompany(ctx, sqlc.ListAPExceptionsForCompanyParams{
		CompanyID:  companyID,
		Status:     status,
		OwnerID:    ownerID,
		InvoiceID:  invoiceID,
		PageLimit:  int32(limit),
		PageOffset: int32(offset),
	})
	if err != nil {
		return nil, err
	}
	res := make([]APException, 0, len(rows))
	for _, row := range rows {
		res = append(res, mapAPException(row))
	}
	return res, nil
}

func (r *pgRepository) ListAPExceptionResolutionEventsForCompany(ctx context.Context, companyID, exceptionID int64) ([]APExceptionResolutionEvent, error) {
	if companyID <= 0 {
		return nil, ErrExceptionCompanyScopeRequired
	}
	rows, err := r.q.ListAPExceptionResolutionEventsForCompany(ctx, sqlc.ListAPExceptionResolutionEventsForCompanyParams{
		CompanyID:   companyID,
		ExceptionID: exceptionID,
	})
	if err != nil {
		return nil, err
	}
	events := make([]APExceptionResolutionEvent, 0, len(rows))
	for _, row := range rows {
		events = append(events, mapAPExceptionResolutionEvent(row))
	}
	return events, nil
}

func mapAPExceptionResolutionEvent(row sqlc.ApExceptionResolutionEvent) APExceptionResolutionEvent {
	return APExceptionResolutionEvent{
		ID:            row.ID,
		APExceptionID: row.ApExceptionID,
		CompanyID:     row.CompanyID,
		FromStatus:    row.FromStatus,
		ToStatus:      row.ToStatus,
		Comment:       row.Comment,
		ActorID:       row.ActorID,
		CreatedAt:     row.CreatedAt.Time,
	}
}

func (r *pgRepository) GetLatestMatchingRun(ctx context.Context, invoiceID int64) (*MatchingRun, error) {
	row, err := r.q.GetLatestMatchingRun(ctx, invoiceID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	poTotal := numericToFloat(row.PoTotal)
	grnTotal := numericToFloat(row.GrnTotal)
	found, err := r.q.ListMatchingRunLines(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	lines := make([]MatchingRunLine, len(found))
	for i, l := range found {
		lines[i] = MatchingRunLine{ID: l.ID, MatchingRunID: l.ApMatchingRunID, APInvoiceLineID: l.ApInvoiceLineID, POLineID: toInt64Ptr(l.PoLineID), GRNLineID: toInt64Ptr(l.GrnLineID),
			InvoiceQty: numericToFloat(l.InvoiceQty), InvoicePrice: numericToFloat(l.InvoicePrice), InvoiceTaxPct: numericToFloat(l.InvoiceTaxPct),
			POQty: numericToFloatPtr(l.PoQty), POPrice: numericToFloatPtr(l.PoPrice), GRNQty: numericToFloatPtr(l.GrnQty), PriorQty: numericToFloatPtr(l.PriorQty), POTaxPct: numericToFloatPtr(l.PoTaxPct),
			Status: l.Status, Reasons: l.Reasons}
	}
	return &MatchingRun{
		ID:                row.ID,
		APInvoiceID:       row.ApInvoiceID,
		PolicyID:          toInt64Ptr(row.PolicyID),
		Status:            row.Status,
		InvoiceTotal:      numericToFloat(row.InvoiceTotal),
		POTotal:           &poTotal,
		GRNTotal:          &grnTotal,
		Reasons:           row.Reasons,
		ActionRecommended: row.ActionRecommended,
		RunBy:             toInt64Ptr(row.RunBy),
		RunAt:             row.RunAt.Time,
		Lines:             lines,
	}, nil
}

func (r *pgRepository) CompanyOfAPInvoice(ctx context.Context, id int64) (int64, error) {
	companyID, err := r.q.CompanyOfAPInvoice(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrInvoiceNotFound
	}
	return companyID, err
}

func (r *pgRepository) GetAPInvoice(ctx context.Context, companyID, id int64) (APInvoice, error) {
	dbInv, err := r.q.GetAPInvoice(ctx, sqlc.GetAPInvoiceParams{ID: id, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return APInvoice{}, ErrInvoiceNotFound
	}
	if err != nil {
		return APInvoice{}, err
	}

	result := APInvoice{
		ID:                     dbInv.ID,
		Number:                 dbInv.Number,
		SupplierID:             dbInv.SupplierID,
		SupplierName:           dbInv.SupplierName,
		OpeningID:              dbInv.OpeningID,
		IssuedAt:               dbInv.IssuedAt.Time,
		GRNID:                  toInt64Ptr(dbInv.GrnID),
		POID:                   toInt64Ptr(dbInv.PoID),
		Currency:               dbInv.Currency,
		Subtotal:               numericToFloat(dbInv.Subtotal),
		TaxAmount:              numericToFloat(dbInv.TaxAmount),
		Total:                  numericToFloat(dbInv.Total),
		Status:                 APInvoiceStatus(dbInv.Status),
		DuplicateStatus:        dbInv.DuplicateStatus,
		AttachmentHash:         toStrPtr(dbInv.AttachmentHash),
		SupplierDocumentNumber: toStrPtr(dbInv.SupplierDocumentNumber),
		DueAt:                  dbInv.DueAt.Time,
		PostedAt:               timestampToTime(dbInv.PostedAt),
		PostedBy:               toInt64Ptr(dbInv.PostedBy),
		VoidedAt:               timestampToTime(dbInv.VoidedAt),
		VoidedBy:               toInt64Ptr(dbInv.VoidedBy),
		VoidReason:             toStrPtr(dbInv.VoidReason),
		CreatedBy:              dbInv.CreatedBy.Int64,
		CreatedAt:              safeTime(dbInv.CreatedAt),
		UpdatedAt:              safeTime(dbInv.UpdatedAt),
	}
	if err := r.loadInvoiceValuation(ctx, companyID, id, &result); err != nil {
		return APInvoice{}, err
	}
	return result, nil
}

func (r *pgRepository) loadInvoiceValuation(ctx context.Context, companyID, id int64, inv *APInvoice) error {
	var original, base, rate, source, currency, baseCurrency string
	var owner pgtype.Int8
	var rateDate, lockedAt time.Time
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(i.company_id, s.company_id), COALESCE(i.currency,''), COALESCE(i.original_currency_amount,i.total,0)::text,
		COALESCE(i.base_currency,co.base_currency,'IDR'), COALESCE(i.base_amount,0)::text, COALESCE(i.fx_rate,0)::text,
		COALESCE(fx_rate_date, DATE '0001-01-01'), COALESCE(fx_rate_source,''),
		COALESCE(fx_rate_locked_at, TIMESTAMPTZ '0001-01-01') FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id LEFT JOIN companies co ON co.id=s.company_id WHERE i.id=$1 AND COALESCE(i.company_id, s.company_id)=$2`, id, companyID).
		Scan(&owner, &currency, &original, &baseCurrency, &base, &rate, &rateDate, &source, &lockedAt)
	if err != nil {
		return err
	}
	var parseErr error
	if inv.OriginalAmount, parseErr = accountingmoney.Parse(original, decimalScale(original)); parseErr != nil {
		return parseErr
	}
	if inv.BaseAmount, parseErr = accountingmoney.Parse(base, decimalScale(base)); parseErr != nil {
		return parseErr
	}
	inv.CompanyID = toInt64Ptr(owner)
	inv.Currency, inv.BaseCurrency, inv.FXRateDate, inv.FXRateSource, inv.FXRateLockedAt = currency, baseCurrency, rateDate, source, lockedAt
	inv.FXRate, parseErr = fx.ParseDecimal(rate)
	return parseErr
}

func decimalScale(v string) int {
	for i := 0; i < len(v); i++ {
		if v[i] == '.' {
			return len(v) - i - 1
		}
	}
	return 0
}

func (tx *pgTxRepository) HoldOrder(ctx context.Context, companyID, poID int64) error {
	_, err := tx.tx.Exec(ctx, `SELECT 1 FROM pos WHERE id=$1 AND company_id=$2 FOR UPDATE`, poID, companyID)
	return err
}

func (tx *pgTxRepository) BilledByReceipt(ctx context.Context, grnID int64) (billed bool, err error) {
	err = tx.tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ap_invoices WHERE grn_id=$1 AND status<>'VOID')`, grnID).Scan(&billed)
	return billed, err
}

func (r *pgRepository) Aging(ctx context.Context, companyID int64, day time.Time) (aging.Buckets, error) {
	return aging.Payables(ctx, r.pool, companyID, nil, day)
}

func (r *pgRepository) GetAPInvoiceWithDetails(ctx context.Context, companyID, id int64) (APInvoiceWithDetails, error) {
	// 1. Get Invoice
	inv, err := r.GetAPInvoice(ctx, companyID, id)
	if err != nil {
		return APInvoiceWithDetails{}, err
	}

	// 2. Get Lines
	// Need to fetch from DB and map to domain
	// Assuming r.q.ListAPInvoiceLines exists and works.
	// But it returns []sqlc.ApInvoiceLine (struct generated from table)

	// Wait, internal/ap/repository.go:108 in previous edit used 'r.q.ListAPInvoiceLines'.
	// In sqlc output: `func (q *Queries) ListAPInvoiceLines(ctx context.Context, apInvoiceID int64) ([]ApInvoiceLine, error)`
	// ApInvoiceLine is in `models.go` (package sqlc).

	linesRows, err := r.q.ListAPInvoiceLines(ctx, id)
	if err != nil {
		return APInvoiceWithDetails{}, err
	}

	ids := make([]int64, len(linesRows))
	for i, line := range linesRows {
		ids[i] = line.ID
	}
	written, err := units.Of(ctx, r.pool, units.BillLines, ids)
	if err != nil {
		return APInvoiceWithDetails{}, err
	}
	var lines []APInvoiceLine
	for _, line := range linesRows {
		// Mapping sqlc.ApInvoiceLine to ap.APInvoiceLine
		lines = append(lines, APInvoiceLine{
			ID:          line.ID,
			APInvoiceID: line.ApInvoiceID,
			GRNLineID:   toInt64Ptr(line.GrnLineID),
			POLineID:    toInt64Ptr(line.PoLineID),
			FreightID:   toInt64Ptr(line.FreightChargeID),
			ProductID:   line.ProductID,
			Description: line.Description,
			Quantity:    numericToFloat(line.Quantity),
			UnitPrice:   numericToFloat(line.UnitPrice),
			DiscountPct: numericToFloat(line.DiscountPct),
			TaxPct:      numericToFloat(line.TaxPct),
			Subtotal:    numericToFloat(line.Subtotal),
			TaxAmount:   numericToFloat(line.TaxAmount),
			Total:       numericToFloat(line.Total),
			Unit:        line.Unit,
			Written:     written[line.ID],
		})
	}

	// 3. Get Payments
	paymentsRows, err := r.q.ListAPInvoicePayments(ctx, id)
	if err != nil {
		return APInvoiceWithDetails{}, err
	}
	payments := make([]APPaymentSummary, len(paymentsRows))
	for i, p := range paymentsRows {
		payments[i] = APPaymentSummary{
			ID:              p.ID,
			Number:          p.Number,
			Amount:          numericToFloat(p.Amount),
			AllocatedAmount: numericToFloat(p.AllocatedAmount),
			Withheld:        numericToFloat(p.Withheld),
			PaidAt:          dateToTime(p.PaidAt),
			Method:          p.Method,
			Note:            p.Note,
		}
	}

	// 4. Calculate Balance
	balRow, err := r.q.GetAPInvoiceBalanceWithDebitNotes(ctx, sqlc.GetAPInvoiceBalanceWithDebitNotesParams{ID: id, CompanyID: companyID})
	var paidAmount, balance float64
	if err == nil {
		paidAmount = numericToFloat(balRow.PaidAmount)
		balance = numericToFloat(balRow.Balance)
	} else {
		paidAmount = 0
		balance = inv.Total
	}

	return APInvoiceWithDetails{
		APInvoice:    inv,
		SupplierName: inv.SupplierName,
		Lines:        lines,
		Payments:     payments,
		PaidAmount:   paidAmount,
		Balance:      balance,
	}, nil
}

func (r *pgRepository) ListAPInvoices(ctx context.Context, req ListAPInvoicesRequest) ([]APInvoice, error) {
	rows, err := r.q.ListAPInvoices(ctx, sqlc.ListAPInvoicesParams{
		CompanyID:  req.CompanyID,
		Status:     pgtype.Text{String: string(req.Status), Valid: req.Status != ""},
		SupplierID: pgtype.Int8{Int64: req.SupplierID, Valid: req.SupplierID != 0},
	})
	if err != nil {
		return nil, err
	}
	invoices := make([]APInvoice, len(rows))
	for i, row := range rows {
		invoices[i] = APInvoice{
			ID: row.ID, Number: row.Number, SupplierID: row.SupplierID, GRNID: toInt64Ptr(row.GrnID), CompanyID: toInt64Ptr(row.CompanyID),
			SupplierName: row.SupplierName, POID: toInt64Ptr(row.PoID),
			Currency: row.Currency, Subtotal: numericToFloat(row.Subtotal), TaxAmount: numericToFloat(row.TaxAmount), Total: numericToFloat(row.Total),
			Status: APInvoiceStatus(row.Status), DueAt: dateToTime(row.DueAt), PostedAt: timestampToTime(row.PostedAt), PostedBy: toInt64Ptr(row.PostedBy),
			VoidedAt: timestampToTime(row.VoidedAt), VoidedBy: toInt64Ptr(row.VoidedBy), VoidReason: toStrPtr(row.VoidReason), CreatedBy: row.CreatedBy.Int64, CreatedAt: safeTime(row.CreatedAt), UpdatedAt: safeTime(row.UpdatedAt),
		}
	}
	return invoices, nil
}

func (r *pgRepository) ListAPPayments(ctx context.Context, companyID int64) ([]APPayment, error) {
	rows, err := r.q.ListAPPayments(ctx, companyID)
	if err != nil {
		return nil, err
	}
	payments := make([]APPayment, len(rows))
	for i, r := range rows {
		payments[i] = APPayment{
			ID:           r.ID,
			Number:       r.Number,
			APInvoiceID:  toInt64Ptr(r.ApInvoiceID),
			SupplierID:   r.SupplierID.Int64,
			SupplierName: r.SupplierName,
			Amount:       numericToFloat(r.Amount),
			PaidAt:       dateToTime(r.PaidAt),
			Method:       r.Method,
			Note:         r.Note,
			CreatedBy:    r.CreatedBy.Int64,
			CreatedAt:    safeTime(r.CreatedAt),
			Reversible:   r.Reversible,
			AdvanceID:    r.AdvanceID,
		}
	}
	return payments, nil
}

func (r *pgRepository) GetAPPaymentWithDetails(ctx context.Context, companyID, id int64) (APPaymentWithDetails, error) {
	var (
		apInvoiceID pgtype.Int8
		supplierID  pgtype.Int8
		amount      pgtype.Numeric
		paidAt      pgtype.Date
		createdBy   pgtype.Int8
		createdAt   pgtype.Timestamptz
		updatedAt   pgtype.Timestamptz
	)
	var payment APPayment
	err := r.pool.QueryRow(ctx, `
SELECT p.id, p.number, p.ap_invoice_id, p.supplier_id, COALESCE(s.name, '') AS supplier_name,
       p.amount, p.paid_at, p.method, p.note, p.created_by, p.created_at, p.updated_at,
       p.amount>0 AND p.reverses_id IS NULL AND p.refunds_id IS NULL AND p.opening_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_payments r WHERE r.reverses_id=p.id) AND (p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ap_payment_allocations a WHERE a.ap_payment_id=p.id)),
       CASE WHEN p.advance_account_id IS NOT NULL THEN COALESCE(p.refunds_id,p.reverses_id,p.id) ELSE 0 END,
       COALESCE((SELECT b.name || ' ' || b.account_number FROM bank_accounts b WHERE b.id = p.bank_account_id AND b.company_id = $2), '')
FROM ap_payments p
LEFT JOIN suppliers s ON s.id = p.supplier_id
WHERE p.id = $1 AND COALESCE(p.company_id, s.company_id) = $2`, id, companyID).Scan(
		&payment.ID,
		&payment.Number,
		&apInvoiceID,
		&supplierID,
		&payment.SupplierName,
		&amount,
		&paidAt,
		&payment.Method,
		&payment.Note,
		&createdBy,
		&createdAt,
		&updatedAt,
		&payment.Reversible,
		&payment.AdvanceID,
		&payment.BankAccount,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return APPaymentWithDetails{}, ErrPaymentNotFound
	}
	if err != nil {
		return APPaymentWithDetails{}, err
	}
	payment.APInvoiceID = toInt64Ptr(apInvoiceID)
	payment.SupplierID = supplierID.Int64
	payment.Amount = numericToFloat(amount)
	payment.PaidAt = dateToTime(paidAt)
	payment.CreatedBy = createdBy.Int64
	payment.CreatedAt = safeTime(createdAt)
	payment.UpdatedAt = safeTime(updatedAt)

	rows, err := r.pool.Query(ctx, `
SELECT pa.id, pa.ap_payment_id, pa.ap_invoice_id, pa.amount, pa.withheld,
       i.number AS invoice_number, i.po_id, i.total, i.status, i.due_at
FROM ap_payment_allocations pa
JOIN ap_invoices i ON i.id = pa.ap_invoice_id
WHERE pa.ap_payment_id = $1
ORDER BY i.number`, id)
	if err != nil {
		return APPaymentWithDetails{}, err
	}
	defer rows.Close()

	var allocations []APPaymentAllocationDetail
	totalAllocated, totalWithheld := fx.MustDecimal("0"), fx.MustDecimal("0")
	for rows.Next() {
		var alloc APPaymentAllocationDetail
		var allocAmount, withheld pgtype.Numeric
		var poID pgtype.Int8
		var total pgtype.Numeric
		var status string
		var dueAt pgtype.Date
		if err := rows.Scan(
			&alloc.ID,
			&alloc.APPaymentID,
			&alloc.APInvoiceID,
			&allocAmount,
			&withheld,
			&alloc.InvoiceNumber,
			&poID,
			&total,
			&status,
			&dueAt,
		); err != nil {
			return APPaymentWithDetails{}, err
		}
		alloc.POID = toInt64Ptr(poID)
		alloc.InvoiceStatus = APInvoiceStatus(status)
		alloc.InvoiceTotal = numericToFloat(total)
		alloc.DueAt = dateToTime(dueAt)
		alloc.Amount, alloc.Withheld = numericToFloat(allocAmount), numericToFloat(withheld)
		held, err := fx.FromLegacyFloat(alloc.Withheld, 2)
		if err != nil {
			return APPaymentWithDetails{}, err
		}
		totalWithheld = totalWithheld.Add(held)
		allocated, err := fx.FromLegacyFloat(alloc.Amount, 2)
		if err != nil {
			return APPaymentWithDetails{}, err
		}
		totalAllocated = totalAllocated.Add(allocated)
		allocations = append(allocations, alloc)
	}
	if err := rows.Err(); err != nil {
		return APPaymentWithDetails{}, err
	}

	var posted bool
	sourceID := apPaymentSourceID(payment.ID)
	if err := r.pool.QueryRow(ctx, `
SELECT EXISTS (
    SELECT 1
    FROM journal_entries
    WHERE source_module = $1 AND source_id = $2 AND (company_id = $3 OR company_id IS NULL) AND status = 'POSTED'
)`, "PROCUREMENT.AP_PAYMENT", uuidToPg(sourceID), companyID).Scan(&posted); err != nil {
		return APPaymentWithDetails{}, err
	}

	paymentAmount, err := fx.FromLegacyFloat(payment.Amount, 2)
	if err != nil {
		return APPaymentWithDetails{}, err
	}
	unallocated := paymentAmount.Sub(totalAllocated.Sub(totalWithheld))
	if unallocated.Cmp(fx.MustDecimal("0")) < 0 {
		unallocated = fx.MustDecimal("0")
	}

	return APPaymentWithDetails{
		APPayment:      payment,
		Allocations:    allocations,
		TotalAllocated: legacyFloat(totalAllocated),
		TotalWithheld:  legacyFloat(totalWithheld),
		Unallocated:    legacyFloat(unallocated),
		LedgerPosted:   posted,
	}, nil
}

// Transaction Repository Implementation

type pgTxRepository struct {
	q  *sqlc.Queries
	tx pgx.Tx
}

func (tx *pgTxRepository) PGXTx() pgx.Tx { return tx.tx }

// LockedInvoice is an invoice row held by the transaction.
type LockedInvoice struct {
	Status         APInvoiceStatus
	Total, Balance fx.Decimal
	InBatch        bool // a payment batch is going to pay it
}

func (tx *pgTxRepository) LockInvoices(ctx context.Context, ids []int64) (map[int64]LockedInvoice, error) {
	if _, err := tx.tx.Exec(ctx, `SELECT 1 FROM ap_invoices WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids); err != nil {
		return nil, err
	}
	// A second statement: under READ COMMITTED it sees what the transaction
	// before this one has allocated.
	rows, err := tx.tx.Query(ctx, `SELECT i.id, i.status::text, i.total::text, (i.total
			- COALESCE((SELECT SUM(a.amount) FROM ap_payment_allocations a WHERE a.ap_invoice_id=i.id),0)
			- COALESCE((SELECT SUM(a.amount) FROM ap_debit_note_allocations a WHERE a.ap_invoice_id=i.id),0))::text,
			EXISTS (SELECT 1 FROM treasury_reserved_items t WHERE t.ap_invoice_id=i.id)
		FROM ap_invoices i WHERE i.id = ANY($1)`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	locked := make(map[int64]LockedInvoice, len(ids))
	for rows.Next() {
		var id int64
		var status, total, balance string
		var batch bool
		if err := rows.Scan(&id, &status, &total, &balance, &batch); err != nil {
			return nil, err
		}
		invoice := LockedInvoice{Status: APInvoiceStatus(status), InBatch: batch}
		if invoice.Total, err = fx.ParseDecimal(total); err != nil {
			return nil, err
		}
		if invoice.Balance, err = fx.ParseDecimal(balance); err != nil {
			return nil, err
		}
		locked[id] = invoice
	}
	return locked, rows.Err()
}

func (tx *pgTxRepository) PostAPInvoiceWithValuation(ctx context.Context, input PostAPInvoiceInput, v APInvoiceValuation) error {
	var status string
	if err := tx.tx.QueryRow(ctx, `SELECT status FROM ap_invoices WHERE id=$1 FOR UPDATE`, input.InvoiceID).Scan(&status); err != nil {
		return err
	}
	if status != string(APStatusDraft) {
		return ErrInvalidStatus
	}
	_, err := tx.tx.Exec(ctx, `UPDATE ap_invoices SET original_currency_amount=$2, base_currency=$3, base_amount=$4, fx_rate=$5, fx_rate_date=$6, fx_rate_source=$7, fx_rate_locked_at=$8, status='POSTED', posted_at=NOW(), posted_by=$9, updated_at=NOW() WHERE id=$1`, input.InvoiceID, v.OriginalAmount.String(), v.BaseCurrency, v.BaseAmount.String(), v.Rate.String(), v.RateDate, v.Source, v.LockedAt, input.PostedBy)
	return err
}

func (tx *pgTxRepository) UpdateAPPaymentValuation(ctx context.Context, id int64, v APPaymentValuation) error {
	_, err := tx.tx.Exec(ctx, `UPDATE ap_payments SET currency=$2, original_currency_amount=$3, base_currency=$4, base_amount=$5, fx_rate=$6, fx_rate_date=$7, fx_rate_source=$8, fx_rate_locked_at=$9, updated_at=NOW() WHERE id=$1`, id, v.Currency, v.OriginalAmount.String(), v.BaseCurrency, v.BaseAmount.String(), v.Rate.String(), v.RateDate, v.Source, v.LockedAt)
	return err
}
func (tx *pgTxRepository) UpdateAPAllocationValuation(ctx context.Context, paymentID, invoiceID int64, v APAllocationValuation) error {
	_, err := tx.tx.Exec(ctx, `UPDATE ap_payment_allocations SET original_currency_amount=$3, base_amount=$4, currency=$5, base_currency=$6, fx_rate=$7, fx_rate_date=$8, fx_rate_source=$9, fx_rate_locked_at=$10 WHERE ap_payment_id=$1 AND ap_invoice_id=$2`, paymentID, invoiceID, v.OriginalAmount.String(), v.BaseAmount.String(), v.Currency, v.BaseCurrency, v.Rate.String(), v.RateDate, v.Source, v.LockedAt)
	return err
}
func (tx *pgTxRepository) CreateAPInvoice(ctx context.Context, input CreateAPInvoiceInput) (int64, error) {
	return tx.q.CreateAPInvoice(ctx, sqlc.CreateAPInvoiceParams{
		Number:                 input.Number,
		SupplierID:             input.SupplierID,
		GrnID:                  toNullInt64(input.GRNID),
		PoID:                   toNullInt64(input.POID),
		Currency:               input.Currency,
		SupplierDocumentNumber: toNullString(input.SupplierDocumentNumber),
		AttachmentHash:         toNullString(input.AttachmentHash),
		Subtotal:               floatToNumeric(input.Subtotal),
		TaxAmount:              floatToNumeric(input.TaxAmount),
		Total:                  floatToNumeric(input.Total),
		Status:                 string(APStatusDraft),
		DueAt:                  timeToDate(input.DueDate),
		CreatedBy:              toNullInt64(&input.CreatedBy),
		CompanyID:              input.CompanyID,
	})
}

func (tx *pgTxRepository) CreateAPInvoiceLine(ctx context.Context, input CreateAPInvoiceLineInput, invoiceID int64) error {
	a, err := input.amounts()
	if err != nil {
		return err
	}
	id, err := tx.q.CreateAPInvoiceLine(ctx, sqlc.CreateAPInvoiceLineParams{
		ApInvoiceID: invoiceID,
		GrnLineID:   toNullInt64(input.GRNLineID),
		PoLineID:    toNullInt64(input.POLineID),
		ProductID:   pgtype.Int8{Int64: input.ProductID, Valid: input.ProductID != 0},

		FreightChargeID: toNullInt64(input.FreightID),
		Description:     input.Description,
		Quantity:        floatToNumeric(input.Quantity),
		UnitPrice:       floatToNumeric(input.UnitPrice),
		DiscountPct:     floatToNumeric(input.DiscountPct),
		TaxPct:          floatToNumeric(input.TaxPct),
		Subtotal:        decimalToNumeric(a.net),
		TaxAmount:       decimalToNumeric(a.tax),
		Total:           decimalToNumeric(a.total),
	})
	if err != nil {
		return err
	}
	return units.Keep(ctx, tx.tx, units.BillLines, id, input.Written)
}

func (tx *pgTxRepository) CreateMatchingRun(ctx context.Context, run MatchingRun) (int64, error) {
	return tx.q.CreateMatchingRun(ctx, sqlc.CreateMatchingRunParams{
		ApInvoiceID:       run.APInvoiceID,
		PolicyID:          toNullInt64(run.PolicyID),
		Status:            run.Status,
		InvoiceTotal:      floatToNumeric(run.InvoiceTotal),
		PoTotal:           floatToNumeric(*run.POTotal),
		GrnTotal:          floatToNumeric(*run.GRNTotal),
		Reasons:           run.Reasons,
		ActionRecommended: run.ActionRecommended,
		RunBy:             toNullInt64(run.RunBy),
	})
}

func (tx *pgTxRepository) CreateMatchingRunLine(ctx context.Context, line MatchingRunLine) error {
	_, err := tx.q.CreateMatchingRunLine(ctx, sqlc.CreateMatchingRunLineParams{
		ApMatchingRunID: line.MatchingRunID,
		ApInvoiceLineID: line.APInvoiceLineID,
		PoLineID:        toNullInt64(line.POLineID),
		GrnLineID:       toNullInt64(line.GRNLineID),
		InvoiceQty:      floatToNumeric(line.InvoiceQty),
		InvoicePrice:    floatToNumeric(line.InvoicePrice),
		InvoiceTaxPct:   floatToNumeric(line.InvoiceTaxPct),
		PoQty:           floatPtrToNumeric(line.POQty),
		PoPrice:         floatPtrToNumeric(line.POPrice),
		PoTaxPct:        floatPtrToNumeric(line.POTaxPct),
		GrnQty:          floatPtrToNumeric(line.GRNQty),
		PriorQty:        floatPtrToNumeric(line.PriorQty),
		LinePriorQty:    floatPtrToNumeric(line.LinePriorQty),
		Status:          line.Status,
		Reasons:         line.Reasons,
	})
	return err
}

func (tx *pgTxRepository) HoldForPosting(ctx context.Context, companyID, invoiceID int64) (APInvoiceStatus, *Standing, error) {
	locked, err := tx.LockInvoices(ctx, []int64{invoiceID})
	if err != nil {
		return "", nil, err
	}
	invoice, ok := locked[invoiceID]
	if !ok {
		return "", nil, ErrInvoiceNotFound
	}
	if err := tx.q.LockOrderForPosting(ctx, sqlc.LockOrderForPostingParams{InvoiceID: invoiceID, CompanyID: companyID}); err != nil {
		return "", nil, err
	}
	// Another statement: it sees what the transactions before this one have posted.
	s, err := standing(tx.q.MatchingStanding(ctx, sqlc.MatchingStandingParams{CompanyID: companyID, InvoiceID: invoiceID}))
	return invoice.Status, s, err
}

func (tx *pgTxRepository) CloseSupersededExceptions(ctx context.Context, invoiceID int64, actorID *int64) error {
	return tx.q.CloseSupersededExceptions(ctx, sqlc.CloseSupersededExceptionsParams{InvoiceID: invoiceID, ActorID: toNullInt64(actorID)})
}

func (tx *pgTxRepository) SaveBill(ctx context.Context, in BilledInvoice, supplierID int64, lines map[int64]amounts, sum amounts) error {
	if in.DocumentNumber != "" {
		taken, err := tx.q.SupplierDocumentTaken(ctx, sqlc.SupplierDocumentTakenParams{CompanyID: in.CompanyID, SupplierID: supplierID, SupplierDocumentNumber: pgtype.Text{String: in.DocumentNumber, Valid: true}, ID: in.InvoiceID})
		if err != nil {
			return err
		}
		if taken {
			return ErrDocumentTaken
		}
	}
	for _, line := range in.Lines {
		a := lines[line.ID]
		if _, err := tx.q.UpdateDraftInvoiceLine(ctx, sqlc.UpdateDraftInvoiceLineParams{ID: line.ID, ApInvoiceID: in.InvoiceID, Quantity: floatToNumeric(line.Quantity), UnitPrice: floatToNumeric(line.UnitPrice), TaxPct: floatToNumeric(line.TaxPct),
			Subtotal: decimalToNumeric(a.net), TaxAmount: decimalToNumeric(a.tax), Total: decimalToNumeric(a.total)}); err != nil {
			return err
		}
		if err := units.Keep(ctx, tx.tx, units.BillLines, line.ID, line.Written); err != nil {
			return err
		}
	}
	changed, err := tx.q.UpdateDraftInvoice(ctx, sqlc.UpdateDraftInvoiceParams{ID: in.InvoiceID, CompanyID: in.CompanyID, FilledInBy: in.UserID, DocumentNumber: in.DocumentNumber, DueAt: timeToDate(in.DueDate),
		Subtotal: decimalToNumeric(sum.net), TaxAmount: decimalToNumeric(sum.tax), Total: decimalToNumeric(sum.total)})
	if err == nil && changed == 0 {
		err = ErrInvalidStatus
	}
	return err
}

func (tx *pgTxRepository) CreateMatchingPolicy(ctx context.Context, in PolicyInput) (int64, error) {
	return tx.q.CreateMatchingPolicy(ctx, sqlc.CreateMatchingPolicyParams{Name: in.Name, CompanyID: in.CompanyID, SupplierID: toNullInt64(in.SupplierID), CreatedBy: toNullInt64(&in.UserID), EffectiveFrom: timeToDate(in.From),
		QtyPct: floatToNumeric(in.QtyTolerancePct), PricePct: floatToNumeric(in.PriceTolerancePct), TaxPct: floatToNumeric(in.TaxTolerancePct), TotalAmount: floatToNumeric(in.TotalToleranceAmt), RequireReceipt: in.RequireReceipt, AutoPost: in.AutoPost})
}

func (tx *pgTxRepository) EndMatchingPolicy(ctx context.Context, companyID, id int64) (bool, error) {
	ended, err := tx.q.EndMatchingPolicy(ctx, sqlc.EndMatchingPolicyParams{ID: id, CompanyID: companyID})
	return ended > 0, err
}

func (tx *pgTxRepository) CreateAPException(ctx context.Context, exc APException) (int64, error) {
	var slaDue pgtype.Timestamptz
	if exc.SLADueAt != nil {
		slaDue = pgtype.Timestamptz{Time: *exc.SLADueAt, Valid: true}
	}
	return tx.q.CreateAPException(ctx, sqlc.CreateAPExceptionParams{
		ApInvoiceID:     exc.APInvoiceID,
		ApMatchingRunID: toNullInt64(exc.APMatchingRunID),
		ExceptionType:   exc.ExceptionType,
		Severity:        exc.Severity,
		Status:          exc.Status,
		OwnerID:         toNullInt64(exc.OwnerID),
		SlaDueAt:        slaDue,
		Reason:          exc.Reason,
		Evidence:        toNullString(exc.Evidence),
		Comments:        exc.Comments,
	})
}

func (tx *pgTxRepository) UpdateAPExceptionStatus(ctx context.Context, id int64, status string, resolvedBy *int64) error {
	return tx.q.UpdateAPExceptionStatus(ctx, sqlc.UpdateAPExceptionStatusParams{
		ID:         id,
		Status:     status,
		ResolvedBy: toNullInt64(resolvedBy),
	})
}

func (tx *pgTxRepository) UpdateAPExceptionStatusForCompany(ctx context.Context, companyID, id int64, status string, resolvedBy *int64) error {
	if companyID <= 0 {
		return ErrExceptionCompanyScopeRequired
	}
	rows, err := tx.q.UpdateAPExceptionStatusForCompany(ctx, sqlc.UpdateAPExceptionStatusForCompanyParams{
		CompanyID:   companyID,
		ExceptionID: id,
		Status:      status,
		ResolvedBy:  toNullInt64(resolvedBy),
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return pgx.ErrNoRows
	}
	return nil
}

func (tx *pgTxRepository) ResolveAPExceptionForCompany(ctx context.Context, companyID, id int64, status string, resolvedBy int64, comment string) error {
	if companyID <= 0 {
		return ErrExceptionCompanyScopeRequired
	}
	_, err := tx.q.ResolveAPExceptionForCompany(ctx, sqlc.ResolveAPExceptionForCompanyParams{
		ToStatus:    status,
		Comment:     comment,
		ResolvedBy:  resolvedBy,
		ExceptionID: id,
		CompanyID:   companyID,
	})
	return err
}

func (tx *pgTxRepository) UpdateAPStatus(ctx context.Context, companyID, id int64, status APInvoiceStatus) error {
	return shared.Changed(tx.q.UpdateAPStatus(ctx, sqlc.UpdateAPStatusParams{
		CompanyID: companyID,
		ID:        id,
		Status:    string(status),
	}))
}

func (tx *pgTxRepository) PostAPInvoice(ctx context.Context, input PostAPInvoiceInput) error {
	return shared.Changed(tx.q.PostAPInvoice(ctx, sqlc.PostAPInvoiceParams{
		CompanyID: input.CompanyID,
		ID:        input.InvoiceID,
		PostedBy:  toNullInt64(&input.PostedBy),
	}))
}

func (tx *pgTxRepository) VoidAPInvoice(ctx context.Context, input VoidAPInvoiceInput) error {
	if err := shared.Changed(tx.q.VoidAPInvoice(ctx, sqlc.VoidAPInvoiceParams{
		CompanyID:  input.CompanyID,
		ID:         input.InvoiceID,
		VoidedBy:   toNullInt64(&input.VoidedBy),
		VoidReason: toText(input.VoidReason),
	})); err != nil {
		return err
	}
	// It uses no advance any more.
	_, err := tx.tx.Exec(ctx, `DELETE FROM advance_plans WHERE ap_invoice_id=$1 AND company_id=$2`, input.InvoiceID, input.CompanyID)
	return err
}

func (tx *pgTxRepository) CreateAPPayment(ctx context.Context, input CreateAPPaymentInput) (int64, error) {
	var invoiceIDPtr *int64
	if len(input.Allocations) > 0 {
		invoiceID := input.Allocations[0].APInvoiceID
		invoiceIDPtr = &invoiceID
	}
	var supplierIDPtr *int64
	if input.SupplierID != 0 {
		supplierIDPtr = &input.SupplierID
	}

	return tx.q.CreateAPPayment(ctx, sqlc.CreateAPPaymentParams{
		Number:        input.Number,
		ApInvoiceID:   toNullInt64(invoiceIDPtr),
		SupplierID:    toNullInt64(supplierIDPtr),
		Amount:        floatToNumeric(input.Amount),
		PaidAt:        timeToDate(input.PaidAt),
		Method:        input.Method,
		Note:          input.Note,
		CreatedBy:     toNullInt64(&input.CreatedBy),
		BankAccountID: input.BankAccountID,
		CompanyID:     input.CompanyID,
	})
}

func (tx *pgTxRepository) CreatePaymentAllocation(ctx context.Context, input PaymentAllocationInput, paymentID int64) error {
	_, err := tx.q.CreateAPPaymentAllocation(ctx, sqlc.CreateAPPaymentAllocationParams{
		ApPaymentID: paymentID,
		ApInvoiceID: input.APInvoiceID,
		Amount:      floatToNumeric(cents(input.Amount + input.withheld)),
		Withheld:    floatToNumeric(input.withheld),
	})
	return err
}

func (tx *pgTxRepository) GenerateAPInvoiceNumber(ctx context.Context, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, tx.tx, shared.PayableNumbers, companyID, time.Now())
}

func (tx *pgTxRepository) GenerateAPPaymentNumber(ctx context.Context, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, tx.tx, shared.PaymentNumbers, companyID, time.Now())
}

// Helpers

func numericToFloat(n pgtype.Numeric) float64 {
	f, _ := n.Float64Value()
	return f.Float64
}

func floatToNumeric(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	if err := n.Scan(fmt.Sprintf("%f", f)); err != nil {
		return pgtype.Numeric{}
	}
	return n
}

func floatPtrToNumeric(f *float64) pgtype.Numeric {
	if f == nil {
		return pgtype.Numeric{}
	}
	return floatToNumeric(*f)
}

func numericToFloatPtr(n pgtype.Numeric) *float64 {
	if !n.Valid {
		return nil
	}
	f := numericToFloat(n)
	return &f
}

func decimalToNumeric(d fx.Decimal) pgtype.Numeric {
	var n pgtype.Numeric
	if err := n.Scan(d.String()); err != nil {
		return pgtype.Numeric{}
	}
	return n
}

func dateToTime(d pgtype.Date) time.Time {
	return d.Time
}

func timeToDate(t time.Time) pgtype.Date {
	return pgtype.Date{Time: t, Valid: true}
}

func timestampToTime(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

func toInt64Ptr(n pgtype.Int8) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func toNullInt64(i *int64) pgtype.Int8 {
	if i == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *i, Valid: true}
}

func uuidToPg(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func apPaymentSourceID(id int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("APPAY:%d", id)))
}

func toText(s string) pgtype.Text {
	return pgtype.Text{String: s, Valid: s != ""}
}

func safeTime(t pgtype.Timestamptz) time.Time {
	if !t.Valid {
		return time.Time{}
	}
	return t.Time
}

func toStrPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	s := t.String
	return &s
}
func toNullString(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{Valid: false}
	}
	return pgtype.Text{String: *s, Valid: true}
}

func toStringPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}

const (
	processingLockAcquireTimeout = 5 * time.Second
	processingLockReleaseTimeout = 5 * time.Second
	processingLockNamespace      = "ap:invoice_process:"

	// processingLockIdleTimeout bounds how long an orphaned lock can survive.
	// The lock transaction is idle on its own connection while ProcessInvoice
	// works on other connections, so if the worker host is lost or partitioned
	// the backend stays idle in transaction, holding the xact-scoped advisory
	// lock until TCP keepalive gives up (hours with Linux defaults). Setting
	// idle_in_transaction_session_timeout on the transaction makes PostgreSQL
	// terminate that backend itself. The value sits just above the
	// ap:invoice_process task timeout (jobs.APInvoiceProcessTimeout, 5m) so a
	// healthy holder is never cut off, and jobs.APInvoiceProcessMaxRetry is
	// sized so the retries of a busy task outlast it.
	processingLockIdleTimeout = 6 * time.Minute
)

// processingLockKey namespaces the advisory lock key so it cannot collide with
// raw-ID advisory keys used elsewhere.
func processingLockKey(invoiceID int64) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(processingLockNamespace + strconv.FormatInt(invoiceID, 10)))
	return int64(h.Sum64())
}

// AcquireProcessingLock holds one dedicated pool connection with an open
// transaction carrying pg_try_advisory_xact_lock for the invoice. Nested
// WithTx calls made while the lock is held use other pool connections. The
// transaction sets idle_in_transaction_session_timeout (transaction-local, so
// it never leaks into the pooled connection) to processingLockIdleTimeout so
// PostgreSQL terminates an orphaned holder.
func (r *pgRepository) AcquireProcessingLock(ctx context.Context, invoiceID int64) (func(), bool, error) {
	acquireCtx, cancel := context.WithTimeout(ctx, processingLockAcquireTimeout)
	conn, err := r.pool.Acquire(acquireCtx)
	cancel()
	if err != nil {
		return nil, false, fmt.Errorf("ap: acquire connection for processing lock: %w", err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		conn.Release()
		return nil, false, fmt.Errorf("ap: begin processing lock tx: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('idle_in_transaction_session_timeout', $1, true)`, fmt.Sprintf("%dms", processingLockIdleTimeout.Milliseconds())); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		conn.Release()
		return nil, false, fmt.Errorf("ap: bound processing lock idle timeout: %w", err)
	}
	var acquired bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, processingLockKey(invoiceID)).Scan(&acquired); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		conn.Release()
		return nil, false, fmt.Errorf("ap: try processing lock: %w", err)
	}
	if !acquired {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		conn.Release()
		return nil, false, nil
	}
	release := func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), processingLockReleaseTimeout)
		defer cancel()
		if err := tx.Commit(releaseCtx); err != nil {
			_ = tx.Rollback(releaseCtx)
		}
		conn.Release()
	}
	return release, true, nil
}

func (r *pgRepository) ExceptionExists(ctx context.Context, invoiceID int64, matchingRunID *int64, exceptionType string) (bool, error) {
	return r.q.APExceptionExists(ctx, sqlc.APExceptionExistsParams{
		ApInvoiceID:     invoiceID,
		ApMatchingRunID: toNullInt64(matchingRunID),
		ExceptionType:   exceptionType,
	})
}
