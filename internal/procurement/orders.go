package procurement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// ErrOrderWithoutPrice refuses to ask for the approval of an order that costs nothing: no
// limit would count, and its invoices would never agree.
var ErrOrderWithoutPrice = errors.New("procurement: order has no prices")

// ErrReceiptWithoutCost asks for the cost of goods whose order says nothing about it: orders of
// earlier releases had no prices.
var ErrReceiptWithoutCost = errors.New("procurement: receipt has no cost and its order no prices")

func init() {
	for err, message := range map[error]string{
		ErrReceiptWithoutCost: "Pesanan ini tidak memiliki harga; isi biaya setiap baris, dan 0 untuk barang gratis. Itu memerlukan hak pembelian juga. / This order has no prices; enter the cost of each line, and 0 for free goods. That takes the right to purchase as well.",
		ErrInvalidState:       "Status dokumen tidak mengizinkan ini lagi; mungkin sudah diproses orang lain / The document is no longer in a state that allows this; somebody else may have dealt with it",
		ErrNotFound:           "Dokumen tidak ditemukan / There is no such document",
		ErrValidation:         "Periksa pemasok, gudang, produk, dan jumlahnya / Check the supplier, the warehouse, the products and their quantities",
		ErrReturnsTooMuch:     "Lebih banyak daripada yang tersisa dari penerimaan ini / More than is left of this receipt",
		ErrNothingReturned:    "Isi jumlah setidaknya satu barang / Enter the quantity of at least one item",
		ErrReturnDate:         "Barang keluar antara hari penerimaan dan hari ini / The goods leave between the day of the receipt and today",
		ErrReturnReason:       "Tuliskan alasan pengembalian / Say why the goods go back",
		ErrOrderWithoutPrice:  "Isi harga pesanan ini sebelum diajukan / Enter the prices of this order before you submit it",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// CreatePOInput is an order: for a request that was submitted, or without one.
type CreatePOInput struct {
	CompanyID           int64
	PRID                int64
	SupplierID          int64 // for a request that names none
	Number              string
	Currency            string
	ExpectedDate        time.Time
	ExpectedWarehouseID int64
	Note                string
	Service             bool // nothing will arrive
	Lines               []POLineInput
}

// POLineInput is a line of an order.
type POLineInput struct {
	ProductID, TaxID int64
	Qty, Price       float64
	Note             string
	Written          units.Written
}

// CreatePurchaseOrder makes a draft. Without lines of its own it has those of the request,
// whose prices have to be entered before it can be submitted.
func (s *Service) CreatePurchaseOrder(ctx context.Context, input CreatePOInput) (PurchaseOrder, error) {
	if input.ExpectedWarehouseID <= 0 {
		return PurchaseOrder{}, ErrValidation
	}
	if err := enforceRequestCompany(ctx, input.CompanyID); err != nil {
		return PurchaseOrder{}, err
	}
	pr := PurchaseRequest{CompanyID: input.CompanyID}
	if input.PRID != 0 {
		var requested []PRLine
		var err error
		if pr, requested, err = s.repo.GetPR(ctx, input.CompanyID, input.PRID); err != nil {
			return PurchaseOrder{}, err
		}
		if len(input.Lines) == 0 {
			for _, line := range requested {
				input.Lines = append(input.Lines, POLineInput{ProductID: line.ProductID, Qty: line.Qty, Note: line.Note, Written: line.Written})
			}
		}
	}
	if input.PRID != 0 && pr.Status != PRStatusSubmitted {
		return PurchaseOrder{}, ErrInvalidState
	}
	po, err := input.order(pr)
	if err != nil {
		return PurchaseOrder{}, err
	}
	if _, err := s.rateOf(ctx, po); err != nil {
		return PurchaseOrder{}, err
	}
	if po.Number == "" {
		if po.Number, err = s.repo.NextNumber(ctx, shared.PurchaseOrderNumbers, pr.CompanyID); err != nil {
			return PurchaseOrder{}, err
		}
	}
	exists, err := s.repo.POExistsByNumber(ctx, pr.CompanyID, po.Number)
	if err != nil {
		return PurchaseOrder{}, err
	}
	if exists {
		return PurchaseOrder{}, shared.NewValidationError("", "Nomor "+po.Number+" sudah dipakai / The number "+po.Number+" is taken")
	}
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if input.PRID != 0 { // first: a second order for the same request waits here
			if err := tx.MovePRStatus(ctx, pr, PRStatusClosed); err != nil {
				return err
			}
		}
		if po.ID, err = tx.CreatePO(ctx, po); err != nil {
			return err
		}
		for _, line := range input.lines(po.ID) {
			if err := tx.InsertPOLine(ctx, po.CompanyID, line); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return PurchaseOrder{}, err
	}
	s.recordAudit(ctx, "PO_CREATE", po.ID, map[string]any{"number": po.Number, "from_pr": input.PRID})
	if s.logger != nil {
		s.logger.Info("created po", slog.String("number", po.Number), slog.Int64("id", po.ID), slog.Int64("pr_id", input.PRID))
	}
	return po, nil
}

// CreateOrderTx makes a draft without a request on the transaction of the caller, such as that of an award. The caller has
// made sure that there is a rate for its currency: looking for one here would take another connection.
func (s *Service) CreateOrderTx(ctx context.Context, dbtx pgx.Tx, input CreatePOInput) (PurchaseOrder, error) {
	po, err := input.order(PurchaseRequest{CompanyID: input.CompanyID})
	if err != nil {
		return PurchaseOrder{}, err
	}
	if po.Number, err = shared.NextDocumentNumber(ctx, dbtx, shared.PurchaseOrderNumbers, po.CompanyID, time.Now()); err != nil {
		return PurchaseOrder{}, err
	}
	tx := &txRepo{queries: sqlc.New(dbtx), tx: dbtx}
	if po.ID, err = tx.CreatePO(ctx, po); err != nil {
		return PurchaseOrder{}, err
	}
	for _, line := range input.lines(po.ID) {
		if err := tx.InsertPOLine(ctx, po.CompanyID, line); err != nil {
			return PurchaseOrder{}, err
		}
	}
	return po, shared.RecordAudit(ctx, dbtx, shared.AuditLog{CompanyID: po.CompanyID, ActorID: requestUser(ctx), Action: "PO_CREATE", Entity: "procurement", EntityID: strconv.FormatInt(po.ID, 10), Meta: map[string]any{"number": po.Number}})
}

func (input CreatePOInput) order(pr PurchaseRequest) (PurchaseOrder, error) {
	supplier := input.SupplierID
	if supplier == 0 {
		supplier = pr.SupplierID
	}
	if supplier <= 0 || len(input.Lines) == 0 {
		return PurchaseOrder{}, ErrValidation
	}
	for _, line := range input.Lines {
		if line.ProductID <= 0 || !(line.Qty > 0) || !(line.Price >= 0) {
			return PurchaseOrder{}, ErrValidation
		}
	}
	return PurchaseOrder{Number: input.Number, CompanyID: pr.CompanyID, SupplierID: supplier, ExpectedWarehouseID: input.ExpectedWarehouseID, Status: POStatusDraft,
		Currency: defaultString(input.Currency, "IDR"), ExpectedDate: input.ExpectedDate, Note: input.Note, Service: input.Service}, nil
}

func (input CreatePOInput) lines(order int64) []POLine {
	lines := make([]POLine, len(input.Lines))
	for i, line := range input.Lines {
		lines[i] = POLine{POID: order, ProductID: line.ProductID, Qty: line.Qty, Price: line.Price, TaxID: line.TaxID, Note: line.Note, Written: line.Written}
	}
	return lines
}

// EditPurchaseOrder replaces a draft.
func (s *Service) EditPurchaseOrder(ctx context.Context, id int64, input CreatePOInput) error {
	if err := enforceRequestCompany(ctx, input.CompanyID); err != nil {
		return err
	}
	was, _, err := s.repo.GetPO(ctx, input.CompanyID, id)
	if err != nil {
		return err
	}
	if was.Status != POStatusDraft {
		return ErrInvalidState
	}
	po, err := input.order(PurchaseRequest{CompanyID: was.CompanyID})
	if err != nil {
		return err
	}
	po.ID = id
	if _, err := s.rateOf(ctx, po); err != nil {
		return err
	}
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		return tx.UpdateDraftPO(ctx, po, input.lines(id))
	})
	if err == nil {
		s.recordAudit(ctx, "PO_EDIT", id, map[string]any{"number": was.Number})
	}
	return err
}

// CancelPurchaseOrder drops a draft.
func (s *Service) CancelPurchaseOrder(ctx context.Context, companyID, id int64) error {
	return s.finish(ctx, companyID, id, POStatusDraft, POStatusCancelled, "PO_CANCEL")
}

// ClosePurchaseOrder ends an order for which nothing will arrive any more.
func (s *Service) ClosePurchaseOrder(ctx context.Context, companyID, id int64) error {
	return s.finish(ctx, companyID, id, POStatusApproved, POStatusClosed, "PO_CLOSE")
}

func (s *Service) finish(ctx context.Context, companyID, id int64, from, to POStatus, action string) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	po, _, err := s.repo.GetPO(ctx, companyID, id)
	if err != nil {
		return err
	}
	if po.Status != from {
		return ErrInvalidState
	}
	if err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error { return tx.MovePOStatus(ctx, po, to) }); err != nil {
		return err
	}
	s.recordAudit(ctx, action, id, map[string]any{"number": po.Number})
	return nil
}

// orderValue is what an order costs without tax, in the currency of the company: the limits
// for its approval are amounts of that.
func (s *Service) orderValue(ctx context.Context, po PurchaseOrder, lines []POLine) (float64, error) {
	value := fx.MustDecimal("0")
	for _, line := range lines {
		if !line.Written.Base() {
			value = value.Add(line.Written.Value(0, 0))
			continue
		}
		quantity, err := fx.FromLegacyFloat(line.Qty, 4)
		if err != nil {
			return 0, err
		}
		price, err := fx.FromLegacyFloat(line.Price, 4)
		if err != nil {
			return 0, err
		}
		value = value.Add(quantity.Mul(price))
	}
	if value = value.Round(2); value.Cmp(fx.MustDecimal("0")) <= 0 {
		return 0, ErrOrderWithoutPrice
	}
	rate, err := s.rateOf(ctx, po)
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(value.Mul(rate).Round(2).String(), 64)
}

// rateOf is what a unit of the currency of an order is worth today in that of the company.
// Without a rate an order can be neither compared with limits nor received.
func (s *Service) rateOf(ctx context.Context, po PurchaseOrder) (fx.Decimal, error) {
	base, err := s.repo.BaseCurrency(ctx, po.CompanyID)
	if err != nil {
		return fx.Decimal{}, err
	}
	if base == "" || base == po.Currency {
		return fx.MustDecimal("1"), nil
	}
	if s.rates == nil {
		return fx.Decimal{}, fmt.Errorf("procurement: order in %s: %w", po.Currency, fx.ErrRateNotFound)
	}
	quote, err := s.rates.Resolve(ctx, base, po.Currency, time.Now())
	if err != nil {
		return fx.Decimal{}, fmt.Errorf("procurement: order in %s: %w", po.Currency, err)
	}
	return quote.Rate, nil
}

// Reorder makes a draft request for each preferred supplier of products that run short, less
// what is requested or ordered already. It returns how many. Two at the same time wait for
// each other, so that nothing is requested twice.
func (s *Service) Reorder(ctx context.Context, companyID, actorID int64) (int, error) {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return 0, err
	}
	var made []PurchaseRequest
	err := s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		q := sqlc.New(tx.PGXTx())
		if err := q.LockCompanyForReorder(ctx, companyID); err != nil {
			return err
		}
		short, err := q.ProductsToReorder(ctx, companyID)
		if err != nil {
			return err
		}
		for i, product := range short { // by supplier
			if i == 0 || short[i-1].SupplierID != product.SupplierID {
				pr := PurchaseRequest{CompanyID: companyID, SupplierID: product.SupplierID, RequestBy: actorID, Status: PRStatusDraft, Note: "Stok di bawah minimum / Stock below its minimum"}
				if pr.Number, err = shared.NextDocumentNumber(ctx, tx.PGXTx(), shared.PurchaseRequestNumbers, companyID, time.Now()); err != nil {
					return err
				}
				if pr.ID, err = tx.CreatePR(ctx, pr); err != nil {
					return err
				}
				made = append(made, pr)
			}
			if err := tx.InsertPRLine(ctx, companyID, PRLine{PRID: made[len(made)-1].ID, ProductID: product.ProductID, Qty: product.Qty}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, pr := range made {
		s.recordAudit(ctx, "PR_CREATE", pr.ID, map[string]any{"number": pr.Number, "reorder": true})
	}
	return len(made), nil
}

// RequestListItem is a request in a list.
type RequestListItem struct {
	ID                  int64
	Number, Note        string
	Status              PRStatus
	Supplier, Requester string
	Products            string // the first of them
	Lines               int64
	CreatedAt           time.Time
}

// ListRequests returns the requests of a company, newest first.
func (r *Repository) ListRequests(ctx context.Context, companyID int64, status string, limit, offset int) ([]RequestListItem, error) {
	rows, err := r.queries.ListPurchaseRequests(ctx, sqlc.ListPurchaseRequestsParams{CompanyID: companyID, Status: status, RowLimit: int32(min(limit, 1000)), RowOffset: int32(min(offset, 1<<30))}) // #nosec G115 -- bounded
	items := make([]RequestListItem, len(rows))
	for i, row := range rows {
		items[i] = RequestListItem{ID: row.ID, Number: row.Number, Note: row.Note, Status: PRStatus(row.Status), Supplier: row.Supplier, Requester: row.Requester, Products: row.Products, Lines: row.Lines, CreatedAt: row.CreatedAt.Time}
	}
	return items, err
}

// OrderDocument is an order as a page shows it. Amounts are text, exactly as stored.
type OrderDocument struct {
	PurchaseOrder
	Supplier, Warehouse, ApprovedBy string
	CreatedAt                       time.Time
	ApprovedAt                      *time.Time
	Lines                           []OrderDocumentLine
	Net, Tax, Total                 string
}

// OrderDocumentLine is a line of an OrderDocument.
type OrderDocumentLine struct {
	sqlc.OrderLinesRow
}

// furtherUnit is the name of the unit that the line is written in, empty for the base unit.
func (l OrderDocumentLine) furtherUnit() string {
	if l.UnitID == 0 {
		return ""
	}
	return l.Unit
}

func (d OrderDocument) has() (has already) {
	for _, line := range d.Lines {
		has.products, has.units = append(has.products, line.ProductID), append(has.units, line.UnitID)
	}
	return has
}

// Label is how the product is offered in forms.
func (l OrderDocumentLine) Label() string { return l.Sku + " — " + l.Name }

// OrderDocument returns an order of a company.
func (r *Repository) OrderDocument(ctx context.Context, companyID, id int64) (OrderDocument, error) {
	row, err := r.queries.OrderHeader(ctx, sqlc.OrderHeaderParams{ID: id, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return OrderDocument{}, ErrNotFound
	}
	if err != nil {
		return OrderDocument{}, err
	}
	doc := OrderDocument{PurchaseOrder: PurchaseOrder{ID: row.ID, CompanyID: companyID, Number: row.Number, SupplierID: row.SupplierID, ExpectedWarehouseID: row.WarehouseID, Status: POStatus(row.Status), Currency: row.Currency, ExpectedDate: row.ExpectedDate.Time, Note: row.Note, Service: row.IsService},
		Supplier: row.Supplier, Warehouse: row.Warehouse, ApprovedBy: row.ApprovedBy, CreatedAt: row.CreatedAt.Time}
	if row.ApprovedAt.Valid {
		doc.ApprovedAt = &row.ApprovedAt.Time
	}
	lines, err := r.queries.OrderLines(ctx, id)
	if err != nil {
		return doc, err
	}
	net, tax := fx.MustDecimal("0"), fx.MustDecimal("0")
	for _, line := range lines {
		doc.Lines = append(doc.Lines, OrderDocumentLine{line})
		lineNet, err := fx.ParseDecimal(line.Net)
		if err != nil {
			return doc, err
		}
		lineTax, err := fx.ParseDecimal(line.Tax)
		if err != nil {
			return doc, err
		}
		net, tax = net.Add(lineNet), tax.Add(lineTax)
	}
	doc.Net, doc.Tax, doc.Total = net.Round(2).String(), tax.Round(2).String(), net.Add(tax).Round(2).String()
	return doc, nil
}

// StillToCome returns what has not arrived of an order of the company.
func (r *Repository) StillToCome(ctx context.Context, companyID, order int64) ([]sqlc.OrderIsStillToComeRow, error) {
	return r.queries.OrderIsStillToCome(ctx, sqlc.OrderIsStillToComeParams{PoID: order, CompanyID: companyID})
}

// KnownSerials returns those of the serial numbers, each of the product at the same place, that a
// company cannot receive.
func (r *Repository) KnownSerials(ctx context.Context, companyID int64, products []int64, serials []string) ([]string, error) {
	return r.queries.KnownSerials(ctx, sqlc.KnownSerialsParams{Products: products, Serials: serials, CompanyID: companyID})
}

// OpenOrders lists the orders of a company that goods can arrive for.
func (r *Repository) OpenOrders(ctx context.Context, companyID int64) ([]sqlc.OpenOrdersRow, error) {
	return r.queries.OpenOrders(ctx, companyID)
}

// BaseCurrency returns the currency of the books of a company.
func (r *Repository) BaseCurrency(ctx context.Context, companyID int64) (string, error) {
	currency, err := r.queries.CompanyCurrency(ctx, companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // an order of an earlier release without a company
	}
	return currency, err
}
