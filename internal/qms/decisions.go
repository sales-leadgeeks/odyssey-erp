package qms

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// What becomes of goods that failed an inspection. Somebody other than whoever inspected them decides, about all of them or
// in parts. Each decision moves the goods that it is about and takes just those off their hold, in one transaction.
const (
	UseAsIs   = "USE_AS_IS"
	Scrap     = "SCRAP"
	SendBack  = "RETURN" // to the supplier
	MakeAgain = "REWORK" // at their step of production
	NotFound  = "NOT_FOUND"
)

var (
	// ErrGoodsToDecide: goods that failed are not let go on the page of holds, but decided about.
	ErrGoodsToDecide = errors.New("qms: somebody has to decide about these goods")
	// ErrNothingToDecide: the inspection has not failed, or everything has been decided.
	ErrNothingToDecide = errors.New("qms: there is nothing to decide about these goods")
	// ErrDecidedMeanwhile: the page showed another quantity than there is.
	ErrDecidedMeanwhile = errors.New("qms: the goods have changed since they were shown")
)

func init() {
	shared.RegisterUserSafeMessage(ErrGoodsToDecide, "Barang ini gagal diperiksa: putuskan di halaman pemeriksaannya; perlu hak qms.goods.decide / These goods failed their inspection: decide on the page of the inspection; that takes the right qms.goods.decide")
	shared.RegisterUserSafeMessage(ErrNothingToDecide, "Tidak ada yang perlu diputuskan: pemeriksaannya belum gagal, atau semuanya sudah diputuskan / There is nothing to decide: the inspection has not failed, or all of it has been decided")
	shared.RegisterUserSafeMessage(ErrDecidedMeanwhile, "Barangnya sudah berubah sejak ditampilkan; periksa lagi berapa yang menunggu / The goods have changed since they were shown; look again how many wait")
}

// Stock moves goods, as *inventory.Service does.
type Stock interface {
	PostAdjustmentTx(ctx context.Context, tx pgx.Tx, input inventory.AdjustmentInput) (inventory.StockCardEntry, error)
	RecordAdjustmentAudit(ctx context.Context, input inventory.AdjustmentInput)
}

// Returns sends goods back to a supplier, as *procurement.Service does.
type Returns interface {
	SendBackTx(ctx context.Context, tx pgx.Tx, goods inventory.GoodsBack) (inventory.SentBack, error)
}

// Production takes pieces from the good ones of a step, as *mrp.ProductionExecutor does: they are lost, or made again. It
// returns the report that says so.
type Production interface {
	// MayDoAgain says whether pieces can be made again at a step.
	MayDoAgain(ctx context.Context, tx pgx.Tx, companyID, orderID, operationID int64) (bool, error)
	TakeFromStepTx(ctx context.Context, tx pgx.Tx, companyID, actorID, operationID int64, quantity fx.Decimal, again bool) (report int64, err error)
}

// CarryOut gives the service what it takes to do what somebody decides. Without it nobody can decide.
func (s *Service) CarryOut(stock Stock, returns Returns, production Production) {
	s.stock, s.returns, s.production = stock, returns, production
}

// Decision is what somebody decides about goods of an inspection.
type Decision struct {
	By
	InspectionID     int64
	HoldID           int64 // that they are on, 0 for pieces at a step
	WarehouseID      int64 // where they are
	Lot              string
	What             string
	Quantity, Reason string
	ReceiptID        int64   // by which they go back
	Serials          []int64 // of the pieces that leave, if somebody names them
	Seen             string  // how many waited when they looked
}

func decisionReason(text string) (string, error) {
	text = strings.TrimSpace(strings.ReplaceAll(text, " / ", "/")) // two languages are for our own reasons
	if text == "" || utf8.RuneCountInString(text) > 500 {
		return "", refuse("Tulis alasannya, paling banyak 500 huruf / Write the reason, at most 500 letters")
	}
	return text, nil
}

// goodsOf are the goods of a failed inspection that wait for a decision. After the inspection of a step they can be at the
// step, or finished goods in a warehouse, and are never more than were inspected; those that are neither here nor there are
// missing.
func goodsOf(ctx context.Context, q *sqlc.Queries, companyID, id int64, operation bool) ([]sqlc.GoodsToDecideRow, error) {
	goods, err := q.GoodsToDecide(ctx, sqlc.GoodsToDecideParams{ID: id, CompanyID: companyID})
	if err != nil || !operation {
		return goods, err
	}
	step, err := q.PiecesToDecide(ctx, sqlc.PiecesToDecideParams{ID: id, CompanyID: companyID})
	if err != nil {
		return nil, noRowsIsNil(err)
	}
	all, err := fx.ParseDecimal(step.Quantity)
	if err != nil {
		return nil, err
	}
	goods = append([]sqlc.GoodsToDecideRow{{Quantity: step.AtStep}}, goods...)
	left := all
	for i := range goods {
		here, err := fx.ParseDecimal(goods[i].Quantity)
		if err != nil {
			return nil, err
		}
		goods[i].Quantity, goods[i].Missing = shortNumber(least(here, all).String()), "0"
		left = left.Sub(least(here, left))
	}
	goods[0].Missing = shortNumber(left.String())
	return goods, nil
}

// toDecide locks a failed inspection with its goods and returns them. Everybody takes the production order first, then the
// balances of the goods by warehouse and product, the inspection and its hold.
func (s *Service) toDecide(ctx context.Context, q *sqlc.Queries, by By, id int64) (Inspection, []sqlc.GoodsToDecideRow, error) {
	if _, err := q.OrderOfInspection(ctx, sqlc.OrderOfInspectionParams{ID: id, CompanyID: by.CompanyID}); noRowsIsNil(err) != nil {
		return Inspection{}, nil, err
	}
	goods, err := q.GoodsToDecide(ctx, sqlc.GoodsToDecideParams{ID: id, CompanyID: by.CompanyID})
	if err != nil {
		return Inspection{}, nil, err
	}
	var places []inventory.StockKey
	for _, g := range goods {
		places = append(places, inventory.StockKey{WarehouseID: g.WarehouseID, ProductID: g.ProductID})
	}
	slices.SortFunc(places, func(a, b inventory.StockKey) int {
		return cmp.Or(cmp.Compare(a.WarehouseID, b.WarehouseID), cmp.Compare(a.ProductID, b.ProductID))
	})
	places = slices.Compact(places)
	for _, at := range places {
		if _, err := q.LockStockToInspect(ctx, sqlc.LockStockToInspectParams{ProductID: at.ProductID, WarehouseID: at.WarehouseID, CompanyID: by.CompanyID}); noRowsIsNil(err) != nil {
			return Inspection{}, nil, err
		}
	}
	insp, err := (&Repository{queries: q}).GetInspectionForUpdate(ctx, id, by.CompanyID)
	if err != nil {
		return insp, nil, err
	}
	if insp.HoldID != 0 {
		if err := q.LockHoldOfInspection(ctx, sqlc.LockHoldOfInspectionParams{CompanyID: by.CompanyID, HoldID: insp.HoldID}); err != nil {
			return insp, nil, err
		}
	}
	mine, err := q.WhoeverInspected(ctx, sqlc.WhoeverInspectedParams{ID: id, CompanyID: by.CompanyID, UserID: by.UserID})
	switch {
	case err != nil:
		return insp, nil, err
	case insp.Status != InspectionStatusHold || insp.Quantity == "":
		return insp, nil, ErrNothingToDecide
	case mine:
		return insp, nil, ErrOwnInspection
	}
	goods, err = goodsOf(ctx, q, by.CompanyID, id, insp.OperationID != 0)
	if err == nil && slices.ContainsFunc(goods, func(g sqlc.GoodsToDecideRow) bool { // counted into another warehouse just now
		return g.WarehouseID != 0 && !slices.Contains(places, inventory.StockKey{WarehouseID: g.WarehouseID, ProductID: g.ProductID})
	}) {
		err = ErrDecidedMeanwhile
	}
	return insp, goods, err
}

// Decide carries out a decision about goods of a failed inspection, all of them or a part.
func (s *Service) Decide(ctx context.Context, in Decision) error {
	var err error
	if in.Reason, err = decisionReason(in.Reason); err != nil {
		return err
	}
	text, err := shared.ParseAmountText(in.Quantity)
	if err != nil {
		return err
	}
	quantity, err := fx.ParseDecimal(text)
	if err != nil {
		return err
	}
	if quantity.Cmp(fx.Decimal{}) <= 0 || quantity.Round(4).Cmp(quantity) != 0 {
		return refuse("Isi jumlah lebih dari nol, dengan paling banyak empat angka di belakang titik / Enter a quantity above zero, with at most four digits after the point")
	}
	if s.stock == nil || s.returns == nil || s.production == nil {
		return errors.New("qms: nothing can be carried out")
	}
	var moved []inventory.AdjustmentInput
	err = pgx.BeginTxFunc(ctx, s.repo.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		insp, all, err := s.toDecide(ctx, q, in.By, in.InspectionID)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(g sqlc.GoodsToDecideRow) bool {
			return g.HoldID == in.HoldID && g.WarehouseID == in.WarehouseID && g.Lot == in.Lot
		})
		if i < 0 {
			return ErrDecidedMeanwhile
		}
		goods := all[i]
		waiting, err := fx.ParseDecimal(goods.Quantity)
		if err != nil {
			return err
		}
		switch {
		case goods.Quantity != in.Seen:
			return ErrDecidedMeanwhile
		case waiting.IsZero():
			return ErrNothingToDecide
		case quantity.Cmp(waiting) > 0:
			return refuse(fmt.Sprintf("Hanya %s yang menunggu keputusan / Only %s wait for a decision", goods.Quantity, goods.Quantity))
		case !slices.Contains(decisionsAbout(insp, goods), in.What):
			return refuse("Pilih salah satu keputusan / Choose one of the decisions")
		case len(in.Serials) > 0 && in.What != Scrap && in.What != SendBack:
			return refuse("Nomor seri hanya disebut untuk barang yang keluar / Serial numbers are only named for goods that leave")
		}
		id, err := q.NextGoodsDecision(ctx)
		if err != nil {
			return err
		}
		amount := quantity.String()
		// The goods come off their hold before they move, and nothing else does.
		if in.HoldID != 0 && !goods.Whole {
			if changed, err := q.HoldLess(ctx, sqlc.HoldLessParams{Quantity: amount, ID: in.HoldID, CompanyID: in.CompanyID}); err != nil {
				return err
			} else if changed == 0 {
				return ErrDecidedMeanwhile
			}
		}
		var back, report int64
		switch {
		case in.What == UseAsIs:
		case in.HoldID == 0:
			report, err = s.production.TakeFromStepTx(ctx, tx, in.CompanyID, in.UserID, insp.OperationID, quantity, in.What == MakeAgain)
		case in.What == SendBack:
			var from []sqlc.ReceiptsOfGoodsRow
			if from, err = q.ReceiptsOfGoods(ctx, sqlc.ReceiptsOfGoodsParams{WarehouseID: goods.WarehouseID, Lot: goods.Lot, ID: insp.ID, CompanyID: in.CompanyID}); err != nil {
				return err
			}
			if !slices.ContainsFunc(from, func(g sqlc.ReceiptsOfGoodsRow) bool { return g.ID == in.ReceiptID }) {
				return refuse("Pilih penerimaan yang membawa barang ini / Choose the receipt that brought these goods")
			}
			var sent inventory.SentBack
			sent, err = s.returns.SendBackTx(ctx, tx, inventory.GoodsBack{CompanyID: in.CompanyID, ActorID: in.UserID, ReceiptID: in.ReceiptID, WarehouseID: goods.WarehouseID, ProductID: goods.ProductID, Lot: goods.Lot, Reason: in.Reason, Qty: quantity})
			back, moved = sent.ReturnID, sent.Movements
		default:
			code := fmt.Sprintf("QMS-DECISION-%d", id)
			out := inventory.AdjustmentInput{Code: code, WarehouseID: goods.WarehouseID, ProductID: goods.ProductID, LotNumber: goods.Lot, Qty: -quantity.Float64(), ActorID: in.UserID, RefModule: "QMS", RefID: uuid.NewSHA1(uuid.Nil, []byte(code)).String(),
				Note: "Dibuang setelah pemeriksaan / Scrapped after an inspection: " + in.Reason}
			if insp.OperationID != 0 { // what is on hold is the order, with all its goods
				for _, g := range all {
					out.OfHolds = append(out.OfHolds, g.HoldID)
				}
			}
			_, err = s.stock.PostAdjustmentTx(ctx, tx, out)
			moved = []inventory.AdjustmentInput{out}
		}
		if other := (*inventory.QualityHoldError)(nil); errors.As(err, &other) {
			why, because, both := strings.Cut(other.Reason, " / ")
			if !both {
				because = why
			}
			return refuse(fmt.Sprintf("Barang ini juga ditahan oleh penahanan #%d (%s); lepaskan dulu yang itu / These goods are on hold by #%d as well (%s); release that one first", other.HoldID, why, other.HoldID, because))
		}
		if err != nil {
			return err
		}
		if len(in.Serials) > 0 {
			if err := inventory.NameSerialsTx(ctx, tx, in.CompanyID, in.UserID, inventory.StockKey{WarehouseID: goods.WarehouseID, ProductID: goods.ProductID}, goods.Lot, moved, in.Serials); err != nil {
				return err
			}
		}
		if err := q.AddGoodsDecision(ctx, sqlc.AddGoodsDecisionParams{ID: id, CompanyID: in.CompanyID, InspectionID: in.InspectionID, HoldID: in.HoldID, Decision: in.What, Quantity: amount, WarehouseID: goods.WarehouseID, LotNumber: goods.Lot, Reason: in.Reason, DecidedBy: in.UserID, GoodsReturnID: back, ReportID: report}); err != nil {
			return err
		}
		if err := s.recordTx(ctx, tx, in.UserID, AuditEntityInspection, "decide", in.InspectionID, map[string]any{"company_id": in.CompanyID, "decision": in.What, "quantity": shortNumber(amount), "lot": goods.Lot, "reason": in.Reason, "goods_return_id": back}); err != nil {
			return err
		}
		return s.closeIfDecided(ctx, tx, in.By, insp)
	})
	if err != nil {
		return err
	}
	for _, out := range moved {
		s.stock.RecordAdjustmentAudit(ctx, out)
	}
	return nil
}

// decisionsAbout are those that can be carried out: production makes pieces again that are at a step, and what somebody has
// received can go back to a supplier.
func decisionsAbout(insp Inspection, goods sqlc.GoodsToDecideRow) []string {
	switch {
	case goods.HoldID == 0:
		return []string{UseAsIs, MakeAgain, Scrap}
	case insp.OperationID != 0:
		return []string{UseAsIs, Scrap}
	}
	return []string{UseAsIs, Scrap, SendBack}
}

// closeIfDecided closes an inspection when none of its goods wait any more, neither here nor for a count to find them, and
// with it the hold: that on an order goes on as a whole.
func (s *Service) closeIfDecided(ctx context.Context, tx pgx.Tx, by By, insp Inspection) error {
	q := sqlc.New(tx)
	left, err := goodsOf(ctx, q, by.CompanyID, insp.ID, insp.OperationID != 0)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(left, func(g sqlc.GoodsToDecideRow) bool { return g.Quantity != "0" || g.Missing != "0" }) {
		return nil
	}
	if err := s.letGo(ctx, s.on(tx), by, insp.HoldID, insp.ID); err != nil {
		return err
	}
	if changed, err := q.CloseDecidedInspection(ctx, sqlc.CloseDecidedInspectionParams{ActorID: by.UserID, ID: insp.ID, CompanyID: by.CompanyID}); err != nil {
		return err
	} else if changed == 0 {
		return ErrStatusChanged
	}
	return s.recordTx(ctx, tx, by.UserID, AuditEntityInspection, "close", insp.ID, map[string]any{"company_id": by.CompanyID})
}

// ExpectNoMore says that goods which a count did not find will not turn up. The count has written them off already: nothing
// moves, and nothing is posted.
func (s *Service) ExpectNoMore(ctx context.Context, by By, id int64, reason string) error {
	reason, err := decisionReason(reason)
	if err != nil {
		return err
	}
	return pgx.BeginTxFunc(ctx, s.repo.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		insp, goods, err := s.toDecide(ctx, q, by, id)
		if err != nil {
			return err
		}
		var missing fx.Decimal
		for _, g := range goods {
			one, err := fx.ParseDecimal(g.Missing)
			if err != nil {
				return err
			}
			missing = missing.Add(one)
		}
		if missing.IsZero() {
			return ErrNothingToDecide
		}
		if err := q.ExpectNoMore(ctx, sqlc.ExpectNoMoreParams{CompanyID: by.CompanyID, HoldID: insp.HoldID}); err != nil {
			return err
		}
		decision, err := q.NextGoodsDecision(ctx)
		if err != nil {
			return err
		}
		if err := q.AddGoodsDecision(ctx, sqlc.AddGoodsDecisionParams{ID: decision, CompanyID: by.CompanyID, InspectionID: id, HoldID: insp.HoldID, Decision: NotFound, Quantity: missing.String(), Reason: reason, DecidedBy: by.UserID}); err != nil {
			return err
		}
		if err := s.recordTx(ctx, tx, by.UserID, AuditEntityInspection, "decide", id, map[string]any{"company_id": by.CompanyID, "decision": NotFound, "quantity": shortNumber(missing.String()), "reason": reason}); err != nil {
			return err
		}
		return s.closeIfDecided(ctx, tx, by, insp)
	})
}

// GoodsWaiting are goods that somebody can decide about, with what the form offers for them.
type GoodsWaiting struct {
	sqlc.GoodsToDecideRow
	Receipts []sqlc.ReceiptsOfGoodsRow // by which they can go back
	Serials  []sqlc.PiecesOfGoodsRow
	Again    bool // they can be made again
	// StepInspected are finished goods: what was inspected is a step of their order.
	StepInspected bool
}

// Decided is what has been decided about the goods of an inspection, and what waits.
type Decided struct {
	Decisions []sqlc.GoodsDecisionsRow
	Waiting   []GoodsWaiting
	Mine      bool   // the viewer has inspected them
	Missing   string // how many are nowhere, so that somebody can say that nobody waits for them
}

// DecisionsOf reads it for the page of an inspection.
func (s *Service) DecisionsOf(ctx context.Context, by By, insp Inspection) (d Decided, err error) {
	q := s.repo.queries
	if insp.Quantity == "" {
		return d, nil
	}
	if d.Decisions, err = q.GoodsDecisions(ctx, sqlc.GoodsDecisionsParams{CompanyID: by.CompanyID, InspectionID: insp.ID}); err != nil || insp.Status != InspectionStatusHold {
		return d, err
	}
	if d.Mine, err = q.WhoeverInspected(ctx, sqlc.WhoeverInspectedParams{ID: insp.ID, CompanyID: by.CompanyID, UserID: by.UserID}); err != nil {
		return d, err
	}
	goods, err := goodsOf(ctx, q, by.CompanyID, insp.ID, insp.OperationID != 0)
	if err != nil {
		return d, err
	}
	var missing fx.Decimal
	for _, g := range goods {
		some, err := fx.ParseDecimal(g.Missing)
		if err != nil {
			return d, err
		}
		if missing = missing.Add(some); !missing.IsZero() {
			d.Missing = shortNumber(missing.String())
		}
		if g.Quantity == "0" {
			continue
		}
		one := GoodsWaiting{GoodsToDecideRow: g, StepInspected: insp.OperationID != 0}
		if g.HoldID == 0 && s.production != nil && insp.ReferenceID != nil {
			if err := pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) (err error) {
				one.Again, err = s.production.MayDoAgain(ctx, tx, by.CompanyID, *insp.ReferenceID, insp.OperationID)
				return err
			}); err != nil {
				return d, err
			}
		}
		if g.HoldID != 0 {
			if one.Receipts, err = q.ReceiptsOfGoods(ctx, sqlc.ReceiptsOfGoodsParams{WarehouseID: g.WarehouseID, Lot: g.Lot, ID: insp.ID, CompanyID: by.CompanyID}); err != nil {
				return d, err
			}
			if one.Serials, err = q.PiecesOfGoods(ctx, sqlc.PiecesOfGoodsParams{CompanyID: by.CompanyID, ProductID: g.ProductID, WarehouseID: g.WarehouseID, Lot: g.Lot}); err != nil {
				return d, err
			}
		}
		d.Waiting = append(d.Waiting, one)
	}
	return d, nil
}
