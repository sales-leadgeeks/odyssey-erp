package quotations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

var (
	ErrNotFound = errors.New("record not found")
	// ErrProductNotAvailable reports a line product that is neither shared
	// (products.company_id IS NULL) nor owned by the quotation's company.
	ErrProductNotAvailable = errors.New("product is not available to this company")
)

type Repository interface {
	WithTx(ctx context.Context, fn func(context.Context, Repository) error) error
	Get(ctx context.Context, companyID, id int64) (*Quotation, error)
	GetByDocNumber(ctx context.Context, companyID int64, docNumber string) (*Quotation, error)
	GetByCRMOpportunity(ctx context.Context, companyID, opportunityID int64) (*Quotation, error)
	List(ctx context.Context, req ListQuotationsRequest) ([]QuotationWithDetails, int, error)
	Create(ctx context.Context, quotation Quotation) (int64, error)
	Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error
	InsertLine(ctx context.Context, companyID int64, line QuotationLine) (int64, error)
	// UpdateStatus moves the quotation to `to` only while its status is one of
	// `from`: ErrNotFound when it is not the company's, ErrInvalidStatus when
	// its status is not in `from`.
	UpdateStatus(ctx context.Context, companyID, id int64, from []QuotationStatus, to QuotationStatus, userID int64, reason *string) error
	DeleteLines(ctx context.Context, quotationID int64) error
	GenerateNumber(ctx context.Context, companyID int64, date time.Time) (string, error)
}

type dbtx interface {
	Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error)
	Query(context.Context, string, ...interface{}) (pgx.Rows, error)
	QueryRow(context.Context, string, ...interface{}) pgx.Row
}

type repository struct {
	db      dbtx
	queries *sqlc.Queries
	pool    *pgxpool.Pool
}

func NewRepository(pool *pgxpool.Pool) Repository {
	return &repository{
		db:      pool,
		queries: sqlc.New(pool),
		pool:    pool,
	}
}

func (r *repository) WithTx(ctx context.Context, fn func(context.Context, Repository) error) error {
	return db.WithTx(ctx, r.pool, func(tx pgx.Tx) error {
		repoTx := &repository{
			db:      tx,
			queries: r.queries.WithTx(tx),
			pool:    r.pool,
		}
		return fn(ctx, repoTx)
	})
}

func (r *repository) Get(ctx context.Context, companyID, id int64) (*Quotation, error) {
	row, err := r.queries.GetQuotation(ctx, sqlc.GetQuotationParams{ID: id, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	q := mapQuotationFromSqlc(row)

	lineRows, err := r.queries.GetQuotationLines(ctx, id)
	if err != nil {
		return nil, err
	}
	if q.Lines, err = r.written(ctx, mapLinesFromSqlc(lineRows)); err != nil {
		return nil, err
	}
	return &q, nil
}

func (r *repository) GetByDocNumber(ctx context.Context, companyID int64, docNumber string) (*Quotation, error) {
	row, err := r.queries.GetQuotationByDocNumber(ctx, sqlc.GetQuotationByDocNumberParams{DocNumber: docNumber, CompanyID: companyID})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	q := mapQuotationByDocNumberFromSqlc(row)
	lineRows, err := r.queries.GetQuotationLines(ctx, q.ID)
	if err != nil {
		return nil, err
	}
	if q.Lines, err = r.written(ctx, mapLinesFromSqlc(lineRows)); err != nil {
		return nil, err
	}
	return &q, nil
}

func (r *repository) GetByCRMOpportunity(ctx context.Context, companyID, opportunityID int64) (*Quotation, error) {
	id, err := r.queries.GetQuotationByCRMOpportunity(ctx, sqlc.GetQuotationByCRMOpportunityParams{
		CrmOpportunityID: pgtype.Int8{Int64: opportunityID, Valid: true},
		CompanyID:        companyID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return r.Get(ctx, companyID, id)
}

func (r *repository) List(ctx context.Context, req ListQuotationsRequest) ([]QuotationWithDetails, int, error) {
	var conditions []string
	var args []interface{}
	argPos := 1

	conditions = append(conditions, fmt.Sprintf("q.company_id = $%d", argPos))
	args = append(args, req.CompanyID)
	argPos++

	if req.CustomerID != nil {
		conditions = append(conditions, fmt.Sprintf("q.customer_id = $%d", argPos))
		args = append(args, *req.CustomerID)
		argPos++
	}

	if req.Status != nil {
		conditions = append(conditions, fmt.Sprintf("q.status = $%d", argPos))
		args = append(args, *req.Status)
		argPos++
	}

	if req.DateFrom != nil {
		conditions = append(conditions, fmt.Sprintf("q.quote_date >= $%d", argPos))
		args = append(args, *req.DateFrom)
		argPos++
	}

	if req.DateTo != nil {
		conditions = append(conditions, fmt.Sprintf("q.quote_date <= $%d", argPos))
		args = append(args, *req.DateTo)
		argPos++
	}

	whereClause := "WHERE " + conditions[0]
	for i := 1; i < len(conditions); i++ {
		whereClause += " AND " + conditions[i]
	}

	// Count total
	countQuery := fmt.Sprintf("SELECT COUNT(*) FROM quotations q %s", whereClause)
	var total int
	err := r.db.QueryRow(ctx, countQuery, args...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// Sort
	orderBy := sortOrderQuotations(req.SortBy, req.SortDir)

	// Fetch records
	query := fmt.Sprintf(`
		SELECT q.id, q.doc_number, q.company_id, q.customer_id, q.quote_date, q.valid_until,
		       q.status, q.currency, q.subtotal, q.tax_amount, q.total_amount, q.notes,
		       q.created_by, q.approved_by, q.approved_at, q.rejected_by, q.rejected_at,
		       q.rejection_reason, q.created_at, q.updated_at,
		       c.name as customer_name,
		       COALESCE(NULLIF(u1.name, ''), u1.email) as created_by_name,
		       COALESCE(NULLIF(u2.name, ''), u2.email) as approved_by_name,
		       COALESCE(NULLIF(u3.name, ''), u3.email) as rejected_by_name
		FROM quotations q
		JOIN customers c ON q.customer_id = c.id
		JOIN users u1 ON q.created_by = u1.id
		LEFT JOIN users u2 ON q.approved_by = u2.id
		LEFT JOIN users u3 ON q.rejected_by = u3.id
		%s
		ORDER BY %s
		LIMIT $%d OFFSET $%d
	`, whereClause, orderBy, argPos, argPos+1)

	args = append(args, req.Limit, req.Offset)

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var quotations []QuotationWithDetails
	for rows.Next() {
		var q QuotationWithDetails
		var quoteDatePG, validUntilPG pgtype.Date
		var subtotal, taxAmount, totalAmount pgtype.Numeric
		var approvedBy, rejectedBy pgtype.Int8
		var approvedAt, rejectedAt pgtype.Timestamptz
		var notes, rejectionReason, approvedByName, rejectedByName pgtype.Text
		var createdAt, updatedAt pgtype.Timestamptz

		err := rows.Scan(
			&q.ID, &q.DocNumber, &q.CompanyID, &q.CustomerID, &quoteDatePG, &validUntilPG,
			&q.Status, &q.Currency, &subtotal, &taxAmount, &totalAmount, &notes,
			&q.CreatedBy, &approvedBy, &approvedAt, &rejectedBy, &rejectedAt,
			&rejectionReason, &createdAt, &updatedAt,
			&q.CustomerName, &q.CreatedByName, &approvedByName, &rejectedByName,
		)
		if err != nil {
			return nil, 0, err
		}

		if quoteDatePG.Valid {
			q.QuoteDate = quoteDatePG.Time
		}
		if validUntilPG.Valid {
			q.ValidUntil = validUntilPG.Time
		}
		if subtotal.Valid {
			f, _ := subtotal.Float64Value()
			q.Subtotal = f.Float64
		}
		if taxAmount.Valid {
			f, _ := taxAmount.Float64Value()
			q.TaxAmount = f.Float64
		}
		if totalAmount.Valid {
			f, _ := totalAmount.Float64Value()
			q.TotalAmount = f.Float64
		}
		if notes.Valid {
			q.Notes = &notes.String
		}
		if approvedBy.Valid {
			q.ApprovedBy = &approvedBy.Int64
		}
		if approvedAt.Valid {
			q.ApprovedAt = &approvedAt.Time
		}
		if rejectedBy.Valid {
			q.RejectedBy = &rejectedBy.Int64
		}
		if rejectedAt.Valid {
			q.RejectedAt = &rejectedAt.Time
		}
		if rejectionReason.Valid {
			q.RejectionReason = &rejectionReason.String
		}
		if createdAt.Valid {
			q.CreatedAt = createdAt.Time
		}
		if updatedAt.Valid {
			q.UpdatedAt = updatedAt.Time
		}
		if approvedByName.Valid {
			q.ApprovedByName = &approvedByName.String
		}
		if rejectedByName.Valid {
			q.RejectedByName = &rejectedByName.String
		}

		quotations = append(quotations, q)
	}

	return quotations, total, rows.Err()
}

func (r *repository) Create(ctx context.Context, q Quotation) (int64, error) {
	var quoteDate, validUntil pgtype.Date
	if !q.QuoteDate.IsZero() {
		quoteDate = pgtype.Date{Time: q.QuoteDate, Valid: true}
	}
	if !q.ValidUntil.IsZero() {
		validUntil = pgtype.Date{Time: q.ValidUntil, Valid: true}
	}

	var subtotal, taxAmount, totalAmount pgtype.Numeric
	subtotal = numericOf(q.Subtotal)
	taxAmount = numericOf(q.TaxAmount)
	totalAmount = numericOf(q.TotalAmount)

	var id int64
	err := r.db.QueryRow(ctx, `INSERT INTO quotations(doc_number,company_id,customer_id,quote_date,valid_until,status,currency,subtotal,tax_amount,total_amount,notes,created_by,crm_opportunity_id)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13) RETURNING id`, q.DocNumber, q.CompanyID, q.CustomerID, quoteDate, validUntil, q.Status, q.Currency, subtotal, taxAmount, totalAmount, pgtype.Text{String: getString(q.Notes), Valid: q.Notes != nil}, q.CreatedBy, q.CRMOpportunityID).Scan(&id)
	return id, err
}

func (r *repository) Update(ctx context.Context, companyID, id int64, updates map[string]interface{}) error {
	query := "UPDATE quotations SET updated_at = NOW()"
	var args []interface{}
	argPos := 1

	if v, ok := updates["quote_date"]; ok {
		query += fmt.Sprintf(", quote_date = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["valid_until"]; ok {
		query += fmt.Sprintf(", valid_until = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["notes"]; ok {
		query += fmt.Sprintf(", notes = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["subtotal"]; ok {
		query += fmt.Sprintf(", subtotal = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["tax_amount"]; ok {
		query += fmt.Sprintf(", tax_amount = $%d", argPos)
		args = append(args, v)
		argPos++
	}
	if v, ok := updates["total_amount"]; ok {
		query += fmt.Sprintf(", total_amount = $%d", argPos)
		args = append(args, v)
		argPos++
	}

	// Only a DRAFT quotation has an editable header; the predicate makes the
	// service's DRAFT pre-check race-free.
	query += fmt.Sprintf(" WHERE id = $%d AND company_id = $%d AND status = 'DRAFT'", argPos, argPos+1)
	args = append(args, id, companyID)

	tag, err := r.db.Exec(ctx, query, args...)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return r.statusMismatchError(ctx, companyID, id)
	}
	return nil
}

func (r *repository) InsertLine(ctx context.Context, companyID int64, line QuotationLine) (int64, error) {
	var quantity, unitPrice, discountPercent, discountAmount, taxPercent, taxAmount, lineTotal pgtype.Numeric
	quantity = numericOf(line.Quantity)
	unitPrice = numericOf(line.UnitPrice)
	discountPercent = numericOf(line.DiscountPercent)
	discountAmount = numericOf(line.DiscountAmount)
	taxPercent = numericOf(line.TaxPercent)
	taxAmount = numericOf(line.TaxAmount)
	lineTotal = numericOf(line.LineTotal)

	// The product must be shared (company_id IS NULL) or owned by the
	// quotation's company; otherwise the SELECT yields no row.
	var id int64
	err := r.db.QueryRow(ctx, `
		INSERT INTO quotation_lines (
			quotation_id,product_id,description,quantity,uom,unit_price,
			discount_percent,discount_amount,tax_percent,tax_amount,line_total,
			notes,line_order,price_source,price_list_period_id,price_listed,price_reason
		)
		SELECT q.id,p.id,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,NULLIF($15,''),$16,$17::float8::numeric,$18
		FROM quotations q
		JOIN products p ON p.id=$2 AND (p.company_id IS NULL OR p.company_id=q.company_id)
		WHERE q.id=$1 AND q.company_id=$14
		RETURNING id`,
		line.QuotationID, line.ProductID, pgtype.Text{String: getString(line.Description), Valid: line.Description != nil}, quantity, line.UOM, unitPrice,
		discountPercent, discountAmount, taxPercent, taxAmount, lineTotal, pgtype.Text{String: getString(line.Notes), Valid: line.Notes != nil}, int32(line.LineOrder), companyID,
		line.Source, line.PeriodID, line.Listed, line.Reason,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		var quotationExists bool
		if probeErr := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM quotations WHERE id=$1 AND company_id=$2)`, line.QuotationID, companyID).Scan(&quotationExists); probeErr != nil {
			return 0, fmt.Errorf("check quotation line references: %w", probeErr)
		}
		if !quotationExists {
			return 0, ErrNotFound
		}
		return 0, ErrProductNotAvailable
	}
	if err != nil {
		return 0, err
	}
	return id, units.Keep(ctx, r.db, units.QuotationLines, id, line.Written)
}

func (r *repository) UpdateStatus(ctx context.Context, companyID, id int64, from []QuotationStatus, status QuotationStatus, userID int64, reason *string) error {
	var approvedBy, rejectedBy pgtype.Int8
	var approvedAt, rejectedAt pgtype.Timestamptz
	var rejectionReason pgtype.Text

	switch status {
	case QuotationStatusApproved:
		approvedBy = pgtype.Int8{Int64: userID, Valid: true}
		approvedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
	case QuotationStatusRejected:
		rejectedBy = pgtype.Int8{Int64: userID, Valid: true}
		rejectedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		if reason != nil {
			rejectionReason = pgtype.Text{String: *reason, Valid: true}
		}
	}

	rows, err := r.queries.UpdateQuotationStatus(ctx, sqlc.UpdateQuotationStatusParams{
		Status:          sqlc.QuotationStatus(status),
		ID:              id,
		CompanyID:       companyID,
		FromStatuses:    fromStrings(from),
		ApprovedBy:      approvedBy,
		ApprovedAt:      approvedAt,
		RejectedBy:      rejectedBy,
		RejectedAt:      rejectedAt,
		RejectionReason: rejectionReason,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return r.statusMismatchError(ctx, companyID, id)
	}
	return nil
}

// statusMismatchError explains a conditional write that touched 0 rows: the
// quotation is not the company's (or does not exist) -> ErrNotFound, otherwise
// its status was not the expected one -> ErrInvalidStatus.
func (r *repository) statusMismatchError(ctx context.Context, companyID, id int64) error {
	var exists bool
	if err := r.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM quotations WHERE id = $1 AND company_id = $2)`, id, companyID).Scan(&exists); err != nil {
		return fmt.Errorf("check quotation: %w", err)
	}
	if !exists {
		return ErrNotFound
	}
	return ErrInvalidStatus
}

func fromStrings(from []QuotationStatus) []string {
	out := make([]string, 0, len(from))
	for _, f := range from {
		out = append(out, string(f))
	}
	return out
}

func (r *repository) DeleteLines(ctx context.Context, quotationID int64) error {
	return r.queries.DeleteQuotationLines(ctx, quotationID)
}

func (r *repository) GenerateNumber(ctx context.Context, companyID int64, date time.Time) (string, error) {
	return shared.NextDocumentNumber(ctx, r.db, shared.QuotationNumbers, companyID, date)
}

type quotationSQLRow struct {
	ID              int64
	DocNumber       string
	CompanyID       int64
	CustomerID      int64
	Status          sqlc.QuotationStatus
	Currency        string
	CreatedBy       int64
	CreatedAt       pgtype.Timestamptz
	UpdatedAt       pgtype.Timestamptz
	QuoteDate       pgtype.Date
	ValidUntil      pgtype.Date
	Subtotal        pgtype.Numeric
	TaxAmount       pgtype.Numeric
	TotalAmount     pgtype.Numeric
	Notes           pgtype.Text
	ApprovedBy      pgtype.Int8
	ApprovedAt      pgtype.Timestamptz
	RejectedBy      pgtype.Int8
	RejectedAt      pgtype.Timestamptz
	RejectionReason pgtype.Text
}

func mapQuotationFromSqlc(row sqlc.GetQuotationRow) Quotation {
	return mapQuotationSQLRow(quotationSQLRow{
		ID: row.ID, DocNumber: row.DocNumber, CompanyID: row.CompanyID, CustomerID: row.CustomerID,
		Status: row.Status, Currency: row.Currency, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt, QuoteDate: row.QuoteDate, ValidUntil: row.ValidUntil,
		Subtotal: row.Subtotal, TaxAmount: row.TaxAmount, TotalAmount: row.TotalAmount, Notes: row.Notes,
		ApprovedBy: row.ApprovedBy, ApprovedAt: row.ApprovedAt, RejectedBy: row.RejectedBy,
		RejectedAt: row.RejectedAt, RejectionReason: row.RejectionReason,
	})
}

func mapQuotationByDocNumberFromSqlc(row sqlc.GetQuotationByDocNumberRow) Quotation {
	return mapQuotationSQLRow(quotationSQLRow{
		ID: row.ID, DocNumber: row.DocNumber, CompanyID: row.CompanyID, CustomerID: row.CustomerID,
		Status: row.Status, Currency: row.Currency, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt, QuoteDate: row.QuoteDate, ValidUntil: row.ValidUntil,
		Subtotal: row.Subtotal, TaxAmount: row.TaxAmount, TotalAmount: row.TotalAmount, Notes: row.Notes,
		ApprovedBy: row.ApprovedBy, ApprovedAt: row.ApprovedAt, RejectedBy: row.RejectedBy,
		RejectedAt: row.RejectedAt, RejectionReason: row.RejectionReason,
	})
}

func mapQuotationSQLRow(row quotationSQLRow) Quotation {
	q := Quotation{
		ID:         row.ID,
		DocNumber:  row.DocNumber,
		CompanyID:  row.CompanyID,
		CustomerID: row.CustomerID,
		Status:     QuotationStatus(row.Status),
		Currency:   row.Currency,
		CreatedBy:  row.CreatedBy,
		CreatedAt:  row.CreatedAt.Time,
		UpdatedAt:  row.UpdatedAt.Time,
	}
	if row.QuoteDate.Valid {
		q.QuoteDate = row.QuoteDate.Time
	}
	if row.ValidUntil.Valid {
		q.ValidUntil = row.ValidUntil.Time
	}
	if row.Subtotal.Valid {
		f, _ := row.Subtotal.Float64Value()
		q.Subtotal = f.Float64
	}
	if row.TaxAmount.Valid {
		f, _ := row.TaxAmount.Float64Value()
		q.TaxAmount = f.Float64
	}
	if row.TotalAmount.Valid {
		f, _ := row.TotalAmount.Float64Value()
		q.TotalAmount = f.Float64
	}
	if row.Notes.Valid {
		val := row.Notes.String
		q.Notes = &val
	}
	if row.ApprovedBy.Valid {
		val := row.ApprovedBy.Int64
		q.ApprovedBy = &val
	}
	if row.ApprovedAt.Valid {
		val := row.ApprovedAt.Time
		q.ApprovedAt = &val
	}
	if row.RejectedBy.Valid {
		val := row.RejectedBy.Int64
		q.RejectedBy = &val
	}
	if row.RejectedAt.Valid {
		val := row.RejectedAt.Time
		q.RejectedAt = &val
	}
	if row.RejectionReason.Valid {
		val := row.RejectionReason.String
		q.RejectionReason = &val
	}
	return q
}

// written adds the units that lines were written in.
func (r *repository) written(ctx context.Context, lines []QuotationLine) ([]QuotationLine, error) {
	ids := make([]int64, len(lines))
	for i, line := range lines {
		ids[i] = line.ID
	}
	of, err := units.Of(ctx, r.db, units.QuotationLines, ids)
	for i := range lines {
		lines[i].Written = of[lines[i].ID]
	}
	return lines, err
}

func mapLinesFromSqlc(rows []sqlc.GetQuotationLinesRow) []QuotationLine {
	var lines []QuotationLine
	for _, l := range rows {
		line := QuotationLine{
			ID:          l.ID,
			QuotationID: l.QuotationID,
			ProductID:   l.ProductID,
			UOM:         l.Uom,
			LineOrder:   int(l.LineOrder),
			ProductSKU:  l.ProductSku,
			ProductName: l.ProductName,
			Basis:       prices.Stored(l.PriceSource, l.PriceListPeriodID, l.PriceList, l.PriceListed, l.PriceReason),
		}
		if l.Description.Valid {
			val := l.Description.String
			line.Description = &val
		}
		if l.Quantity.Valid {
			f, _ := l.Quantity.Float64Value()
			line.Quantity = f.Float64
		}
		if l.UnitPrice.Valid {
			f, _ := l.UnitPrice.Float64Value()
			line.UnitPrice = f.Float64
		}
		if l.DiscountPercent.Valid {
			f, _ := l.DiscountPercent.Float64Value()
			line.DiscountPercent = f.Float64
		}
		if l.DiscountAmount.Valid {
			f, _ := l.DiscountAmount.Float64Value()
			line.DiscountAmount = f.Float64
		}
		if l.TaxPercent.Valid {
			f, _ := l.TaxPercent.Float64Value()
			line.TaxPercent = f.Float64
		}
		if l.TaxAmount.Valid {
			f, _ := l.TaxAmount.Float64Value()
			line.TaxAmount = f.Float64
		}
		if l.LineTotal.Valid {
			f, _ := l.LineTotal.Float64Value()
			line.LineTotal = f.Float64
		}
		if l.Notes.Valid {
			val := l.Notes.String
			line.Notes = &val
		}
		lines = append(lines, line)
	}
	return lines
}

func getString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// numericOf converts a float64 into a pgtype.Numeric. Scanning a formatted
// finite float cannot fail, so the (impossible) error is deliberately ignored.
func numericOf(f float64) pgtype.Numeric {
	var n pgtype.Numeric
	_ = n.Scan(fmt.Sprintf("%f", f))
	return n
}

func sortOrderQuotations(sortBy, sortDir string) string {
	dir := "ASC"
	if sortDir == "desc" {
		dir = "DESC"
	}

	switch sortBy {
	case "doc_number":
		return "q.doc_number " + dir
	case "customer_name":
		return "c.name " + dir
	case "quote_date":
		return "q.quote_date " + dir
	case "valid_until":
		return "q.valid_until " + dir
	case "total_amount":
		return "q.total_amount " + dir
	case "status":
		return "q.status " + dir
	default:
		return "q.quote_date DESC, q.id DESC" // Default fallback
	}
}
