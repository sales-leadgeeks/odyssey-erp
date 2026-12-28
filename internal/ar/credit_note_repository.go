package ar

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

func (r *Repository) GenerateCreditNoteNumber(ctx context.Context, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, r.pool, shared.CreditNoteNumbers, companyID, time.Now())
}

func (r *Repository) GetInvoiceCreditAvailable(ctx context.Context, companyID, invoiceID int64) (float64, error) {
	var available float64
	err := r.pool.QueryRow(ctx, `
		SELECT i.total - COALESCE(SUM(a.amount), 0)
		FROM ar_invoices i
		LEFT JOIN ar_credit_note_allocations a ON a.ar_invoice_id = i.id
		WHERE i.id = $1 AND i.company_id = $2
		GROUP BY i.id`, invoiceID, companyID).Scan(&available)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrInvoiceNotFound
	}
	return available, err
}

// CreateARCreditNote inserts a DRAFT credit note and its lines. For a note
// raised from a return it runs createCreditNoteTx at READ COMMITTED: the
// return row is locked first, so the CONFIRMED check and the live-note check
// cannot race a return cancel (which locks the same row) or a second note.
func (r *Repository) CreateARCreditNote(ctx context.Context, input CreateARCreditNoteInput) (*ARCreditNote, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	creditNote, err := createCreditNoteTx(ctx, &txRepo{tx: tx}, input)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return creditNote, nil
}

// creditNoteCreateTx is the transactional surface of credit-note creation.
type creditNoteCreateTx interface {
	// lockReturnStatus locks the return delivery order row and returns its
	// status, or ErrReturnNotFound.
	lockReturnStatus(ctx context.Context, returnID int64) (string, error)
	// liveCreditNoteExists reports a credit note of the return that is not
	// VOID.
	liveCreditNoteExists(ctx context.Context, returnID int64) (bool, error)
	// leftToCredit locks an invoice and returns, by line, what the credit notes
	// that are not VOID have left of it.
	leftToCredit(ctx context.Context, invoiceID int64) (map[int64]creditedLine, error)
	insertCreditNote(ctx context.Context, note *ARCreditNote, lines []creditedLine) error
}

// creditedLine is a line of a credit note with what it comes to, in cents.
type creditedLine struct {
	CreateARCreditNoteLineInput
	quantity, subtotal, tax fx.Decimal
	// Of a line of an invoice for an order in a further unit: what it was as a whole. It has its part of the order, which
	// can be another cent than quantity times price.
	wholeQuantity, wholeSubtotal *fx.Decimal
}

// credited values a line at its price, and at most at what is left of the
// line of the invoice. Whoever returns the last of it gets all that is left:
// cents of rounding do not stay on the invoice, nor go beyond it.
func credited(line CreateARCreditNoteLineInput, left creditedLine, known bool) (creditedLine, error) {
	quantity, err := fx.FromLegacyFloat(line.Quantity, 4)
	if err != nil {
		return creditedLine{}, err
	}
	out := creditedLine{CreateARCreditNoteLineInput: line, quantity: quantity}
	if out.subtotal, out.tax, err = lineAmounts(line.Quantity, line.UnitPrice, line.DiscountPct, line.TaxPct); err != nil || !known {
		return out, err
	}
	if left.wholeQuantity != nil {
		out.subtotal = units.Part(*left.wholeSubtotal, *left.wholeQuantity, left.wholeQuantity.Sub(left.quantity), left.wholeSubtotal.Sub(left.subtotal), quantity)
		out.tax = out.subtotal.Mul(fx.Exact(line.TaxPct)).Div(fx.MustDecimal("100")).Round(2)
	}
	if quantity.Cmp(left.quantity) >= 0 || out.subtotal.Cmp(left.subtotal) > 0 {
		out.subtotal = left.subtotal
	}
	if quantity.Cmp(left.quantity) >= 0 || out.tax.Cmp(left.tax) > 0 {
		out.tax = left.tax
	}
	return out, nil
}

// createCreditNoteTx validates the lines, then, for a note raised from a
// return, locks the return and requires it CONFIRMED (ErrReturnNotConfirmed)
// with no live credit note yet (ErrCreditNoteExists), then inserts.
func createCreditNoteTx(ctx context.Context, tx creditNoteCreateTx, input CreateARCreditNoteInput) (*ARCreditNote, error) {
	if len(input.Lines) == 0 {
		return nil, errors.New("ar: credit note lines required")
	}
	for _, line := range input.Lines {
		if line.Quantity <= 0 {
			return nil, errors.New("ar: credit note quantity must be positive")
		}
	}

	if input.ReturnDeliveryOrderID > 0 {
		status, err := tx.lockReturnStatus(ctx, input.ReturnDeliveryOrderID)
		if err != nil {
			return nil, err
		}
		if status != "CONFIRMED" {
			return nil, ErrReturnNotConfirmed
		}
		exists, err := tx.liveCreditNoteExists(ctx, input.ReturnDeliveryOrderID)
		if err != nil {
			return nil, err
		}
		if exists {
			return nil, ErrCreditNoteExists
		}
	}

	left, err := tx.leftToCredit(ctx, input.ARInvoiceID)
	if err != nil {
		return nil, err
	}
	var subtotal, taxAmount fx.Decimal
	lines := make([]creditedLine, len(input.Lines))
	for i, line := range input.Lines {
		of, known := left[line.ARInvoiceLineID]
		if lines[i], err = credited(line, of, known); err != nil {
			return nil, err
		}
		if known { // two lines of a return may be of one line of the invoice
			left[line.ARInvoiceLineID] = creditedLine{wholeQuantity: of.wholeQuantity, wholeSubtotal: of.wholeSubtotal, quantity: of.quantity.Sub(lines[i].quantity), subtotal: of.subtotal.Sub(lines[i].subtotal), tax: of.tax.Sub(lines[i].tax)}
		}
		subtotal, taxAmount = subtotal.Add(lines[i].subtotal), taxAmount.Add(lines[i].tax)
	}
	total := subtotal.Add(taxAmount)
	if total.Cmp(fx.Decimal{}) <= 0 {
		return nil, ErrNothingToCredit
	}

	creditNote := &ARCreditNote{
		Number: input.Number, CustomerID: input.CustomerID, ARInvoiceID: input.ARInvoiceID,
		ReturnDeliveryOrderID: input.ReturnDeliveryOrderID, Currency: input.Currency, Reason: input.Reason,
		Subtotal: subtotal.Float64(), TaxAmount: taxAmount.Float64(), Total: total.Float64(), Status: ARCreditNoteStatusDraft, CreatedBy: input.CreatedBy,
	}
	if err := tx.insertCreditNote(ctx, creditNote, lines); err != nil {
		return nil, err
	}
	return creditNote, nil
}

func (t *txRepo) lockReturnStatus(ctx context.Context, returnID int64) (string, error) {
	var status string
	err := t.tx.QueryRow(ctx, `SELECT status FROM return_delivery_orders WHERE id = $1 FOR UPDATE`, returnID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrReturnNotFound
	}
	if err != nil {
		return "", fmt.Errorf("ar: lock return delivery order %d: %w", returnID, err)
	}
	return status, nil
}

func (t *txRepo) liveCreditNoteExists(ctx context.Context, returnID int64) (bool, error) {
	var exists bool
	err := t.tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ar_credit_notes WHERE return_delivery_order_id = $1 AND status <> 'VOID')`, returnID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("ar: check credit notes of return %d: %w", returnID, err)
	}
	return exists, nil
}

// leftToCredit takes whole cents: notes of earlier releases have four decimals, and rounding both parts up would come
// to more than is open.
func (t *txRepo) leftToCredit(ctx context.Context, invoiceID int64) (map[int64]creditedLine, error) {
	if _, err := t.tx.Exec(ctx, `SELECT 1 FROM ar_invoices WHERE id=$1 FOR UPDATE`, invoiceID); err != nil {
		return nil, fmt.Errorf("ar: lock invoice %d: %w", invoiceID, err)
	}
	rows, err := t.tx.Query(ctx, `SELECT l.id, (l.quantity-COALESCE(SUM(c.quantity),0))::text, TRUNC(l.subtotal-COALESCE(SUM(c.subtotal),0),2)::text, TRUNC(l.tax_amount-COALESCE(SUM(c.tax_amount),0),2)::text,
			l.quantity::text, TRUNC(l.subtotal,2)::text, l.quantity>0 AND (l.written_unit_id IS NOT NULL OR EXISTS (SELECT 1 FROM delivery_order_lines d JOIN sales_order_lines s ON s.id=d.sales_order_line_id WHERE d.id=l.delivery_order_line_id AND s.written_unit_id IS NOT NULL))
		FROM ar_invoice_lines l LEFT JOIN (ar_credit_note_lines c JOIN ar_credit_notes n ON n.id=c.ar_credit_note_id AND n.status<>'VOID') ON c.ar_invoice_line_id=l.id
		WHERE l.ar_invoice_id=$1 GROUP BY l.id`, invoiceID)
	if err != nil {
		return nil, fmt.Errorf("ar: what is left of invoice %d: %w", invoiceID, err)
	}
	left := map[int64]creditedLine{}
	var id int64
	var texts [5]string
	var part bool
	_, err = pgx.ForEachRow(rows, []any{&id, &texts[0], &texts[1], &texts[2], &texts[3], &texts[4], &part}, func() error {
		var line creditedLine
		var err error
		var whole, value fx.Decimal
		for i, value := range []*fx.Decimal{&line.quantity, &line.subtotal, &line.tax, &whole, &value} {
			if *value, err = fx.ParseDecimal(texts[i]); err != nil {
				return err
			}
		}
		if part {
			line.wholeQuantity, line.wholeSubtotal = &whole, &value
		}
		left[id] = line
		return nil
	})
	return left, err
}

func (t *txRepo) insertCreditNote(ctx context.Context, creditNote *ARCreditNote, lines []creditedLine) error {
	const headerSQL = `
		INSERT INTO ar_credit_notes (
			number, customer_id, ar_invoice_id, return_delivery_order_id, currency, reason,
			subtotal, tax_amount, total, status, created_by, created_at, updated_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,'DRAFT',$10,NOW(),NOW())
		RETURNING id, created_at, updated_at`
	if err := t.tx.QueryRow(ctx, headerSQL, creditNote.Number, creditNote.CustomerID, creditNote.ARInvoiceID,
		nullInt64(creditNote.ReturnDeliveryOrderID), creditNote.Currency, creditNote.Reason,
		creditNote.Subtotal, creditNote.TaxAmount, creditNote.Total, creditNote.CreatedBy,
	).Scan(&creditNote.ID, &creditNote.CreatedAt, &creditNote.UpdatedAt); err != nil {
		return mapCreateCreditNoteError(err)
	}

	const lineSQL = `
		INSERT INTO ar_credit_note_lines (
			ar_credit_note_id, ar_invoice_line_id, return_delivery_order_line_id, product_id,
			description, quantity, unit_price, discount_pct, tax_pct, subtotal, tax_amount, total, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,NOW()) RETURNING id`
	for _, line := range lines {
		var id int64
		if err := t.tx.QueryRow(ctx, lineSQL, creditNote.ID, nullInt64(line.ARInvoiceLineID),
			nullInt64(line.ReturnDeliveryOrderLineID), line.ProductID, line.Description, line.Quantity,
			line.UnitPrice, line.DiscountPct, line.TaxPct, line.subtotal.String(), line.tax.String(), line.subtotal.Add(line.tax).String()).Scan(&id); err != nil {
			return err
		}
		if err := units.Keep(ctx, t.tx, units.CreditNoteLines, id, line.Written); err != nil {
			return err
		}
	}
	return nil
}

// CreditNoteCompanyID returns customers.company_id of the credit note's
// customer, or ErrCreditNoteNotFound.
func (r *Repository) CreditNoteCompanyID(ctx context.Context, id int64) (int64, error) {
	var companyID int64
	err := r.pool.QueryRow(ctx, `
		SELECT c.company_id
		FROM ar_credit_notes cn
		JOIN customers c ON c.id = cn.customer_id
		WHERE cn.id = $1`, id).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrCreditNoteNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("ar: load credit note %d company: %w", id, err)
	}
	return companyID, nil
}

func (r *Repository) GetARCreditNote(ctx context.Context, companyID, id int64) (*ARCreditNote, error) {
	const query = `
		SELECT cn.id, cn.number, cn.customer_id, cn.ar_invoice_id, cn.return_delivery_order_id,
		       cn.currency, cn.reason, cn.subtotal, cn.tax_amount, cn.total, cn.status,
		       cn.posted_at, cn.posted_by, cn.voided_at, cn.voided_by, cn.void_reason,
		       cn.created_by, cn.created_at, cn.updated_at, c.name, i.number, COALESCE(cn.account_id, 0), COALESCE(a.code || ' ' || a.name, '')
		FROM ar_credit_notes cn
		JOIN customers c ON c.id = cn.customer_id
		JOIN ar_invoices i ON i.id = cn.ar_invoice_id
		LEFT JOIN accounts a ON a.id = cn.account_id
		WHERE cn.id = $1 AND cn.company_id = $2`
	var note ARCreditNote
	var returnID, postedBy, voidedBy pgtype.Int8
	var postedAt, voidedAt pgtype.Timestamptz
	var voidReason pgtype.Text
	if err := r.pool.QueryRow(ctx, query, id, companyID).Scan(
		&note.ID, &note.Number, &note.CustomerID, &note.ARInvoiceID, &returnID,
		&note.Currency, &note.Reason, &note.Subtotal, &note.TaxAmount, &note.Total, &note.Status,
		&postedAt, &postedBy, &voidedAt, &voidedBy, &voidReason,
		&note.CreatedBy, &note.CreatedAt, &note.UpdatedAt, &note.CustomerName, &note.InvoiceNumber, &note.AccountID, &note.AccountName,
	); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrCreditNoteNotFound
		}
		return nil, err
	}
	note.ReturnDeliveryOrderID = returnID.Int64
	if postedAt.Valid {
		note.PostedAt = &postedAt.Time
	}
	if postedBy.Valid {
		note.PostedBy = &postedBy.Int64
	}
	if voidedAt.Valid {
		note.VoidedAt = &voidedAt.Time
	}
	if voidedBy.Valid {
		note.VoidedBy = &voidedBy.Int64
	}
	note.VoidReason = voidReason.String
	return &note, nil
}

func (r *Repository) GetARCreditNoteWithDetails(ctx context.Context, companyID, id int64) (*ARCreditNoteWithDetails, error) {
	note, err := r.GetARCreditNote(ctx, companyID, id)
	if err != nil {
		return nil, err
	}
	lines, err := r.listARCreditNoteLines(ctx, id)
	if err != nil {
		return nil, err
	}
	return &ARCreditNoteWithDetails{ARCreditNote: *note, Lines: lines}, nil
}

func (r *Repository) listARCreditNoteLines(ctx context.Context, id int64) ([]ARCreditNoteLine, error) {
	const query = `
		SELECT l.id, l.ar_credit_note_id, l.ar_invoice_line_id, l.return_delivery_order_line_id, l.product_id,
		       l.description, l.quantity, l.unit_price, l.discount_pct, l.tax_pct, l.subtotal, l.tax_amount, l.total, l.created_at,
		       CASE WHEN BOOL_OR(l.written_unit_id IS NOT NULL OR ROUND(l.unit_price, 2) <> l.unit_price) OVER () THEN COALESCE(l.written_unit, u.code) ELSE '' END
		FROM ar_credit_note_lines l JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id WHERE l.ar_credit_note_id = $1 ORDER BY l.id`
	rows, err := r.pool.Query(ctx, query, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lines []ARCreditNoteLine
	for rows.Next() {
		var line ARCreditNoteLine
		var invoiceLineID, returnLineID pgtype.Int8
		if err := rows.Scan(&line.ID, &line.ARCreditNoteID, &invoiceLineID, &returnLineID, &line.ProductID,
			&line.Description, &line.Quantity, &line.UnitPrice, &line.DiscountPct, &line.TaxPct,
			&line.Subtotal, &line.TaxAmount, &line.Total, &line.CreatedAt, &line.Unit); err != nil {
			return nil, err
		}
		line.ARInvoiceLineID = invoiceLineID.Int64
		line.ReturnDeliveryOrderLineID = returnLineID.Int64
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = line.ID
	}
	written, err := units.Of(ctx, r.pool, units.CreditNoteLines, ids)
	for i := range lines {
		lines[i].Written = written[lines[i].ID]
	}
	return lines, err
}

func (r *Repository) ListARCreditNotes(ctx context.Context, req ListARCreditNotesRequest) ([]ARCreditNote, error) {
	query := `
		SELECT cn.id, cn.number, cn.customer_id, cn.ar_invoice_id, cn.return_delivery_order_id,
		       cn.currency, cn.reason, cn.subtotal, cn.tax_amount, cn.total, cn.status,
		       cn.created_by, cn.created_at, cn.updated_at, c.name, i.number
		FROM ar_credit_notes cn
		JOIN customers c ON c.id = cn.customer_id
		JOIN ar_invoices i ON i.id = cn.ar_invoice_id WHERE c.company_id = $1`
	args := []any{req.CompanyID}
	if req.Status != "" {
		args = append(args, string(req.Status))
		query += fmt.Sprintf(" AND cn.status = $%d", len(args))
	}
	if req.CustomerID != 0 {
		args = append(args, req.CustomerID)
		query += fmt.Sprintf(" AND cn.customer_id = $%d", len(args))
	}
	if req.InvoiceID != 0 {
		args = append(args, req.InvoiceID)
		query += fmt.Sprintf(" AND cn.ar_invoice_id = $%d", len(args))
	}
	query += " ORDER BY cn.created_at DESC"
	if req.Limit > 0 {
		args = append(args, req.Limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	if req.Offset > 0 {
		args = append(args, req.Offset)
		query += fmt.Sprintf(" OFFSET $%d", len(args))
	}
	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notes []ARCreditNote
	for rows.Next() {
		var note ARCreditNote
		var returnID pgtype.Int8
		if err := rows.Scan(&note.ID, &note.Number, &note.CustomerID, &note.ARInvoiceID, &returnID,
			&note.Currency, &note.Reason, &note.Subtotal, &note.TaxAmount, &note.Total, &note.Status,
			&note.CreatedBy, &note.CreatedAt, &note.UpdatedAt, &note.CustomerName, &note.InvoiceNumber); err != nil {
			return nil, err
		}
		note.ReturnDeliveryOrderID = returnID.Int64
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

// Freer takes money of payments off an invoice, which it does not need any more. It becomes a
// credit of the customer.
type Freer func(ctx context.Context, tx pgx.Tx, invoiceID int64, amount fx.Decimal, actorID int64) error

// PostARCreditNote posts a DRAFT credit note and allocates amount to its
// invoice, in a READ COMMITTED transaction running postCreditNoteTx. With free
// it may be more than what is open.
func (r *Repository) PostARCreditNote(ctx context.Context, id, invoiceID, postedBy int64, amount float64, free Freer, journal func(context.Context, pgx.Tx) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var more func(fx.Decimal) error
	if free != nil {
		more = func(amount fx.Decimal) error { return free(ctx, tx, invoiceID, amount, postedBy) }
	}
	if err := postCreditNoteTx(ctx, &txRepo{tx: tx}, id, invoiceID, postedBy, amount, more); err != nil {
		return err
	}
	if err := journal(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// creditNotePostTx is the transactional surface of credit-note posting.
type creditNotePostTx interface {
	LockInvoicesForUpdate(ctx context.Context, ids []int64) ([]LockedInvoice, error)
	InvoiceBalancesTx(ctx context.Context, ids []int64) (map[int64]float64, error)
	// markCreditNotePosted moves a DRAFT credit note to POSTED and reports
	// whether it was DRAFT.
	markCreditNotePosted(ctx context.Context, id, postedBy int64) (bool, error)
	insertCreditNoteAllocation(ctx context.Context, id, invoiceID int64, amount float64) error
}

// postCreditNoteTx locks the invoice (the lock RegisterARPayment takes too),
// reads its balance with payments and credit notes both subtracted, and
// asks more to free what is above it before posting and allocating. Without
// more that is refused with ErrCreditExceedsBalance.
func postCreditNoteTx(ctx context.Context, tx creditNotePostTx, id, invoiceID, postedBy int64, amount float64, more func(fx.Decimal) error) error {
	ids := []int64{invoiceID}
	locked, err := tx.LockInvoicesForUpdate(ctx, ids)
	if err != nil {
		return err
	}
	if len(locked) != 1 {
		return ErrInvoiceNotFound
	}
	if locked[0].Status != ARStatusPosted && locked[0].Status != ARStatusPaid {
		return ErrInvalidStatus
	}
	balances, err := tx.InvoiceBalancesTx(ctx, ids)
	if err != nil {
		return err
	}
	available, err := fx.FromLegacyFloat(balances[invoiceID], 2)
	if err != nil {
		return err
	}
	requested, err := fx.FromLegacyFloat(amount, 2)
	if err != nil {
		return err
	}
	if requested.Cmp(available) > 0 {
		if more == nil {
			return ErrCreditExceedsBalance
		}
		if err := more(requested.Sub(available)); err != nil {
			return err
		}
	}
	posted, err := tx.markCreditNotePosted(ctx, id, postedBy)
	if err != nil {
		return err
	}
	if !posted {
		return ErrInvalidStatus
	}
	return tx.insertCreditNoteAllocation(ctx, id, invoiceID, amount)
}

func (t *txRepo) markCreditNotePosted(ctx context.Context, id, postedBy int64) (bool, error) {
	cmd, err := t.tx.Exec(ctx, `UPDATE ar_credit_notes SET status='POSTED', posted_at=NOW(), posted_by=$2, updated_at=NOW() WHERE id=$1 AND status='DRAFT'`, id, postedBy)
	if err != nil {
		return false, err
	}
	return cmd.RowsAffected() > 0, nil
}

func (t *txRepo) insertCreditNoteAllocation(ctx context.Context, id, invoiceID int64, amount float64) error {
	_, err := t.tx.Exec(ctx, `INSERT INTO ar_credit_note_allocations (ar_credit_note_id, ar_invoice_id, amount) VALUES ($1,$2,$3)`, id, invoiceID, amount)
	return err
}

func (r *Repository) VoidARCreditNote(ctx context.Context, companyID, id, voidedBy int64, reason string) error {
	cmd, err := r.pool.Exec(ctx, `UPDATE ar_credit_notes SET status='VOID', voided_at=NOW(), voided_by=$2, void_reason=$3, updated_at=NOW() WHERE id=$1 AND company_id=$4 AND status='DRAFT'`, id, voidedBy, strings.TrimSpace(reason), companyID)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrInvalidStatus
	}
	return nil
}

func nullInt64(value int64) any {
	if value == 0 {
		return nil
	}
	return value
}

// mapCreateCreditNoteError turns the live-return unique violation of an
// ar_credit_notes insert into ErrCreditNoteExists; other errors pass through.
func mapCreateCreditNoteError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_ar_credit_notes_return_delivery_live" {
		return ErrCreditNoteExists
	}
	return err
}
