package ar

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/aging"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Repository provides PostgreSQL backed persistence for AR.
type Repository struct {
	pool *pgxpool.Pool
}

// NewRepository constructs a repository.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool}
}

// ErrNotFound indicates resource not found.
var ErrNotFound = errors.New("ar: not found")

// --- Company scoping ---

// An invoice belongs to the company of its customer, and a payment to that of its invoice. The database fills it in
// (migration 000225).

// InvoiceCompanyID returns customers.company_id of the invoice's customer,
// or ErrInvoiceNotFound when the invoice does not exist.
func (r *Repository) InvoiceCompanyID(ctx context.Context, invoiceID int64) (int64, error) {
	var companyID int64
	err := r.pool.QueryRow(ctx, `
		SELECT c.company_id
		FROM ar_invoices i
		JOIN customers c ON c.id = i.customer_id
		WHERE i.id = $1`, invoiceID).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrInvoiceNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("ar: load invoice %d company: %w", invoiceID, err)
	}
	return companyID, nil
}

// CustomerCompanyID returns customers.company_id, or ErrCustomerNotFound.
func (r *Repository) CustomerCompanyID(ctx context.Context, customerID int64) (int64, error) {
	var companyID int64
	err := r.pool.QueryRow(ctx, `SELECT company_id FROM customers WHERE id = $1`, customerID).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrCustomerNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("ar: load customer %d company: %w", customerID, err)
	}
	return companyID, nil
}

// PaymentCompanyID returns the company of a payment, or ErrNotFound when the
// payment does not exist.
func (r *Repository) PaymentCompanyID(ctx context.Context, paymentID int64) (int64, error) {
	var companyID int64
	err := r.pool.QueryRow(ctx, `
		SELECT company_id FROM ar_payments WHERE id = $1 AND company_id IS NOT NULL`, paymentID).Scan(&companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("ar: load payment %d company: %w", paymentID, err)
	}
	return companyID, nil
}

// --- Invoice Operations ---

// CreateARInvoice creates a new AR invoice.
func (r *Repository) CreateARInvoice(ctx context.Context, input CreateARInvoiceInput) (*ARInvoice, error) {
	query := `
		INSERT INTO ar_invoices (
			number, customer_id, so_id, delivery_order_id, currency,
			subtotal, tax_amount, total, status, due_at, created_by, created_at, updated_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'DRAFT', $9, $10, NOW(), NOW())
		RETURNING id, created_at, updated_at`

	var inv ARInvoice
	var soID, doID, createdBy pgtype.Int8

	if input.SOID > 0 {
		soID = pgtype.Int8{Int64: input.SOID, Valid: true}
	}
	if input.DeliveryOrderID > 0 {
		doID = pgtype.Int8{Int64: input.DeliveryOrderID, Valid: true}
	}
	if input.CreatedBy > 0 {
		createdBy = pgtype.Int8{Int64: input.CreatedBy, Valid: true}
	}

	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		amounts, err := invoiceAmounts(ctx, tx, &input)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, query,
			input.Number,
			input.CustomerID,
			soID,
			doID,
			input.Currency,
			input.Subtotal,
			input.TaxAmount,
			input.Total,
			input.DueDate,
			createdBy,
		).Scan(&inv.ID, &inv.CreatedAt, &inv.UpdatedAt); err != nil {
			return err
		}
		for i, line := range input.Lines {
			if err := insertInvoiceLine(ctx, tx, inv.ID, line, amounts[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapCreateInvoiceError(err, input.Number)
	}

	inv.Number = input.Number
	inv.CustomerID = input.CustomerID
	inv.SOID = input.SOID
	inv.DeliveryOrderID = input.DeliveryOrderID
	inv.Currency = input.Currency
	inv.Subtotal = input.Subtotal
	inv.TaxAmount = input.TaxAmount
	inv.Total = input.Total
	inv.Status = ARStatusDraft
	inv.DueAt = input.DueDate
	inv.CreatedBy = input.CreatedBy

	return &inv, nil
}

// lineAmounts is what a line of an invoice or a credit note comes to, before tax and the tax, each in cents.
func lineAmounts(quantity, unitPrice, discountPct, taxPct float64) (subtotal, tax fx.Decimal, err error) {
	var figures [4]fx.Decimal
	for i, value := range []float64{quantity, unitPrice, discountPct, taxPct} {
		if figures[i], err = fx.FromLegacyFloat(value, 6); err != nil {
			return subtotal, tax, err
		}
	}
	hundred := fx.MustDecimal("100")
	subtotal = figures[0].Mul(figures[1]).Mul(hundred.Sub(figures[2])).Div(hundred).Round(2)
	return subtotal, subtotal.Mul(figures[3]).Div(hundred).Round(2), nil
}

// lineMoney is what a line comes to before tax, and the tax.
type lineMoney struct{ subtotal, tax fx.Decimal }

// invoiceAmounts are those of the lines of an invoice. Where some of them bill a part of an order in a further unit, the
// totals of the invoice are made of them. Two invoices for the same line of an order wait for each other, or neither
// would know what the other has.
func invoiceAmounts(ctx context.Context, tx pgx.Tx, input *CreateARInvoiceInput) ([]lineMoney, error) {
	amounts, parts := make([]lineMoney, len(input.Lines)), false
	billed := map[int64][2]fx.Decimal{} // by lines before this one, which are not stored yet
	for i, line := range input.Lines {
		var err error
		if amounts[i].subtotal, amounts[i].tax, err = lineAmounts(line.Quantity, line.UnitPrice, line.DiscountPct, line.TaxPct); err != nil {
			return nil, err
		}
		if !line.OfOrder || line.DeliveryOrderLineID <= 0 {
			continue
		}
		parts = true
		var order int64
		if err := tx.QueryRow(ctx, `SELECT s.id FROM sales_order_lines s JOIN delivery_order_lines d ON d.sales_order_line_id=s.id WHERE d.id=$1 FOR NO KEY UPDATE OF s`, line.DeliveryOrderLineID).Scan(&order); err != nil {
			return nil, fmt.Errorf("ar: order of delivery line %d: %w", line.DeliveryOrderLineID, err)
		}
		var texts [4]string
		if err := tx.QueryRow(ctx, `SELECT s.quantity::text,ROUND(COALESCE(s.written_qty*s.written_price,s.quantity*s.unit_price)-s.discount_amount,2)::text,COALESCE(b.quantity,0)::text,COALESCE(b.subtotal,0)::text
			FROM sales_order_lines s LEFT JOIN LATERAL (SELECT SUM(l.quantity) AS quantity,SUM(l.subtotal) AS subtotal FROM ar_invoice_lines l JOIN ar_invoices i ON i.id=l.ar_invoice_id AND i.status<>'VOID'
				JOIN delivery_order_lines d ON d.id=l.delivery_order_line_id WHERE d.sales_order_line_id=s.id) b ON TRUE WHERE s.id=$1`, order).Scan(&texts[0], &texts[1], &texts[2], &texts[3]); err != nil {
			return nil, fmt.Errorf("ar: what is billed of an order: %w", err)
		}
		var of [4]fx.Decimal
		for k := range texts {
			if of[k], err = fx.ParseDecimal(texts[k]); err != nil {
				return nil, err
			}
		}
		before, quantity := billed[order], fx.Exact(line.Quantity)
		amounts[i].subtotal = units.Part(of[1], of[0], of[2].Add(before[0]), of[3].Add(before[1]), quantity)
		amounts[i].tax = amounts[i].subtotal.Mul(fx.Exact(line.TaxPct)).Div(fx.MustDecimal("100")).Round(2)
		billed[order] = [2]fx.Decimal{before[0].Add(quantity), before[1].Add(amounts[i].subtotal)}
	}
	if parts {
		var subtotal, tax fx.Decimal
		for _, a := range amounts {
			subtotal, tax = subtotal.Add(a.subtotal), tax.Add(a.tax)
		}
		input.Subtotal, input.TaxAmount, input.Total = subtotal.Float64(), tax.Float64(), subtotal.Add(tax).Float64()
		if input.Total <= 0 {
			return nil, ErrNothingToBill
		}
	}
	return amounts, nil
}

func insertInvoiceLine(ctx context.Context, tx pgx.Tx, invoiceID int64, line CreateARInvoiceLineInput, money lineMoney) error {
	subtotal, taxAmount := money.subtotal, money.tax
	total := subtotal.Add(taxAmount)

	query := `
		INSERT INTO ar_invoice_lines (
			ar_invoice_id, delivery_order_line_id, product_id, description,
			quantity, unit_price, discount_pct, tax_pct,
			subtotal, tax_amount, total, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW()) RETURNING id`

	var doLineID pgtype.Int8
	if line.DeliveryOrderLineID > 0 {
		doLineID = pgtype.Int8{Int64: line.DeliveryOrderLineID, Valid: true}
	}

	var id int64
	err := tx.QueryRow(ctx, query,
		invoiceID,
		doLineID,
		line.ProductID,
		line.Description,
		line.Quantity,
		line.UnitPrice,
		line.DiscountPct,
		line.TaxPct,
		subtotal.String(),
		taxAmount.String(),
		total.String(),
	).Scan(&id)
	if err != nil {
		return err
	}
	return units.Keep(ctx, tx, units.InvoiceLines, id, line.Written)
}

// GetARInvoice retrieves an invoice of a company.
func (r *Repository) GetARInvoice(ctx context.Context, companyID, id int64) (*ARInvoice, error) {
	query := `
		SELECT id, number, customer_id, so_id, delivery_order_id, currency,
			subtotal, tax_amount, total, status, due_at,
			posted_at, posted_by, voided_at, voided_by, void_reason,
			created_by, created_at, updated_at, COALESCE(opening_id, 0), issued_on
		FROM ar_invoices
		WHERE id = $1 AND company_id = $2`

	var inv ARInvoice
	var soID, doID, postedBy, voidedBy, createdBy pgtype.Int8
	var postedAt, voidedAt pgtype.Timestamptz
	var voidReason pgtype.Text
	var subtotal, taxAmount pgtype.Numeric

	err := r.pool.QueryRow(ctx, query, id, companyID).Scan(
		&inv.ID, &inv.Number, &inv.CustomerID, &soID, &doID, &inv.Currency,
		&subtotal, &taxAmount, &inv.Total, &inv.Status, &inv.DueAt,
		&postedAt, &postedBy, &voidedAt, &voidedBy, &voidReason,
		&createdBy, &inv.CreatedAt, &inv.UpdatedAt, &inv.OpeningID, &inv.IssuedOn,
	)

	if err == pgx.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	inv.SOID = soID.Int64
	inv.DeliveryOrderID = doID.Int64
	inv.Subtotal = numericToFloat64(subtotal)
	inv.TaxAmount = numericToFloat64(taxAmount)
	inv.CreatedBy = createdBy.Int64

	if postedAt.Valid {
		inv.PostedAt = &postedAt.Time
	}
	if postedBy.Valid {
		inv.PostedBy = &postedBy.Int64
	}
	if voidedAt.Valid {
		inv.VoidedAt = &voidedAt.Time
	}
	if voidedBy.Valid {
		inv.VoidedBy = &voidedBy.Int64
	}
	if voidReason.Valid {
		inv.VoidReason = voidReason.String
	}
	if err := r.loadInvoiceValuation(ctx, companyID, id, &inv); err != nil {
		return nil, err
	}

	return &inv, nil
}

// loadInvoiceValuation reads NUMERIC columns as text. The legacy float fields
// above remain projections for templates; they are not used for valuation.
func (r *Repository) loadInvoiceValuation(ctx context.Context, companyID, id int64, inv *ARInvoice) error {
	var original, base, rate, source, currency, baseCurrency string
	var rateDate, lockedAt time.Time
	err := r.pool.QueryRow(ctx, `SELECT COALESCE(i.currency,''), COALESCE(i.original_currency_amount,i.total,0)::text,
		COALESCE(i.base_currency,co.base_currency,'IDR'), COALESCE(i.base_amount,0)::text, COALESCE(i.fx_rate,0)::text,
		COALESCE(fx_rate_date, DATE '0001-01-01'), COALESCE(fx_rate_source,''),
		COALESCE(fx_rate_locked_at, TIMESTAMPTZ '0001-01-01') FROM ar_invoices i JOIN customers c ON c.id=i.customer_id JOIN companies co ON co.id=c.company_id WHERE i.id=$1 AND i.company_id=$2`, id, companyID).
		Scan(&currency, &original, &baseCurrency, &base, &rate, &rateDate, &source, &lockedAt)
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

func (r *Repository) GetARInvoiceByDelivery(ctx context.Context, companyID, deliveryOrderID int64) (*ARInvoice, error) {
	var id int64
	err := r.pool.QueryRow(ctx, `
		SELECT id FROM ar_invoices
		WHERE company_id = $2 AND delivery_order_id = $1 AND status IN ('POSTED', 'PAID')
		ORDER BY id DESC LIMIT 1`, deliveryOrderID, companyID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvoiceNotFound
	}
	if err != nil {
		return nil, err
	}
	return r.GetARInvoice(ctx, companyID, id)
}

// GetARInvoiceWithDetails retrieves an invoice with lines and payments.
func (r *Repository) GetARInvoiceWithDetails(ctx context.Context, companyID, id int64) (*ARInvoiceWithDetails, error) {
	inv, err := r.GetARInvoice(ctx, companyID, id)
	if err != nil {
		return nil, err
	}

	// Get customer name
	var customerName string
	_ = r.pool.QueryRow(ctx, "SELECT name FROM customers WHERE id = $1 AND company_id = $2", inv.CustomerID, companyID).Scan(&customerName)
	inv.CustomerName = customerName

	// Get lines
	lines, err := r.ListARInvoiceLines(ctx, id)
	if err != nil {
		return nil, err
	}

	// Get payments
	payments, err := r.ListInvoicePayments(ctx, id)
	if err != nil {
		return nil, err
	}

	// Get balance
	_, paidAmount, balance, _ := r.GetInvoiceBalance(ctx, companyID, id)

	return &ARInvoiceWithDetails{
		ARInvoice:  *inv,
		Lines:      lines,
		Payments:   payments,
		PaidAmount: paidAmount,
		Balance:    balance,
	}, nil
}

// ListARInvoices returns the invoices of req.CompanyID (through the
// customer's company) with optional filtering. A zero CompanyID matches
// nothing.
func (r *Repository) ListARInvoices(ctx context.Context, req ListARInvoicesRequest) ([]ARInvoice, error) {
	// Columns are qualified because the customer join makes bare created_at
	// and id ambiguous.
	query := `
		SELECT i.id, i.number, i.customer_id, i.so_id, i.delivery_order_id, i.currency,
			i.subtotal, i.tax_amount, i.total, i.status, i.due_at,
			i.posted_at, i.posted_by, i.voided_at, i.voided_by, i.void_reason,
			i.created_by, i.created_at, i.updated_at,
			COALESCE(c.name, '')
		FROM ar_invoices i
		JOIN customers c ON c.id = i.customer_id
		WHERE c.company_id = $1`

	args := []any{req.CompanyID}
	argNum := 2

	if req.Status != "" {
		query += fmt.Sprintf(" AND i.status = $%d", argNum)
		args = append(args, string(req.Status))
		argNum++
	}
	if req.CustomerID > 0 {
		query += fmt.Sprintf(" AND i.customer_id = $%d", argNum)
		args = append(args, req.CustomerID)
		argNum++
	}
	if !req.FromDate.IsZero() {
		query += fmt.Sprintf(" AND i.created_at >= $%d", argNum)
		args = append(args, req.FromDate)
		argNum++
	}
	if !req.ToDate.IsZero() {
		query += fmt.Sprintf(" AND i.created_at <= $%d", argNum)
		args = append(args, req.ToDate)
		argNum++
	}

	query += " ORDER BY i.created_at DESC"

	if req.Limit > 0 {
		query += fmt.Sprintf(" LIMIT $%d", argNum)
		args = append(args, req.Limit)
		argNum++
	}
	if req.Offset > 0 {
		query += fmt.Sprintf(" OFFSET $%d", argNum)
		args = append(args, req.Offset)
	}

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var invoices []ARInvoice
	for rows.Next() {
		var inv ARInvoice
		var soID, doID, postedBy, voidedBy, createdBy pgtype.Int8
		var postedAt, voidedAt pgtype.Timestamptz
		var voidReason pgtype.Text
		var subtotal, taxAmount pgtype.Numeric

		err := rows.Scan(
			&inv.ID, &inv.Number, &inv.CustomerID, &soID, &doID, &inv.Currency,
			&subtotal, &taxAmount, &inv.Total, &inv.Status, &inv.DueAt,
			&postedAt, &postedBy, &voidedAt, &voidedBy, &voidReason,
			&createdBy, &inv.CreatedAt, &inv.UpdatedAt,
			&inv.CustomerName,
		)
		if err != nil {
			return nil, err
		}

		inv.SOID = soID.Int64
		inv.DeliveryOrderID = doID.Int64
		inv.Subtotal = numericToFloat64(subtotal)
		inv.TaxAmount = numericToFloat64(taxAmount)
		inv.CreatedBy = createdBy.Int64

		if postedAt.Valid {
			inv.PostedAt = &postedAt.Time
		}
		if postedBy.Valid {
			inv.PostedBy = &postedBy.Int64
		}
		if voidedAt.Valid {
			inv.VoidedAt = &voidedAt.Time
		}
		if voidedBy.Valid {
			inv.VoidedBy = &voidedBy.Int64
		}
		if voidReason.Valid {
			inv.VoidReason = voidReason.String
		}

		invoices = append(invoices, inv)
	}

	return invoices, nil
}

// ListARInvoiceLines returns line items for an invoice.
func (r *Repository) ListARInvoiceLines(ctx context.Context, invoiceID int64) ([]ARInvoiceLine, error) {
	query := `
		SELECT l.id, l.ar_invoice_id, l.delivery_order_line_id, l.product_id,
			l.description, l.quantity, l.unit_price, l.discount_pct, l.tax_pct,
			l.subtotal, l.tax_amount, l.total, l.created_at, CASE WHEN BOOL_OR(l.written_unit_id IS NOT NULL OR ROUND(l.unit_price, 2) <> l.unit_price) OVER () THEN COALESCE(l.written_unit, u.code) ELSE '' END
		FROM ar_invoice_lines l JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id
		WHERE l.ar_invoice_id = $1
		ORDER BY l.id`

	rows, err := r.pool.Query(ctx, query, invoiceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var lines []ARInvoiceLine
	for rows.Next() {
		var line ARInvoiceLine
		var doLineID pgtype.Int8

		err := rows.Scan(
			&line.ID, &line.ARInvoiceID, &doLineID, &line.ProductID,
			&line.Description, &line.Quantity, &line.UnitPrice, &line.DiscountPct, &line.TaxPct,
			&line.Subtotal, &line.TaxAmount, &line.Total, &line.CreatedAt, &line.Unit,
		)
		if err != nil {
			return nil, err
		}

		line.DeliveryOrderLineID = doLineID.Int64
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = line.ID
	}
	written, err := units.Of(ctx, r.pool, units.InvoiceLines, ids)
	for i := range lines {
		lines[i].Written = written[lines[i].ID]
	}
	return lines, err
}

// GetInvoiceBalance returns the balance for an invoice.
func (r *Repository) GetInvoiceBalance(ctx context.Context, companyID, id int64) (total, paid, balance float64, err error) {
	query := `
			SELECT 
				i.total,
				COALESCE(pa.paid_amount, 0) + COALESCE(cna.credit_amount, 0) AS paid_amount,
				i.total - COALESCE(pa.paid_amount, 0) - COALESCE(cna.credit_amount, 0) AS balance
			FROM ar_invoices i
			LEFT JOIN (
				SELECT ar_invoice_id, SUM(amount) AS paid_amount
				FROM ar_payment_allocations
				GROUP BY ar_invoice_id
			) pa ON pa.ar_invoice_id = i.id
			LEFT JOIN (
				SELECT ar_invoice_id, SUM(amount) AS credit_amount
				FROM ar_credit_note_allocations
				GROUP BY ar_invoice_id
			) cna ON cna.ar_invoice_id = i.id
			WHERE i.id = $1 AND i.company_id = $2
			GROUP BY i.id, pa.paid_amount, cna.credit_amount`

	err = r.pool.QueryRow(ctx, query, id, companyID).Scan(&total, &paid, &balance)
	if err == pgx.ErrNoRows {
		return 0, 0, 0, ErrNotFound
	}
	return
}

// CountInvoicesByDelivery counts the live (not VOID) invoices of a delivery
// order; a voided invoice does not block invoicing it again.
func (r *Repository) CountInvoicesByDelivery(ctx context.Context, companyID, deliveryOrderID int64) (int, error) {
	var count int
	err := r.pool.QueryRow(ctx,
		"SELECT COUNT(*) FROM ar_invoices WHERE company_id = $2 AND delivery_order_id = $1 AND status <> 'VOID'",
		deliveryOrderID, companyID,
	).Scan(&count)
	return count, err
}

// GenerateInvoiceNumber returns the next number of a company.
func (r *Repository) GenerateInvoiceNumber(ctx context.Context, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, r.pool, shared.ReceivableNumbers, companyID, time.Now())
}

// --- Payment Operations ---

// PaymentByNumber implements RepositoryPort.
func (r *Repository) PaymentByNumber(ctx context.Context, companyID int64, number string) (id int64, err error) {
	err = r.pool.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM ar_payments WHERE number=$1 AND company_id=$2`, number, companyID).Scan(&id)
	return id, err
}

// OpenInvoices implements Service.OpenInvoices.
func (r *Repository) OpenInvoices(ctx context.Context, companyID, first int64) ([]OpenInvoice, error) {
	return sqlc.New(r.pool).InvoicesToCollect(ctx, sqlc.InvoicesToCollectParams{CompanyID: companyID, First: first})
}

// ListARPayments returns the payments of a company. An advance names no invoice.
func (r *Repository) ListARPayments(ctx context.Context, companyID int64) ([]ARPayment, error) {
	// Columns are qualified because the joins make bare id, number and
	// created_at ambiguous.
	query := `
		SELECT p.id, p.number, COALESCE(p.ar_invoice_id, 0), p.amount, p.paid_at, p.method, p.note,
			p.created_by, p.created_at, p.updated_at,
			COALESCE(i.number, ''), COALESCE(c.name, ''),
			p.reverses_id IS NULL AND p.refunds_id IS NULL AND NOT EXISTS (SELECT 1 FROM ar_payments r WHERE r.reverses_id = p.id)
				AND p.opening_id IS NULL AND (p.on_account OR p.advance_account_id IS NOT NULL OR EXISTS (SELECT 1 FROM ar_payment_allocations a WHERE a.ar_payment_id = p.id)),
			CASE WHEN p.advance_account_id IS NOT NULL THEN COALESCE(p.refunds_id, p.reverses_id, p.id) ELSE 0 END
		FROM ar_payments p
		LEFT JOIN ar_invoices i ON i.id = p.ar_invoice_id
		JOIN customers c ON c.id = COALESCE(p.customer_id, i.customer_id)
		WHERE c.company_id = $1
		ORDER BY p.paid_at DESC, p.id DESC`

	rows, err := r.pool.Query(ctx, query, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var payments []ARPayment
	for rows.Next() {
		var p ARPayment
		var createdBy pgtype.Int8

		err := rows.Scan(
			&p.ID, &p.Number, &p.ARInvoiceID, &p.Amount, &p.PaidAt, &p.Method, &p.Note,
			&createdBy, &p.CreatedAt, &p.UpdatedAt,
			&p.InvoiceNumber, &p.CustomerName, &p.Reversible, &p.AdvanceID,
		)
		if err != nil {
			return nil, err
		}

		p.CreatedBy = createdBy.Int64
		payments = append(payments, p)
	}

	return payments, nil
}

// ListInvoicePayments returns payments allocated to an invoice.
func (r *Repository) ListInvoicePayments(ctx context.Context, invoiceID int64) ([]ARPaymentSummary, error) {
	query := `
		SELECT p.id, p.number, p.amount, p.paid_at, p.method, p.note, pa.amount AS allocated_amount
		FROM ar_payments p
		JOIN ar_payment_allocations pa ON pa.ar_payment_id = p.id
		WHERE pa.ar_invoice_id = $1
		ORDER BY p.paid_at`

	rows, err := r.pool.Query(ctx, query, invoiceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var payments []ARPaymentSummary
	for rows.Next() {
		var p ARPaymentSummary
		err := rows.Scan(&p.ID, &p.Number, &p.Amount, &p.PaidAt, &p.Method, &p.Note, &p.AllocatedAmount)
		if err != nil {
			return nil, err
		}
		payments = append(payments, p)
	}

	return payments, nil
}

// GeneratePaymentNumber returns the next number of a company.
func (r *Repository) GeneratePaymentNumber(ctx context.Context, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, r.pool, shared.ReceiptNumbers, companyID, time.Now())
}

// --- Aging Operations ---

// Aging implements RepositoryPort.
func (r *Repository) Aging(ctx context.Context, companyID int64, day time.Time) (aging.Buckets, error) {
	return aging.Receivables(ctx, r.pool, companyID, nil, day)
}

// --- Helpers ---

func numericToFloat64(n pgtype.Numeric) float64 {
	if !n.Valid {
		return 0
	}
	f, _ := n.Float64Value()
	return f.Float64
}

// --- Transaction Support ---

// TxRepository exposes transactional operations.
type TxRepository interface {
	// PostARInvoiceWithValuation posts a draft at a locked rate.
	PostARInvoiceWithValuation(ctx context.Context, id, postedBy int64, valuation ARInvoiceValuation) error
	VoidARInvoice(ctx context.Context, id, voidedBy int64, reason string) error
	UpdateARPaymentValuation(ctx context.Context, id int64, valuation ARPaymentValuation) error
	UpdateARAllocationValuation(ctx context.Context, paymentID, invoiceID int64, valuation ARAllocationValuation) error
	// PGXTx is the transaction, for the ledger and the audit log.
	PGXTx() pgx.Tx
	CreateARPayment(ctx context.Context, input CreateARPaymentInput) (*ARPayment, error)
	CreatePaymentAllocation(ctx context.Context, paymentID, invoiceID int64, amount float64) error
	GeneratePaymentNumber(ctx context.Context, companyID int64) (string, error)
	// LockInvoicesForUpdate locks the ar_invoices rows of ids in id order
	// and returns those that exist. It is the first statement of every
	// payment-allocation and credit-note-application transaction.
	LockInvoicesForUpdate(ctx context.Context, ids []int64) ([]LockedInvoice, error)
	// InvoiceBalancesTx returns total - payment allocations - credit-note
	// allocations per invoice, read inside the transaction (after the lock).
	InvoiceBalancesTx(ctx context.Context, ids []int64) (map[int64]float64, error)
}

// WithTxIsolation wraps callback in a transaction at isolation level iso.
// The payment and credit-note paths use READ COMMITTED: after
// LockInvoicesForUpdate is granted, later statements see what the previous
// lock holder committed, where REPEATABLE READ would fail with 40001.
func (r *Repository) WithTxIsolation(ctx context.Context, iso pgx.TxIsoLevel, fn func(context.Context, TxRepository) error) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: iso})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	wrapper := &txRepo{tx: tx}

	if err := fn(ctx, wrapper); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// lockInvoices locks the ar_invoices rows of ids, in id order so that two
// transactions locking overlapping sets cannot deadlock, and returns the rows
// found. Missing ids are simply absent from the result.
func lockInvoices(ctx context.Context, tx pgx.Tx, ids []int64) ([]LockedInvoice, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, status, total::float8, currency
		FROM ar_invoices
		WHERE id = ANY($1)
		ORDER BY id
		FOR UPDATE`, ids)
	if err != nil {
		return nil, fmt.Errorf("ar: lock invoices: %w", err)
	}
	defer rows.Close()
	var out []LockedInvoice
	for rows.Next() {
		var inv LockedInvoice
		var status string
		if err := rows.Scan(&inv.ID, &status, &inv.Total, &inv.Currency); err != nil {
			return nil, fmt.Errorf("ar: lock invoices: %w", err)
		}
		inv.Status = ARInvoiceStatus(status)
		out = append(out, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ar: lock invoices: %w", err)
	}
	return out, nil
}

// invoiceBalances returns, per invoice of ids, total - payment allocations -
// credit-note allocations (the GetInvoiceBalance formula), read in tx.
// Callers lock the invoices first (lockInvoices); under READ COMMITTED the
// sums then include every allocation committed by an earlier lock holder.
func invoiceBalances(ctx context.Context, tx pgx.Tx, ids []int64) (map[int64]float64, error) {
	rows, err := tx.Query(ctx, `
		SELECT i.id,
		       (i.total
		        - COALESCE((SELECT SUM(pa.amount) FROM ar_payment_allocations pa WHERE pa.ar_invoice_id = i.id), 0)
		        - COALESCE((SELECT SUM(ca.amount) FROM ar_credit_note_allocations ca WHERE ca.ar_invoice_id = i.id), 0))::float8
		FROM ar_invoices i
		WHERE i.id = ANY($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("ar: invoice balances: %w", err)
	}
	defer rows.Close()
	out := make(map[int64]float64, len(ids))
	for rows.Next() {
		var id int64
		var balance float64
		if err := rows.Scan(&id, &balance); err != nil {
			return nil, fmt.Errorf("ar: invoice balances: %w", err)
		}
		out[id] = balance
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ar: invoice balances: %w", err)
	}
	return out, nil
}

type txRepo struct {
	tx pgx.Tx
}

func (t *txRepo) PGXTx() pgx.Tx { return t.tx }

func (t *txRepo) LockInvoicesForUpdate(ctx context.Context, ids []int64) ([]LockedInvoice, error) {
	return lockInvoices(ctx, t.tx, ids)
}

func (t *txRepo) InvoiceBalancesTx(ctx context.Context, ids []int64) (map[int64]float64, error) {
	return invoiceBalances(ctx, t.tx, ids)
}

func (t *txRepo) PostARInvoiceWithValuation(ctx context.Context, id, postedBy int64, v ARInvoiceValuation) error {
	var status string
	if err := t.tx.QueryRow(ctx, `SELECT status FROM ar_invoices WHERE id=$1 FOR UPDATE`, id).Scan(&status); err != nil {
		return err
	}
	if status != string(ARStatusDraft) {
		return ErrInvalidStatus
	}
	_, err := t.tx.Exec(ctx, `UPDATE ar_invoices SET original_currency_amount=$2, base_currency=$3, base_amount=$4, fx_rate=$5, fx_rate_date=$6, fx_rate_source=$7, fx_rate_locked_at=$8, status='POSTED', posted_at=NOW(), posted_by=$9, updated_at=NOW() WHERE id=$1`, id, v.OriginalAmount.String(), v.BaseCurrency, v.BaseAmount.String(), v.Rate.String(), v.RateDate, v.Source, v.LockedAt, postedBy)
	return err
}

func (t *txRepo) VoidARInvoice(ctx context.Context, id, voidedBy int64, reason string) error {
	if _, err := t.tx.Exec(ctx, `UPDATE ar_invoices SET status='VOID', voided_at=NOW(), voided_by=$2, void_reason=$3, updated_at=NOW() WHERE id=$1`, id, voidedBy, reason); err != nil {
		return err
	}
	// It uses no advance any more.
	_, err := t.tx.Exec(ctx, `DELETE FROM advance_plans WHERE ar_invoice_id=$1 AND company_id=(SELECT i.company_id FROM ar_invoices i WHERE i.id=$1)`, id)
	return err
}

func (t *txRepo) CreateARPayment(ctx context.Context, input CreateARPaymentInput) (*ARPayment, error) {
	var p ARPayment
	invoiceID := input.OnAccountOf
	if len(input.Allocations) > 0 {
		invoiceID = input.Allocations[0].ARInvoiceID
	}
	err := t.tx.QueryRow(ctx, `INSERT INTO ar_payments (number, ar_invoice_id, amount, currency, paid_at, method, note, created_by, on_account, bank_account_id, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,NULLIF($10::bigint,0),NOW(),NOW()) RETURNING id, created_at, updated_at`, input.Number, invoiceID, input.Amount, input.Currency, input.PaidAt, input.Method, input.Note, input.CreatedBy, len(input.Allocations) == 0, input.BankAccountID).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	p.Number, p.ARInvoiceID, p.Amount, p.Currency, p.PaidAt, p.Method, p.Note, p.CreatedBy = input.Number, invoiceID, input.Amount, input.Currency, input.PaidAt, input.Method, input.Note, input.CreatedBy
	return &p, nil
}

func (t *txRepo) CreatePaymentAllocation(ctx context.Context, paymentID, invoiceID int64, amount float64) error {
	_, err := t.tx.Exec(ctx, `INSERT INTO ar_payment_allocations (ar_payment_id, ar_invoice_id, amount, created_at) VALUES ($1,$2,$3,NOW())`, paymentID, invoiceID, amount)
	return err
}

func (t *txRepo) GeneratePaymentNumber(ctx context.Context, companyID int64) (string, error) {
	return shared.NextDocumentNumber(ctx, t.tx, shared.ReceiptNumbers, companyID, time.Now())
}

func (t *txRepo) UpdateARPaymentValuation(ctx context.Context, id int64, v ARPaymentValuation) error {
	_, err := t.tx.Exec(ctx, `UPDATE ar_payments SET currency=$2, original_currency_amount=$3, base_currency=$4, base_amount=$5, fx_rate=$6, fx_rate_date=$7, fx_rate_source=$8, fx_rate_locked_at=$9, updated_at=NOW() WHERE id=$1`, id, v.Currency, v.OriginalAmount.String(), v.BaseCurrency, v.BaseAmount.String(), v.Rate.String(), v.RateDate, v.Source, v.LockedAt)
	return err
}
func (t *txRepo) UpdateARAllocationValuation(ctx context.Context, paymentID, invoiceID int64, v ARAllocationValuation) error {
	_, err := t.tx.Exec(ctx, `UPDATE ar_payment_allocations SET original_currency_amount=$3, base_amount=$4, currency=$5, base_currency=$6, fx_rate=$7, fx_rate_date=$8, fx_rate_source=$9, fx_rate_locked_at=$10 WHERE ar_payment_id=$1 AND ar_invoice_id=$2`, paymentID, invoiceID, v.OriginalAmount.String(), v.BaseAmount.String(), v.Currency, v.BaseCurrency, v.Rate.String(), v.RateDate, v.Source, v.LockedAt)
	return err
}

// mapCreateInvoiceError turns the unique violations of an ar_invoices insert
// into domain errors; other errors, including other 23505s, pass through.
func mapCreateInvoiceError(err error, number string) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "ar_invoices_number_company_key":
			return fmt.Errorf("%w: %s", ErrDuplicateInvoiceNumber, number)
		case "uq_ar_invoices_delivery_live":
			return ErrAlreadyInvoiced
		}
	}
	return err
}
