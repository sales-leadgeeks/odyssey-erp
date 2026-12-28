package procurement

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	approvalengine "github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// RepositoryPort describes repository operations used by Service.
type RepositoryPort interface {
	WithTx(ctx context.Context, fn func(context.Context, TxRepository) error) error
	GetPR(ctx context.Context, companyID, id int64) (PurchaseRequest, []PRLine, error)
	GetPO(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error)
	GetGRN(ctx context.Context, companyID, id int64) (GoodsReceipt, []GRNLine, error)
	// CompanyOfOrder is for approvals that do not say whose order they are about; 0 is nobody's.
	CompanyOfOrder(ctx context.Context, id int64) (int64, error)
	ListPOs(ctx context.Context, limit, offset int, filters ListFilters) ([]POListItem, int, error)
	ListGRNs(ctx context.Context, limit, offset int, filters ListFilters) ([]GRNListItem, int, error)
	POExistsByNumber(ctx context.Context, companyID int64, number string) (bool, error)
	// GRNCurrencies returns the currency of the costs of a receipt and that of
	// the company.
	GRNCurrencies(ctx context.Context, id, companyID int64) (currency, base string, err error)
	BaseCurrency(ctx context.Context, companyID int64) (string, error)
	// NextNumber returns the next number of a document series of the company.
	NextNumber(ctx context.Context, series shared.DocumentSeries, companyID int64) (string, error)
}

type GoodsReturnRepositoryPort interface {
	GetGoodsReturnGRN(ctx context.Context, companyID, id int64) (GoodsReturnGRN, []GoodsReturnGRNLine, error)
	ListGoodsReturnGRNs(ctx context.Context) ([]GoodsReturnGRN, error)
}

// InventoryPort posts stock on the transaction of the document. The movements
// are audited once that has committed.
type InventoryPort interface {
	PostInboundsTx(ctx context.Context, tx pgx.Tx, inputs []inventory.InboundInput) ([]inventory.StockCardEntry, error)
	RecordInboundAudit(ctx context.Context, input inventory.InboundInput)
	PostAdjustmentsTx(ctx context.Context, tx pgx.Tx, inputs []inventory.AdjustmentInput) ([]inventory.StockCardEntry, error)
	RecordAdjustmentAudit(ctx context.Context, input inventory.AdjustmentInput)
}

var _ InventoryPort = (*inventory.Service)(nil)

// AuditPort reused from shared.
type AuditPort interface {
	Record(ctx context.Context, log shared.AuditLog) error
}

// Service orchestrates procurement flows.
type Service struct {
	logger         *slog.Logger
	repo           RepositoryPort
	inventory      InventoryPort
	approvals      *shared.ApprovalRecorder
	approvalEngine *approvalengine.Service
	audit          AuditPort
	idempotency    *shared.IdempotencyStore
	integration    IntegrationHandler
	rates          RateResolver
	contracts      Contracts
	inspections    Inspections
	standing       Standing
	onReceipt      func(ctx context.Context, companyID, receiptID, userID int64)
}

// Inspections asks quality about goods that a receipt has brought. Without it nobody does.
type Inspections interface {
	GoodsArrived(ctx context.Context, tx pgx.Tx, arrivals []inventory.Arrival) error
	InspectionsOf(ctx context.Context, companyID int64, production bool, documentID int64) ([]inventory.Inspected, error)
}

// SetInspections lets quality ask for inspections of what receipts bring, and hold it until then.
func (s *Service) SetInspections(inspections Inspections) { s.inspections = inspections }

// InspectionsConfigured reports whether quality hears of receipts.
func (s *Service) InspectionsConfigured() bool { return s.inspections != nil }

// RateResolver returns what one unit of a currency is worth in the base
// currency on a day.
type RateResolver interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

// SetRateResolver is needed for receipts of orders in a foreign currency, which
// are refused without a rate.
func (s *Service) SetRateResolver(rates RateResolver) { s.rates = rates }

func (s *Service) SetApprovalEngine(engine *approvalengine.Service) { s.approvalEngine = engine }

// NewService constructs procurement service.
func NewService(logger *slog.Logger, repo RepositoryPort, inventory InventoryPort, approvals *shared.ApprovalRecorder, audit AuditPort, idem *shared.IdempotencyStore, integration IntegrationHandler) *Service {
	return &Service{logger: logger, repo: repo, inventory: inventory, approvals: approvals, audit: audit, idempotency: idem, integration: integration}
}

// enforceRequestCompany applies the browser tenant boundary without breaking
// the existing worker/read contract. HTTP middleware stores a Session in the
// context, so a session-bearing call must carry a complete authenticated
// identity and the loaded document must belong to that identity's company.
// Contexts without a Session are the explicit internal contract used by
// workers and cross-module jobs; those callers already receive their company
// through their own trusted event/input payloads.
func enforceRequestCompany(ctx context.Context, companyID int64) error {
	if shared.SessionFromContext(ctx) == nil {
		return nil
	}
	identity, ok := shared.IdentityFromContext(ctx)
	if !ok || identity.CompanyID <= 0 || companyID <= 0 {
		return ErrCompanyScopeRequired
	}
	if identity.CompanyID != companyID {
		return ErrCompanyScopeMismatch
	}
	return nil
}

func (s *Service) withReadCommittedTx(ctx context.Context, fn func(context.Context, TxRepository) error) error {
	if repo, ok := s.repo.(ReadCommittedRepositoryPort); ok {
		return repo.WithReadCommittedTx(ctx, fn)
	}
	return s.repo.WithTx(ctx, fn)
}

// CreatePRInput describes creation payload.
type CreatePRInput struct {
	CompanyID  int64
	Number     string
	SupplierID int64
	RequestBy  int64
	Note       string
	Lines      []PRLineInput
}

// PRLineInput describes request line.
type PRLineInput struct {
	ProductID int64
	Qty       float64
	Note      string
	Written   units.Written
}

// CreateGRNInput describes GRN creation.
type CreateGRNInput struct {
	CompanyID   int64
	POID        int64
	WarehouseID int64
	SupplierID  int64
	Number      string
	ReceivedAt  time.Time
	Note        string
	Lines       []GRNLineInput
}

// GRNLineInput for GRN.
type GRNLineInput struct {
	ProductID     int64
	Qty           float64
	UnitCost      float64
	AtOrderPrice  bool // and not at UnitCost
	LotNumber     string
	ExpiryDate    *time.Time
	SerialNumbers []string
	Written       units.Written
}

// CreatePurchaseRequest persists PR header and lines.
func (s *Service) CreatePurchaseRequest(ctx context.Context, input CreatePRInput) (PurchaseRequest, error) {
	if err := enforceRequestCompany(ctx, input.CompanyID); err != nil {
		return PurchaseRequest{}, err
	}
	if len(input.Lines) == 0 {
		return PurchaseRequest{}, fmt.Errorf("procurement: minimal 1 line")
	}
	if input.Number == "" {
		number, err := s.repo.NextNumber(ctx, shared.PurchaseRequestNumbers, input.CompanyID)
		if err != nil {
			return PurchaseRequest{}, err
		}
		input.Number = number
	}
	pr := PurchaseRequest{Number: input.Number, CompanyID: input.CompanyID, SupplierID: input.SupplierID, RequestBy: input.RequestBy, Status: PRStatusDraft, Note: input.Note}
	var created PurchaseRequest
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		prID, err := tx.CreatePR(ctx, pr)
		if err != nil {
			return err
		}
		for _, line := range input.Lines {
			if line.ProductID == 0 || line.Qty <= 0 {
				return ErrValidation
			}
			if err := tx.InsertPRLine(ctx, input.CompanyID, PRLine{PRID: prID, ProductID: line.ProductID, Qty: line.Qty, Note: line.Note, Written: line.Written}); err != nil {
				return err
			}
		}
		created = pr
		created.ID = prID
		return nil
	})
	if err != nil {
		return PurchaseRequest{}, err
	}
	s.recordAudit(ctx, "PR_CREATE", created.ID, map[string]any{"number": created.Number})
	if s.logger != nil {
		s.logger.Info("created pr", slog.String("number", created.Number), slog.Int64("id", created.ID))
	}
	return created, nil
}

// SubmitPurchaseRequest transitions PR to SUBMITTED.
func (s *Service) SubmitPurchaseRequest(ctx context.Context, companyID, prID, actorID int64) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	pr, _, err := s.repo.GetPR(ctx, companyID, prID)
	if err != nil {
		return err
	}
	if pr.Status != PRStatusDraft {
		return ErrInvalidState
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		return tx.MovePRStatus(ctx, pr, PRStatusSubmitted)
	})
}

// SubmitPurchaseOrder requests approval.
func (s *Service) SubmitPurchaseOrder(ctx context.Context, companyID, poID, actorID int64) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	po, lines, err := s.repo.GetPO(ctx, companyID, poID)
	if err != nil {
		return err
	}
	if po.Status != POStatusDraft {
		return ErrInvalidState
	}
	refID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("PO:%d", poID)))
	amount, err := s.orderValue(ctx, po, lines)
	if err != nil {
		return err
	}
	keepsToContracts := func(context.Context, pgx.Tx) error { return nil }
	if s.contracts != nil {
		if keepsToContracts, err = s.contracts.Submitting(ctx, companyID, poID, actorID); err != nil {
			return err
		}
	}
	notify := func(context.Context) {}
	// The order moves on and its request is made together, or neither is.
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := tx.MovePOStatus(ctx, po, POStatusApproval); err != nil {
			return err
		}
		// Now nobody can change it. The value was that of the order as it was read before.
		if order, now, err := tx.ReadPO(ctx, companyID, poID); err != nil {
			return err
		} else if order.Currency != po.Currency || order.SupplierID != po.SupplierID || !slices.Equal(now, lines) {
			return ErrInvalidState
		}
		if err := s.MayOrderFrom(ctx, tx.PGXTx(), companyID, po.SupplierID); err != nil {
			return err
		}
		if err := keepsToContracts(ctx, tx.PGXTx()); err != nil {
			return err
		}
		if s.approvalEngine != nil {
			var owner *int64
			if po.CompanyID > 0 {
				owner = &po.CompanyID
			}
			if _, notify, err = s.approvalEngine.SubmitTx(ctx, tx.PGXTx(), approvalengine.Submission{Module: "PO", DocumentID: poID, RequesterID: actorID, CompanyID: owner, Amount: amount}); err != nil {
				return err
			}
		}
		if s.approvals != nil {
			_ = s.approvals.EnsureSubmit(ctx, "PO", refID, actorID, fmt.Sprintf("PO %s submitted", po.Number))
		}
		return nil
	})
	if err != nil {
		return err
	}
	notify(ctx)
	return nil
}

// ApprovePurchaseOrder marks PO as approved and logs approval.
func (s *Service) ApprovePurchaseOrder(ctx context.Context, companyID, poID, actorID int64) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	po, _, err := s.repo.GetPO(ctx, companyID, poID)
	if err != nil {
		return err
	}
	if po.Status != POStatusApproval {
		return ErrInvalidState
	}
	now := time.Now()
	refID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("PO:%d", poID)))
	if s.approvalEngine != nil {
		_, err := s.approvalEngine.DecideDocument(ctx, po.CompanyID, "PO", poID, actorID, approvalengine.DecisionApprove, "")
		return err
	}
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := tx.MovePOStatus(ctx, po, POStatusApproved); err != nil {
			return err
		}
		if err := s.MayOrderFrom(ctx, tx.PGXTx(), po.CompanyID, po.SupplierID); err != nil {
			return err
		}
		if err := tx.SetPOApproval(ctx, po.CompanyID, poID, actorID, now); err != nil {
			return err
		}
		if s.approvals != nil {
			_ = s.approvals.Record(ctx, shared.ApprovalLog{Module: "PO", RefID: refID, ActorID: actorID, Action: shared.ApprovalApprove, Note: fmt.Sprintf("PO %s approved", po.Number)})
		}
		return nil
	})
}

func (s *Service) RejectPurchaseOrder(ctx context.Context, companyID, poID, actorID int64, note string) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	po, _, err := s.repo.GetPO(ctx, companyID, poID)
	if err != nil {
		return err
	}
	if po.Status != POStatusApproval {
		return ErrInvalidState
	}
	if s.approvalEngine == nil {
		return errors.New("approval engine not configured")
	}
	_, err = s.approvalEngine.DecideDocument(ctx, po.CompanyID, "PO", poID, actorID, approvalengine.DecisionReject, note)
	return err
}

// FinalizeApproval applies the decision on an order. The approver may be
// working in another company at the moment, so the order is that of the company
// of the request that was decided and not of the active one.
func (s *Service) FinalizeApproval(ctx context.Context, request approvalengine.Request, status string, actorID int64, note string) error {
	var companyID int64
	var err error
	if request.CompanyID != nil {
		companyID = *request.CompanyID
	} else if companyID, err = s.repo.CompanyOfOrder(ctx, request.DocumentID); err != nil {
		return err
	}
	po, _, err := s.repo.GetPO(ctx, companyID, request.DocumentID)
	if err != nil {
		return err
	}
	if want := map[string]POStatus{approvalengine.StatusApproved: POStatusApproved, approvalengine.StatusRejected: POStatusCancelled}[status]; po.Status == want {
		return nil // it has arrived before
	}
	if po.Status != POStatusApproval {
		return ErrInvalidState
	}
	refID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("PO:%d", po.ID)))
	return s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if status == approvalengine.StatusApproved {
			if err := tx.MovePOStatus(ctx, po, POStatusApproved); err != nil {
				return err
			}
			if err := tx.SetPOApproval(ctx, po.CompanyID, po.ID, actorID, time.Now()); err != nil {
				return err
			}
			if s.approvals != nil {
				_ = s.approvals.Record(ctx, shared.ApprovalLog{Module: "PO", RefID: refID, ActorID: actorID, Action: shared.ApprovalApprove, Note: note})
			}
		} else {
			if err := tx.MovePOStatus(ctx, po, POStatusCancelled); err != nil {
				return err
			}
			if s.approvals != nil {
				_ = s.approvals.Record(ctx, shared.ApprovalLog{Module: "PO", RefID: refID, ActorID: actorID, Action: shared.ApprovalReject, Note: note})
			}
		}
		return nil
	})
}

// CreateGoodsReceipt inserts GRN and lines.
func (s *Service) CreateGoodsReceipt(ctx context.Context, input CreateGRNInput) (GoodsReceipt, error) {
	if err := enforceRequestCompany(ctx, input.CompanyID); err != nil {
		return GoodsReceipt{}, err
	}
	po, poLines, err := s.repo.GetPO(ctx, input.CompanyID, input.POID)
	if err != nil {
		return GoodsReceipt{}, err
	}
	if po.Status != POStatusApproved {
		return GoodsReceipt{}, ErrInvalidState
	}
	if input.SupplierID == 0 {
		input.SupplierID = po.SupplierID
	}
	priced := slices.ContainsFunc(poLines, func(line POLine) bool { return line.Price > 0 })
	for i, line := range input.Lines {
		if line.AtOrderPrice {
			if !priced {
				return GoodsReceipt{}, ErrReceiptWithoutCost
			}
			input.Lines[i].UnitCost = orderPrice(poLines, line.ProductID, units.Unit{})
			if !line.Written.Base() {
				input.Lines[i].Written.Price = orderPrice(poLines, line.ProductID, line.Written.Unit)
			}
		}
	}
	if err := validateGoodsReceiptInput(input, po, poLines); err != nil {
		return GoodsReceipt{}, err
	}
	if input.Number == "" {
		if input.Number, err = s.repo.NextNumber(ctx, shared.GoodsReceiptNumbers, po.CompanyID); err != nil {
			return GoodsReceipt{}, err
		}
	}
	// The receipt inherits its tenant from the approved PO. Keeping the
	// company identity on the GRN makes later workbench reads and downstream
	// matching independent of nullable legacy rows and prevents a caller from
	// choosing a different tenant on the receipt form.
	grn := GoodsReceipt{CompanyID: po.CompanyID, Number: input.Number, POID: input.POID, SupplierID: input.SupplierID, WarehouseID: input.WarehouseID, Status: GRNStatusDraft, ReceivedAt: defaultTime(input.ReceivedAt), Note: input.Note}
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		if err := tx.ValidateGRNQuantities(ctx, input.POID, input.SupplierID, input.Lines); err != nil {
			return err
		}
		grnID, err := tx.CreateGRN(ctx, grn)
		if err != nil {
			return err
		}
		grn.ID = grnID
		lines := make([]GRNLine, len(input.Lines))
		for i, line := range input.Lines {
			if line.ProductID == 0 || line.Qty <= 0 {
				return ErrValidation
			}
			lines[i] = GRNLine{GRNID: grnID, ProductID: line.ProductID, Qty: line.Qty, UnitCost: line.UnitCost, LotNumber: line.LotNumber, ExpiryDate: line.ExpiryDate, SerialNumbers: line.SerialNumbers, Written: line.Written}
			lines[i].Typed = !line.AtOrderPrice && !atOrderPrice(poLines, line)
		}
		if slices.ContainsFunc(lines, func(line GRNLine) bool { return inUnits(poLines, line) }) {
			before, err := tx.ReceivedParts(ctx, po.CompanyID, input.POID, grnID) // the order is locked
			if err != nil {
				return err
			}
			valueParts(poLines, before, lines)
		}
		for _, line := range lines {
			if err := tx.InsertGRNLine(ctx, line); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return GoodsReceipt{}, err
	}
	s.recordAudit(ctx, "GRN_CREATE", grn.ID, map[string]any{"number": grn.Number})
	return grn, nil
}

// ordered is how much of a product an order is about, in the base unit, and what it costs.
func ordered(lines []POLine, product int64) (quantity, value fx.Decimal) {
	quantity, value = fx.MustDecimal("0"), fx.MustDecimal("0")
	for _, line := range lines {
		pieces, err := fx.FromLegacyFloat(line.Qty, 4)
		price, err2 := fx.FromLegacyFloat(line.Price, 4)
		if err != nil || err2 != nil || line.ProductID != product {
			continue
		}
		costs := pieces.Mul(price)
		if !line.Written.Base() {
			costs = line.Written.Value(0, 0)
		}
		quantity, value = quantity.Add(pieces), value.Add(costs)
	}
	return quantity, value
}

// orderPrice is what one of a unit of a product costs in an order, on average.
func orderPrice(lines []POLine, product int64, unit units.Unit) float64 {
	quantity, value := ordered(lines, product)
	if quantity.IsZero() {
		return 0
	}
	return unit.PriceFrom(units.Unit{}, value.Div(quantity), 4).Float64()
}

// inUnits reports whether a line of a receipt, or what was ordered of its product, is written in a further unit.
func inUnits(order []POLine, line GRNLine) bool {
	return !line.Written.Base() || slices.ContainsFunc(order, func(l POLine) bool { return l.ProductID == line.ProductID && !l.Written.Base() })
}

// atOrderPrice reports whether the cost that somebody has left in the form is that of the order.
func atOrderPrice(order []POLine, line GRNLineInput) bool {
	cost := line.UnitCost
	if !line.Written.Base() {
		cost = line.Written.Price
	}
	return cost == orderPrice(order, line.ProductID, line.Written.Unit)
}

// ReceivedPart is what has come of a product of an order and was kept: how much, and what it costs. Value is nil where
// that is no part of what the order costs, as of receipts of earlier releases and at a cost that was typed.
type ReceivedPart struct {
	ProductID int64
	Qty       fx.Decimal
	Value     *fx.Decimal
}

// valueParts gives lines of a receipt their part of what the order costs, where a further unit has to do with it. Each
// part makes up for the rounding of those before it, so that 1,000 cartons at 100.00 come to 100,000.00 and not to 12,000 pieces at
// 8.3333. What replaces returned goods costs what they did.
func valueParts(order []POLine, before []ReceivedPart, lines []GRNLine) {
	type taken struct{ quantity, value fx.Decimal }
	zero := fx.MustDecimal("0")
	others := map[int64]taken{}
	add := func(product int64, quantity, value fx.Decimal) {
		have, ok := others[product]
		if !ok {
			have = taken{zero, zero}
		}
		others[product] = taken{have.quantity.Add(quantity), have.value.Add(value)}
	}
	part := func(product int64, quantity fx.Decimal) fx.Decimal {
		whole, value := ordered(order, product)
		have, ok := others[product]
		if !ok {
			have = taken{zero, zero}
		}
		return units.Part(value, whole, have.quantity, have.value, quantity)
	}
	for _, one := range before {
		if whole, value := ordered(order, one.ProductID); one.Value != nil {
			add(one.ProductID, one.Qty, *one.Value)
		} else if !whole.IsZero() {
			add(one.ProductID, one.Qty, value.Mul(one.Qty).Div(whole).Round(2))
		}
	}
	for i := range lines {
		line := &lines[i]
		quantity := fx.Exact(line.Qty)
		share := part(line.ProductID, quantity)
		add(line.ProductID, quantity, share)
		if !inUnits(order, *line) {
			continue
		}
		if line.Typed {
			share = line.Written.Value(line.Qty, line.UnitCost)
		}
		line.Value = &share
		line.UnitCost = share.Div(quantity).Round(4).Float64()
	}
}

// CancelGoodsReceipt drops a draft: what it was about can be received again.
func (s *Service) CancelGoodsReceipt(ctx context.Context, companyID, id int64) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	grn, lines, err := s.repo.GetGRN(ctx, companyID, id)
	if err != nil {
		return err
	}
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		booked, err := tx.ProductsBookedForGRN(ctx, id, grn.CompanyID, earlierMovements(grn.ID, lines))
		if err != nil {
			return err
		}
		if len(booked) > 0 {
			return ErrInvalidState // some of it is in stock already: it can only be finished
		}
		return tx.CancelGRN(ctx, id, grn.CompanyID)
	})
	if err != nil {
		return err
	}
	s.recordAudit(ctx, "GRN_CANCEL", id, map[string]any{"number": grn.Number})
	return nil
}

// validateGoodsReceiptInput keeps the receipt facts bounded by the approved
// purchase order before they are persisted. GRN lines do not carry a PO-line
// identifier, so quantities are aggregated by product; this also supports a PO
// that contains multiple lines for the same product. NUMERIC(14,4) is the
// storage contract for both PO and GRN quantities, therefore all comparisons
// are made in that exact decimal domain rather than float64.
func validateGoodsReceiptInput(input CreateGRNInput, po PurchaseOrder, poLines []POLine) error {
	if input.WarehouseID <= 0 {
		return fmt.Errorf("%w: warehouse must be set", ErrValidation)
	}
	if po.SupplierID <= 0 {
		return fmt.Errorf("%w: PO supplier must be set", ErrValidation)
	}
	if input.SupplierID != po.SupplierID {
		return fmt.Errorf("%w: GRN supplier does not match PO supplier", ErrValidation)
	}
	if len(input.Lines) == 0 {
		return fmt.Errorf("%w: at least one GRN line is required", ErrValidation)
	}
	if len(poLines) == 0 {
		return fmt.Errorf("%w: PO must contain at least one line", ErrValidation)
	}

	zero := fx.MustDecimal("0")
	ordered := make(map[int64]fx.Decimal, len(poLines))
	for _, poLine := range poLines {
		if poLine.ProductID <= 0 {
			return fmt.Errorf("%w: PO line has invalid product", ErrValidation)
		}
		qty, err := fx.FromLegacyFloat(poLine.Qty, 4)
		if err != nil || qty.Cmp(zero) <= 0 {
			return fmt.Errorf("%w: PO line for product %d has invalid quantity", ErrValidation, poLine.ProductID)
		}
		ordered[poLine.ProductID] = ordered[poLine.ProductID].Add(qty)
	}

	received := make(map[int64]fx.Decimal, len(input.Lines))
	for _, line := range input.Lines {
		if line.ProductID <= 0 {
			return fmt.Errorf("%w: GRN line has invalid product", ErrValidation)
		}
		qty, err := fx.FromLegacyFloat(line.Qty, 4)
		if err != nil || qty.Cmp(zero) <= 0 {
			return fmt.Errorf("%w: quantity for product %d must be positive", ErrValidation, line.ProductID)
		}
		unitCost, err := fx.FromLegacyFloat(line.UnitCost, 4)
		if err != nil || unitCost.Cmp(zero) < 0 {
			return fmt.Errorf("%w: unit cost for product %d must be non-negative", ErrValidation, line.ProductID)
		}
		orderedQty, ok := ordered[line.ProductID]
		if !ok {
			return fmt.Errorf("%w: product %d is not on PO", ErrValidation, line.ProductID)
		}
		received[line.ProductID] = received[line.ProductID].Add(qty)
		if received[line.ProductID].Cmp(orderedQty) > 0 {
			return fmt.Errorf("%w: quantity for product %d exceeds PO quantity", ErrValidation, line.ProductID)
		}
	}
	return nil
}

// earlierMovements is what a release before 000161 called the movements of a receipt.
func earlierMovements(id int64, lines []GRNLine) []uuid.UUID {
	refs := make([]uuid.UUID, len(lines))
	for i, line := range lines {
		refs[i] = uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("GRN:%d:%d", id, line.ProductID)))
	}
	return refs
}

// PostGoodsReceipt posts GRN and updates inventory.
func (s *Service) PostGoodsReceipt(ctx context.Context, companyID, grnID int64) error {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return err
	}
	grn, lines, err := s.repo.GetGRN(ctx, companyID, grnID)
	if err != nil {
		return err
	}
	if grn.Status != GRNStatusDraft {
		return ErrInvalidState
	}
	if len(lines) == 0 {
		return ErrValidation
	}
	if s.inventory == nil {
		return errors.New("inventory integration not configured")
	}
	rate, rateErr := s.receiptRate(ctx, grn)
	var receipts []inventory.InboundInput
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		booked, err := tx.ProductsBookedForGRN(ctx, grnID, grn.CompanyID, earlierMovements(grn.ID, lines))
		if err != nil {
			return err
		}
		if len(booked) > 0 {
			// That release did not convert. Half of a receipt in another
			// currency helps nobody: it is finished as it was begun, and the
			// check of 000163 lists it for a correction.
			rate = fx.FXQuote{}
		} else if rateErr != nil {
			return rateErr
		}
		if err := tx.PostGRNHeader(ctx, grnID, grn.CompanyID, rate); err != nil {
			return err
		}
		var evt GRNPostedEvent
		if evt, receipts, err = receiptPostings(grn, lines, rate, requestUser(ctx)); err != nil {
			return err
		}
		for _, product := range booked {
			// The first line of the product; the others still have to follow.
			if i := slices.IndexFunc(receipts, func(r inventory.InboundInput) bool { return r.ProductID == product }); i >= 0 {
				receipts = slices.Delete(receipts, i, i+1)
			}
		}
		if _, err := s.inventory.PostInboundsTx(ctx, tx.PGXTx(), receipts); err != nil {
			return err
		}
		if s.inspections != nil {
			arrivals := make([]inventory.Arrival, len(receipts))
			for i, r := range receipts {
				arrivals[i] = inventory.Arrival{CompanyID: grn.CompanyID, ActorID: r.ActorID, DocumentID: grn.ID, Document: grn.Number, WarehouseID: r.WarehouseID, ProductID: r.ProductID, Lot: r.LotNumber, Qty: r.Qty}
			}
			if err := s.inspections.GoodsArrived(ctx, tx.PGXTx(), arrivals); err != nil {
				return err
			}
		}
		if s.integration == nil {
			return nil
		}
		return s.integration.HandleGRNPosted(ctx, tx.PGXTx(), evt)
	})
	if err != nil {
		return err
	}
	for _, receipt := range receipts {
		s.inventory.RecordInboundAudit(ctx, receipt)
	}
	s.recordAudit(ctx, "GRN_POST", grnID, map[string]any{"number": grn.Number})
	if s.onReceipt != nil {
		s.onReceipt(ctx, grn.CompanyID, grnID, requestUser(ctx))
	}
	return nil
}

// OnReceipt is called with every receipt that has been posted. What follows from it must not make the receipt fail.
func (s *Service) OnReceipt(do func(ctx context.Context, companyID, receiptID, userID int64)) {
	s.onReceipt = do
}

// receiptMovement names the stock movement of a line of a receipt.
func receiptMovement(receipt, line int64) string { return fmt.Sprintf("GRN-%d-%d", receipt, line) }

// receiptPostings is what a receipt posts to the ledger and to stock, at costs in
// the currency of the company.
func receiptPostings(grn GoodsReceipt, lines []GRNLine, rate fx.FXQuote, actor int64) (GRNPostedEvent, []inventory.InboundInput, error) {
	evt := GRNPostedEvent{ID: grn.ID, Number: grn.Number, SupplierID: grn.SupplierID, WarehouseID: grn.WarehouseID, ReceivedAt: grn.ReceivedAt, PostedBy: actor}
	receipts := make([]inventory.InboundInput, 0, len(lines))
	for _, line := range lines {
		if !rate.Rate.IsZero() {
			var err error
			if line.UnitCost, err = baseCost(line.UnitCost, rate.Rate); err != nil {
				return GRNPostedEvent{}, nil, err
			}
			if line.Value != nil {
				value := line.Value.Mul(rate.Rate).Round(2)
				line.Value = &value
			}
		}
		evt.Lines = append(evt.Lines, GRNLineEvent{ProductID: line.ProductID, Qty: line.Qty, UnitCost: line.UnitCost, Value: line.Value})
		receipts = append(receipts, inventory.InboundInput{
			Code:          receiptMovement(grn.ID, line.ID),
			WarehouseID:   grn.WarehouseID,
			ProductID:     line.ProductID,
			Qty:           line.Qty,
			UnitCost:      line.UnitCost,
			Value:         line.Value,
			Note:          fmt.Sprintf("GRN %s", grn.Number),
			ActorID:       actor,
			RefModule:     "PROCUREMENT",
			RefID:         uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("GRN:%d", grn.ID))).String(),
			LotNumber:     line.LotNumber,
			ExpiryDate:    line.ExpiryDate,
			SerialNumbers: line.SerialNumbers,
		})
	}
	return evt, receipts, nil
}

// receiptRate is the rate of the day of receipt, or the zero value when the
// order is in the currency of the company.
func (s *Service) receiptRate(ctx context.Context, grn GoodsReceipt) (fx.FXQuote, error) {
	currency, base, err := s.repo.GRNCurrencies(ctx, grn.ID, grn.CompanyID)
	if err != nil || currency == base {
		return fx.FXQuote{}, err
	}
	if s.rates == nil {
		return fx.FXQuote{}, fmt.Errorf("procurement: receipt in %s: %w", currency, fx.ErrRateNotFound)
	}
	return s.rates.Resolve(ctx, base, currency, grn.ReceivedAt)
}

func baseCost(cost float64, rate fx.Decimal) (float64, error) {
	original, err := fx.ParseDecimal(strconv.FormatFloat(cost, 'f', 4, 64))
	if err != nil {
		return 0, err
	}
	return strconv.ParseFloat(original.Mul(rate).Round(4).String(), 64)
}

// GetGRNWithLines exposes GRN details for other modules (e.g. AP)
func (s *Service) GetGRNWithLines(ctx context.Context, companyID, id int64) (GoodsReceipt, []GRNLine, error) {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return GoodsReceipt{}, nil, err
	}
	return s.repo.GetGRN(ctx, companyID, id)
}

// GRNDocument returns a goods receipt of the company with the names it is
// shown with.
func (s *Service) GRNDocument(ctx context.Context, companyID, id int64) (GRNDocument, error) {
	reader, ok := s.repo.(interface {
		GRNDocument(ctx context.Context, companyID, id int64) (GRNDocument, error)
	})
	if !ok {
		return GRNDocument{}, errors.New("procurement: repository cannot read documents")
	}
	return reader.GRNDocument(ctx, companyID, id)
}

// GetPOWithLines exposes PO details for other modules (e.g. AP)
func (s *Service) GetPOWithLines(ctx context.Context, companyID, id int64) (PurchaseOrder, []POLine, error) {
	if err := enforceRequestCompany(ctx, companyID); err != nil {
		return PurchaseOrder{}, nil, err
	}
	return s.repo.GetPO(ctx, companyID, id)
}

// ListPOs returns paginated purchase orders.
func (s *Service) ListPOs(ctx context.Context, limit, offset int, filters ListFilters) ([]POListItem, int, error) {
	if limit <= 0 {
		limit = 20
	}
	if err := enforceRequestCompany(ctx, filters.CompanyID); err != nil {
		return nil, 0, err
	}
	return s.repo.ListPOs(ctx, limit, offset, filters)
}

// ListGRNs returns paginated goods receipts.
func (s *Service) ListGRNs(ctx context.Context, limit, offset int, filters ListFilters) ([]GRNListItem, int, error) {
	if limit <= 0 {
		limit = 20
	}
	if err := enforceRequestCompany(ctx, filters.CompanyID); err != nil {
		return nil, 0, err
	}
	return s.repo.ListGRNs(ctx, limit, offset, filters)
}

// CreateGoodsReturnGRN creates a goods return from a posted GRN.
func (s *Service) CreateGoodsReturnGRN(ctx context.Context, input CreateGoodsReturnGRNInput) (GoodsReturnGRN, error) {
	if len(input.Lines) == 0 {
		return GoodsReturnGRN{}, errors.New("at least one return line is required")
	}
	if err := enforceRequestCompany(ctx, input.CompanyID); err != nil {
		return GoodsReturnGRN{}, err
	}
	if input.CompanyID <= 0 {
		return GoodsReturnGRN{}, fmt.Errorf("%w: GRN company is required", ErrValidation)
	}
	grn, grnLines, err := s.repo.GetGRN(ctx, input.CompanyID, input.GRNID)
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	input, err = normalizeGoodsReturnInput(input, grn)
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	if grn.Status != GRNStatusPosted {
		return GoodsReturnGRN{}, errors.New("GRN must be posted before creating a return")
	}
	if input.ReturnDate.IsZero() {
		input.ReturnDate = shared.BusinessToday()
	}
	if day := input.ReturnDate.Format(time.DateOnly); day > shared.BusinessToday().Format(time.DateOnly) || day < grn.ReceivedAt.Format(time.DateOnly) {
		return GoodsReturnGRN{}, ErrReturnDate
	}
	grnLineMap := make(map[int64]GRNLine, len(grnLines))
	for _, line := range grnLines {
		grnLineMap[line.ID] = line
	}
	// GRN quantities are NUMERIC(14,4). Keep the cumulative guard in the same
	// exact decimal domain so values such as 0.1 + 0.2 do not exceed 0.3 due to
	// binary floating-point representation before they reach PostgreSQL.
	requestedQty := make(map[int64]fx.Decimal)
	number, err := s.repo.NextNumber(ctx, shared.GoodsReturnNumbers, input.CompanyID)
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	var id int64
	// The trigger adds up what other returns have after it has locked the line of the
	// receipt; it has to see those that were stored while it waited.
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		id, err = tx.CreateGoodsReturnGRN(ctx, GoodsReturnGRN{
			Number:      number,
			CompanyID:   input.CompanyID,
			SupplierID:  input.SupplierID,
			GRNID:       input.GRNID,
			WarehouseID: input.WarehouseID,
			ReturnDate:  input.ReturnDate,
			Status:      GoodsReturnStatusDraft,
			Reason:      input.Reason,
			Notes:       input.Notes,
			CreatedBy:   input.CreatedBy,
		})
		if err != nil {
			return err
		}
		for _, line := range input.Lines {
			originalLine, ok := grnLineMap[line.GRNLineID]
			if !ok {
				return fmt.Errorf("GRN line %d not found", line.GRNLineID)
			}
			if line.ProductID != originalLine.ProductID {
				return fmt.Errorf("product mismatch on GRN line %d", line.GRNLineID)
			}
			returnedQty, err := fx.FromLegacyFloat(line.QuantityReturned, 4)
			if err != nil || returnedQty.Cmp(fx.MustDecimal("0")) <= 0 {
				return ErrNothingReturned
			}
			originalQty, err := fx.FromLegacyFloat(originalLine.Qty, 4)
			if err != nil {
				return fmt.Errorf("invalid GRN line quantity")
			}
			requestedQty[line.GRNLineID] = requestedQty[line.GRNLineID].Add(returnedQty)
			if requestedQty[line.GRNLineID].Cmp(originalQty) > 0 {
				return ErrReturnsTooMuch
			}
			if err := tx.InsertGoodsReturnGRNLine(ctx, GoodsReturnGRNLine{
				GoodsReturnGRNID: id,
				GRNLineID:        line.GRNLineID,
				ProductID:        line.ProductID,
				QuantityReturned: line.QuantityReturned,
				UnitCost:         originalLine.UnitCost,
				Notes:            line.Notes,
				LineOrder:        line.LineOrder,
				Written:          line.Written,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	s.recordAudit(ctx, "GOODS_RETURN_CREATE", id, map[string]any{"number": number, "grn_id": input.GRNID})
	return s.getGoodsReturnGRN(ctx, input.CompanyID, id)
}

// normalizeGoodsReturnInput binds a return to the already persisted GRN
// facts, which were found in the company of the caller. A caller may omit
// supplier/warehouse values for convenience, but may not choose replacements for
// an existing receipt. This prevents a valid GRN from being used to create a
// return in another warehouse.
func normalizeGoodsReturnInput(input CreateGoodsReturnGRNInput, grn GoodsReceipt) (CreateGoodsReturnGRNInput, error) {
	if grn.SupplierID <= 0 {
		return CreateGoodsReturnGRNInput{}, fmt.Errorf("%w: GRN supplier is required", ErrValidation)
	}
	if input.SupplierID == 0 {
		input.SupplierID = grn.SupplierID
	}
	if input.SupplierID != grn.SupplierID {
		return CreateGoodsReturnGRNInput{}, fmt.Errorf("%w: return supplier does not match GRN supplier", ErrValidation)
	}
	if grn.WarehouseID > 0 {
		if input.WarehouseID == 0 {
			input.WarehouseID = grn.WarehouseID
		}
		if input.WarehouseID != grn.WarehouseID {
			return CreateGoodsReturnGRNInput{}, fmt.Errorf("%w: return warehouse does not match GRN warehouse", ErrValidation)
		}
	} else if input.WarehouseID <= 0 {
		return CreateGoodsReturnGRNInput{}, fmt.Errorf("%w: return warehouse is required", ErrValidation)
	}
	return input, nil
}

// ConfirmGoodsReturnGRN confirms a goods return, posts negative inventory adjustment,
// and fires the integration event.
func (s *Service) ConfirmGoodsReturnGRN(ctx context.Context, companyID, id, actorID int64) (GoodsReturnGRN, error) {
	ret, lines, err := s.getGoodsReturnGRNWithLines(ctx, companyID, id)
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	if ret.Status != GoodsReturnStatusDraft {
		return GoodsReturnGRN{}, ErrInvalidState
	}
	if s.inventory == nil {
		return GoodsReturnGRN{}, errors.New("inventory integration not configured")
	}
	var adjustments []inventory.AdjustmentInput
	err = s.withReadCommittedTx(ctx, func(ctx context.Context, tx TxRepository) error {
		var err error
		adjustments, err = s.leave(ctx, tx, ret, lines, actorID)
		return err
	})
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	for _, adjustment := range adjustments {
		s.inventory.RecordAdjustmentAudit(ctx, adjustment)
	}
	s.recordAudit(ctx, "GOODS_RETURN_CONFIRM", id, map[string]any{"number": ret.Number})
	return s.getGoodsReturnGRN(ctx, companyID, id)
}

// leave confirms a return: its goods leave the stock, at the cost at which they came. It returns the movements.
func (s *Service) leave(ctx context.Context, tx TxRepository, ret GoodsReturnGRN, lines []GoodsReturnGRNLine, actorID int64) ([]inventory.AdjustmentInput, error) {
	adjustments := make([]inventory.AdjustmentInput, 0, len(lines))
	valued := false
	for _, line := range lines {
		valued = valued || line.Value != nil
		refID := uuid.NewSHA1(uuid.Nil, []byte(fmt.Sprintf("GRN-RET:%d:%d", ret.ID, line.ProductID)))
		adjustments = append(adjustments, inventory.AdjustmentInput{
			Code:        fmt.Sprintf("GRN-RET-%d-%d", ret.ID, line.ID),
			WarehouseID: ret.WarehouseID,
			ProductID:   line.ProductID,
			Qty:         -line.QuantityReturned,
			LotNumber:   line.LotNumber,
			CostOf:      receiptMovement(ret.GRNID, line.GRNLineID),
			UnitCost:    line.ReceiptCost,
			Note:        fmt.Sprintf("Goods return %s", ret.Number),
			ActorID:     actorID,
			RefModule:   "PURCHASE_RETURN",
			RefID:       refID.String(),
		})
	}
	if err := tx.ConfirmGoodsReturnGRN(ctx, ret.CompanyID, ret.ID, actorID); err != nil {
		return nil, err
	}
	if valued {
		values, err := tx.ReturnValues(ctx, ret.ID)
		if err != nil {
			return nil, err
		}
		for i, line := range lines {
			if value, ok := values[line.ID]; ok {
				adjustments[i].ReceiptValue = &value
			}
		}
	}
	_, err := s.inventory.PostAdjustmentsTx(ctx, tx.PGXTx(), adjustments)
	return adjustments, err
}

// SendBackTx makes a return of goods of a receipt and confirms it, as part of the transaction of whoever decides that they go
// back. Its credit is made on its page, as that of any other.
func (s *Service) SendBackTx(ctx context.Context, dbtx pgx.Tx, goods inventory.GoodsBack) (sent inventory.SentBack, err error) {
	if s.inventory == nil {
		return sent, errors.New("inventory integration not configured")
	}
	q := sqlc.New(dbtx)
	tx := &txRepo{queries: q, tx: dbtx}
	receipt, err := q.GetGRN(ctx, sqlc.GetGRNParams{ID: goods.ReceiptID, CompanyID: ofCompany(goods.CompanyID)})
	if errors.Is(err, pgx.ErrNoRows) || err == nil && receipt.WarehouseID != goods.WarehouseID {
		return sent, ErrNotFound
	}
	if err != nil {
		return sent, err
	}
	lines, err := q.LinesToReturn(ctx, sqlc.LinesToReturnParams{ReceiptID: goods.ReceiptID, CompanyID: goods.CompanyID})
	if err != nil {
		return sent, err
	}
	number, err := shared.NextDocumentNumber(ctx, dbtx, shared.GoodsReturnNumbers, goods.CompanyID, time.Now())
	if err != nil {
		return sent, err
	}
	if sent.ReturnID, err = tx.CreateGoodsReturnGRN(ctx, GoodsReturnGRN{Number: number, CompanyID: goods.CompanyID, SupplierID: receipt.SupplierID, GRNID: goods.ReceiptID, WarehouseID: goods.WarehouseID, ReturnDate: shared.BusinessToday(), Status: GoodsReturnStatusDraft, Reason: goods.Reason, CreatedBy: goods.ActorID}); err != nil {
		return sent, err
	}
	rest := goods.Qty
	for i, line := range lines {
		left, err := fx.ParseDecimal(line.QuantityLeft)
		if err != nil {
			return sent, err
		}
		if line.ProductID != goods.ProductID || line.LotNumber != goods.Lot || left.Cmp(fx.Decimal{}) <= 0 || rest.IsZero() {
			continue
		}
		if left.Cmp(rest) > 0 {
			left = rest
		}
		cost, err := fx.ParseDecimal(line.UnitCost)
		if err != nil {
			return sent, err
		}
		if err := tx.InsertGoodsReturnGRNLine(ctx, GoodsReturnGRNLine{GoodsReturnGRNID: sent.ReturnID, GRNLineID: line.ID, ProductID: line.ProductID, QuantityReturned: left.Float64(), UnitCost: cost.Float64(), LineOrder: i}); err != nil {
			return sent, err
		}
		rest = rest.Sub(left)
	}
	if !rest.IsZero() {
		return sent, ErrReturnsTooMuch
	}
	ret, back, err := (&Repository{queries: q}).GetGoodsReturnGRN(ctx, goods.CompanyID, sent.ReturnID)
	if err != nil {
		return sent, err
	}
	if sent.Movements, err = s.leave(ctx, tx, ret, back, goods.ActorID); err != nil {
		return sent, err
	}
	return sent, shared.RecordAudit(ctx, dbtx, shared.AuditLog{CompanyID: goods.CompanyID, ActorID: goods.ActorID, Action: "GOODS_RETURN_CONFIRM", Entity: "procurement", EntityID: strconv.FormatInt(sent.ReturnID, 10), Meta: map[string]any{"number": number, "grn_id": goods.ReceiptID}})
}

// CancelGoodsReturnGRN cancels a draft goods return.
func (s *Service) CancelGoodsReturnGRN(ctx context.Context, companyID, id, actorID int64) (GoodsReturnGRN, error) {
	ret, _, err := s.getGoodsReturnGRNWithLines(ctx, companyID, id)
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	if ret.Status != GoodsReturnStatusDraft {
		return GoodsReturnGRN{}, ErrInvalidState
	}
	err = s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) error {
		return tx.CancelGoodsReturnGRN(ctx, companyID, id, actorID)
	})
	if err != nil {
		return GoodsReturnGRN{}, err
	}
	s.recordAudit(ctx, "GOODS_RETURN_CANCEL", id, map[string]any{"number": ret.Number})
	return s.getGoodsReturnGRN(ctx, companyID, id)
}

// GetGoodsReturnGRN returns a goods return with lines.
func (s *Service) GetGoodsReturnGRN(ctx context.Context, companyID, id int64) (GoodsReturnGRN, error) {
	return s.getGoodsReturnGRN(ctx, companyID, id)
}

// ListGoodsReturnGRNs returns all goods returns.
func (s *Service) ListGoodsReturnGRNs(ctx context.Context) ([]GoodsReturnGRN, error) {
	if repo, ok := s.repo.(GoodsReturnRepositoryPort); ok {
		items, err := repo.ListGoodsReturnGRNs(ctx)
		if err != nil {
			return nil, err
		}
		if shared.SessionFromContext(ctx) == nil {
			return items, nil
		}
		identity, ok := shared.IdentityFromContext(ctx)
		if !ok || identity.CompanyID <= 0 {
			return nil, ErrCompanyScopeRequired
		}
		scoped := make([]GoodsReturnGRN, 0, len(items))
		for _, item := range items {
			if item.CompanyID == identity.CompanyID {
				scoped = append(scoped, item)
			}
		}
		return scoped, nil
	}
	return nil, errors.New("goods return repository not available")
}

func (s *Service) getGoodsReturnGRN(ctx context.Context, companyID, id int64) (GoodsReturnGRN, error) {
	if repo, ok := s.repo.(GoodsReturnRepositoryPort); ok {
		if err := enforceRequestCompany(ctx, companyID); err != nil {
			return GoodsReturnGRN{}, err
		}
		ret, lines, err := repo.GetGoodsReturnGRN(ctx, companyID, id)
		if err != nil {
			return GoodsReturnGRN{}, err
		}
		ret.Lines = lines
		return ret, nil
	}
	return GoodsReturnGRN{}, errors.New("goods return repository not available")
}

func (s *Service) getGoodsReturnGRNWithLines(ctx context.Context, companyID, id int64) (GoodsReturnGRN, []GoodsReturnGRNLine, error) {
	if repo, ok := s.repo.(GoodsReturnRepositoryPort); ok {
		if err := enforceRequestCompany(ctx, companyID); err != nil {
			return GoodsReturnGRN{}, nil, err
		}
		return repo.GetGoodsReturnGRN(ctx, companyID, id)
	}
	return GoodsReturnGRN{}, nil, errors.New("goods return repository not available")
}

// requestUser returns the user whose request this is, 0 outside of one.
func requestUser(ctx context.Context) int64 {
	identity, _ := shared.IdentityFromContext(ctx)
	return identity.UserID
}

func (s *Service) recordAudit(ctx context.Context, action string, entityID int64, meta map[string]any) {
	if s.audit == nil {
		return
	}
	_ = s.audit.Record(ctx, shared.AuditLog{ActorID: requestUser(ctx), Action: action, Entity: "procurement", EntityID: fmt.Sprintf("%d", entityID), Meta: meta})
}

func defaultString(value string, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func defaultTime(value time.Time) time.Time {
	if value.IsZero() {
		return time.Now()
	}
	return value
}
