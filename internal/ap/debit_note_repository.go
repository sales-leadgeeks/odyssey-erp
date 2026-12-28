package ap

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

func (r *pgRepository) CreateAPDebitNotesFromReturn(ctx context.Context, input CreateAPDebitNoteFromReturnInput) ([]APDebitNote, error) {
	var ids []int64
	// READ COMMITTED: a simultaneous debit note waits for the invoices and for its number.
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		q := r.q.WithTx(tx)
		returned, billed, err := goodsOfReturn(ctx, tx, q, input)
		if err != nil {
			return err
		}
		lines, err := credit(returned, billed)
		if err != nil {
			return err
		}
		for _, invoice := range slices.Sorted(maps.Keys(lines)) {
			id, err := createDebitNote(ctx, tx, q, input, invoice, lines[invoice])
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	notes := make([]APDebitNote, len(ids))
	for i, id := range ids {
		if err != nil {
			break
		}
		var note *APDebitNote
		if note, err = r.GetAPDebitNote(ctx, input.CompanyID, id); err == nil {
			notes[i] = *note
		}
	}
	return notes, err
}

func createDebitNote(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, input CreateAPDebitNoteFromReturnInput, invoiceID int64, lines []CreateAPDebitNoteLineInput) (int64, error) {
	invoice, err := q.GetAPInvoice(ctx, sqlc.GetAPInvoiceParams{ID: invoiceID, CompanyID: input.CompanyID})
	if err != nil {
		return 0, err
	}
	number, err := shared.NextDocumentNumber(ctx, tx, shared.DebitNoteNumbers, input.CompanyID, time.Now())
	if err != nil {
		return 0, err
	}
	zero := fx.MustDecimal("0")
	sum := amounts{zero, zero, zero}
	for _, line := range lines {
		sum = amounts{sum.net.Add(line.value.net), sum.tax.Add(line.value.tax), sum.total.Add(line.value.total)}
	}
	id, err := q.CreateAPDebitNote(ctx, sqlc.CreateAPDebitNoteParams{
		Number: number, SupplierID: invoice.SupplierID, ApInvoiceID: invoiceID, GoodsReturnGrnID: toNullInt64(&input.GoodsReturnGRNID), Currency: invoice.Currency, Reason: input.Reason,
		Subtotal: decimalToNumeric(sum.net), TaxAmount: decimalToNumeric(sum.tax), Total: decimalToNumeric(sum.total), Status: sqlc.ApDebitNoteStatusDRAFT, CreatedBy: input.CreatedBy,
	})
	if err != nil {
		return 0, err
	}
	for _, line := range lines {
		stored, err := q.CreateAPDebitNoteLine(ctx, sqlc.CreateAPDebitNoteLineParams{
			ApDebitNoteID: id, ApInvoiceLineID: toNullInt64(line.APInvoiceLineID), GoodsReturnGrnLineID: toNullInt64(line.GoodsReturnGRNLineID),
			ProductID: line.ProductID, Description: line.Description, Quantity: floatToNumeric(line.Quantity), UnitPrice: floatToNumeric(line.UnitPrice),
			DiscountPct: floatToNumeric(line.DiscountPct), TaxPct: floatToNumeric(line.TaxPct), Subtotal: decimalToNumeric(line.value.net), TaxAmount: decimalToNumeric(line.value.tax), Total: decimalToNumeric(line.value.total),
		})
		if err != nil {
			return 0, err
		}
		if err := units.Keep(ctx, tx, units.DebitNoteLines, stored, line.Written); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// goodsOfReturn reads what went back and what was billed of it, and holds the invoices.
func goodsOfReturn(ctx context.Context, tx pgx.Tx, q *sqlc.Queries, input CreateAPDebitNoteFromReturnInput) ([]returnedGoods, []billedGoods, error) {
	of := sqlc.ReturnedGoodsParams{ReturnID: input.GoodsReturnGRNID, CompanyID: input.CompanyID}
	rows, err := q.ReturnedGoods(ctx, of)
	if err != nil {
		return nil, nil, err
	}
	if len(rows) == 0 {
		return nil, nil, ErrReturnNotConfirmed
	}
	receiptLines, orders := make([]int64, len(rows)), []int64{}
	for i, row := range rows {
		if receiptLines[i] = row.GrnLineID; row.PoID != 0 {
			orders = append(orders, row.PoID)
		}
	}
	if err := q.LockInvoicesOfReceipts(ctx, sqlc.LockInvoicesOfReceiptsParams{ReceiptLines: receiptLines, Orders: orders, CompanyID: input.CompanyID}); err != nil {
		return nil, nil, err
	}
	// Once more: somebody who had the invoices may have credited some of it.
	if rows, err = q.ReturnedGoods(ctx, of); err != nil {
		return nil, nil, err
	}
	returned := make([]returnedGoods, len(rows))
	for i, row := range rows {
		returned[i] = returnedGoods{ID: row.ID, GRNLineID: row.GrnLineID, ProductID: row.ProductID, POID: row.PoID}
		if err := parseDecimals(map[*fx.Decimal]string{&returned[i].Returned: row.Returned, &returned[i].Kept: row.Kept, &returned[i].Unbilled: row.Unbilled}); err != nil {
			return nil, nil, err
		}
	}
	lines, err := q.BilledGoods(ctx, sqlc.BilledGoodsParams{ReceiptLines: receiptLines, Orders: orders, CompanyID: input.CompanyID})
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(lines))
	for i, l := range lines {
		ids[i] = l.ID
	}
	written, err := units.Of(ctx, tx, units.BillLines, ids)
	if err != nil {
		return nil, nil, err
	}
	billed := make([]billedGoods, len(lines))
	for i, l := range lines {
		b := billedGoods{ID: l.ID, InvoiceID: l.ApInvoiceID, GRNLineID: l.GrnLineID, POID: l.PoID, ProductID: l.ProductID, Description: l.Description, Written: written[l.ID]}
		var price, discount, tax fx.Decimal
		if err := parseDecimals(map[*fx.Decimal]string{&b.Whole: l.Quantity, &b.Net: l.Net, &price: l.UnitPrice, &discount: l.DiscountPct, &tax: l.TaxPct, &b.Quantity: l.QuantityLeft, &b.Left.net: l.NetLeft, &b.Left.tax: l.TaxLeft}); err != nil {
			return nil, nil, err
		}
		b.UnitPrice, b.DiscountPct, b.TaxPct = price.Float64(), discount.Float64(), tax.Float64()
		b.Left.total = b.Left.net.Add(b.Left.tax)
		billed[i] = b
	}
	return returned, billed, nil
}

func parseDecimals(texts map[*fx.Decimal]string) (err error) {
	for value, text := range texts {
		if *value, err = fx.ParseDecimal(text); err != nil {
			return err
		}
	}
	return nil
}

func (r *pgRepository) GetAPDebitNote(ctx context.Context, companyID, id int64) (*APDebitNote, error) {
	row, err := r.q.GetAPDebitNote(ctx, sqlc.GetAPDebitNoteParams{ID: id, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrDebitNoteNotFound
	}
	if err != nil {
		return nil, err
	}
	return mapAPDebitNote(row), nil
}

func (r *pgRepository) GetAPDebitNoteWithDetails(ctx context.Context, companyID, id int64) (*APDebitNoteWithDetails, error) {
	note, err := r.GetAPDebitNote(ctx, companyID, id)
	if err != nil {
		return nil, err
	}
	rows, err := r.q.ListAPDebitNoteLines(ctx, id)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	written, err := units.Of(ctx, r.pool, units.DebitNoteLines, ids)
	if err != nil {
		return nil, err
	}
	lines := make([]APDebitNoteLine, len(rows))
	for i, row := range rows {
		lines[i] = APDebitNoteLine{Unit: row.Unit, Written: written[row.ID], ID: row.ID, APDebitNoteID: row.ApDebitNoteID, APInvoiceLineID: toInt64Ptr(row.ApInvoiceLineID), GoodsReturnGRNLineID: toInt64Ptr(row.GoodsReturnGrnLineID), ProductID: row.ProductID, Description: row.Description, Quantity: numericToFloat(row.Quantity), UnitPrice: numericToFloat(row.UnitPrice), DiscountPct: numericToFloat(row.DiscountPct), TaxPct: numericToFloat(row.TaxPct), Subtotal: numericToFloat(row.Subtotal), TaxAmount: numericToFloat(row.TaxAmount), Total: numericToFloat(row.Total), CreatedAt: safeTime(row.CreatedAt)}
	}
	return &APDebitNoteWithDetails{APDebitNote: *note, Lines: lines}, nil
}

func (r *pgRepository) ListAPDebitNotes(ctx context.Context, req ListAPDebitNotesRequest) ([]APDebitNote, error) {
	query := `SELECT d.id, d.number, d.supplier_id, COALESCE(s.name, ''), d.ap_invoice_id, d.goods_return_grn_id, d.currency, d.reason, d.subtotal, d.tax_amount, d.total, d.status, d.posted_at, d.posted_by, d.voided_at, d.voided_by, d.void_reason, d.created_by, d.created_at, d.updated_at, COALESCE(i.number, '') FROM ap_debit_notes d LEFT JOIN suppliers s ON s.id=d.supplier_id LEFT JOIN ap_invoices i ON i.id=d.ap_invoice_id WHERE (i.company_id=$1 OR (i.company_id IS NULL AND s.company_id=$1))`
	args := []any{req.CompanyID}
	if req.Status != "" {
		args = append(args, string(req.Status))
		query += fmt.Sprintf(" AND d.status=$%d", len(args))
	}
	if req.SupplierID != 0 {
		args = append(args, req.SupplierID)
		query += fmt.Sprintf(" AND d.supplier_id=$%d", len(args))
	}
	if req.InvoiceID != 0 {
		args = append(args, req.InvoiceID)
		query += fmt.Sprintf(" AND d.ap_invoice_id=$%d", len(args))
	}
	query += " ORDER BY d.created_at DESC"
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
	notes := make([]APDebitNote, 0)
	for rows.Next() {
		var row sqlc.GetAPDebitNoteRow
		if err := rows.Scan(&row.ID, &row.Number, &row.SupplierID, &row.SupplierName, &row.ApInvoiceID, &row.GoodsReturnGrnID, &row.Currency, &row.Reason, &row.Subtotal, &row.TaxAmount, &row.Total, &row.Status, &row.PostedAt, &row.PostedBy, &row.VoidedAt, &row.VoidedBy, &row.VoidReason, &row.CreatedBy, &row.CreatedAt, &row.UpdatedAt, &row.InvoiceNumber); err != nil {
			return nil, err
		}
		notes = append(notes, *mapAPDebitNote(row))
	}
	return notes, rows.Err()
}

// Freer takes money of payments off an invoice, which it does not need any more. It becomes a
// credit with the supplier. net/gross is how much of a note is without VAT, on which tax is withheld.
type Freer func(ctx context.Context, tx pgx.Tx, invoiceID int64, amount, net, gross fx.Decimal, actorID int64) error

// PostAPDebitNote posts the note against what is open on the invoice, and then runs journal on the
// same transaction. net is the amount without VAT. Before it calls untax for the tax that was withheld with the invoice.
// With free it may be more than is open; without it is refused then.
func (r *pgRepository) PostAPDebitNote(ctx context.Context, companyID, id, invoiceID, postedBy int64, amount, net float64, untax func(ctx context.Context, tx pgx.Tx, net fx.Decimal) error, free Freer, journal func(context.Context, pgx.Tx) error) error {
	requested, err := fx.FromLegacyFloat(amount, 2)
	if err != nil {
		return err
	}
	taxed, err := fx.FromLegacyFloat(net, 2)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		locked, err := (&pgTxRepository{tx: tx}).LockInvoices(ctx, []int64{invoiceID})
		if err != nil {
			return err
		}
		invoice, ok := locked[invoiceID]
		if !ok {
			return ErrInvoiceNotFound
		}
		if invoice.Status != APStatusPosted && invoice.Status != APStatusPaid {
			return ErrInvalidStatus
		}
		if invoice.InBatch {
			return ErrInPaymentBatch
		}
		if err := untax(ctx, tx, taxed); err != nil {
			return err
		}
		if locked, err = (&pgTxRepository{tx: tx}).LockInvoices(ctx, []int64{invoiceID}); err != nil {
			return err
		}
		if balance := locked[invoiceID].Balance; requested.Cmp(balance) > 0 {
			if free == nil {
				return ErrDebitExceedsBalance
			}
			if err := free(ctx, tx, invoiceID, requested.Sub(balance), taxed, requested, postedBy); err != nil {
				return err
			}
		}
		cmd, err := tx.Exec(ctx, `UPDATE ap_debit_notes SET status='POSTED', posted_at=NOW(), posted_by=$2, updated_at=NOW() WHERE id=$1 AND company_id=$3 AND status='DRAFT'`, id, postedBy, companyID)
		if err != nil {
			return err
		}
		if cmd.RowsAffected() == 0 {
			return ErrInvalidStatus
		}
		if _, err := tx.Exec(ctx, `INSERT INTO ap_debit_note_allocations (ap_debit_note_id, ap_invoice_id, amount) VALUES ($1,$2,$3)`, id, invoiceID, amount); err != nil {
			return err
		}
		return journal(ctx, tx)
	})
}

func (r *pgRepository) VoidAPDebitNote(ctx context.Context, companyID, id, voidedBy int64, reason string) error {
	cmd, err := r.pool.Exec(ctx, `UPDATE ap_debit_notes SET status='VOID', voided_at=NOW(), voided_by=$2, void_reason=$3, updated_at=NOW() WHERE id=$1 AND company_id=$4 AND status='DRAFT'`, id, voidedBy, strings.TrimSpace(reason), companyID)
	if err != nil {
		return err
	}
	if cmd.RowsAffected() == 0 {
		return ErrInvalidStatus
	}
	return nil
}

func mapAPDebitNote(row sqlc.GetAPDebitNoteRow) *APDebitNote {
	return &APDebitNote{ID: row.ID, Number: row.Number, SupplierID: row.SupplierID, SupplierName: row.SupplierName, APInvoiceID: row.ApInvoiceID, InvoiceNumber: row.InvoiceNumber, GoodsReturnGRNID: toInt64Ptr(row.GoodsReturnGrnID), AccountID: row.AccountID, AccountName: row.AccountName, Currency: row.Currency, Reason: row.Reason, Subtotal: numericToFloat(row.Subtotal), TaxAmount: numericToFloat(row.TaxAmount), Total: numericToFloat(row.Total), Status: APDebitNoteStatus(row.Status), PostedAt: timestampToTime(row.PostedAt), PostedBy: toInt64Ptr(row.PostedBy), VoidedAt: timestampToTime(row.VoidedAt), VoidedBy: toInt64Ptr(row.VoidedBy), VoidReason: toStrPtr(row.VoidReason), CreatedBy: row.CreatedBy, CreatedAt: safeTime(row.CreatedAt), UpdatedAt: safeTime(row.UpdatedAt)}
}
