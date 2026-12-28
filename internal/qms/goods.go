package qms

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Inspections that name their goods. Receipts, production and people ask for them, by a plan. Whoever asks holds the
// goods in the same transaction, so that nobody takes them in between.

const waitsForInspection = "Menunggu pemeriksaan / Waits for its inspection"

// asked is an inspection that is about to be made.
type asked struct {
	name, description, module string
	document, inspector       int64
	at                        *time.Time
	plan                      *sqlc.PlansForRow
	product, warehouse        int64
	lot, operation            int64
	quantity                  fx.Decimal
	hold                      bool
}

func (r *Repository) ask(ctx context.Context, s *Service, by By, a asked) (int64, error) {
	params := sqlc.AskForInspectionParams{CompanyID: by.CompanyID, ActorID: by.UserID, Name: cutName(a.name), Description: a.description, ReferenceModule: pgtype.Text{String: a.module, Valid: true}, ReferenceID: a.document,
		InspectorID: a.inspector, ProductID: a.product, WarehouseID: a.warehouse, LotID: a.lot, OperationID: a.operation, Quantity: a.quantity.String()}
	if a.at != nil {
		params.ScheduledAt = pgtype.Timestamptz{Time: *a.at, Valid: true}
	}
	meta := map[string]any{"company_id": by.CompanyID, "reference_module": a.module}
	if a.plan != nil {
		sample, err := sampleOf(a.plan.SampleKind, a.plan.SampleNumber, a.quantity)
		if err != nil {
			return 0, err
		}
		params.PlanID, params.PlanVersion, params.Sample = a.plan.PlanID, a.plan.Version, sample.String()
		meta["plan_id"], meta["plan_version"] = a.plan.PlanID, a.plan.Version
	}
	id, err := r.queries.AskForInspection(ctx, params)
	if err != nil {
		return 0, err
	}
	if err := s.recordTx(ctx, r.tx, by.UserID, AuditEntityInspection, "create", id, meta); err != nil {
		return 0, err
	}
	if a.hold {
		_, err = r.holdGoods(ctx, s, by, id, a, waitsForInspection)
	}
	return id, err
}

// cutName fits a name into its column, which counts letters.
func cutName(name string) string {
	if utf8.RuneCountInString(name) > 200 {
		return string([]rune(name)[:200])
	}
	return name
}

// holdGoods holds the goods of an inspection: so many in their warehouse, or the order that they are made on.
func (r *Repository) holdGoods(ctx context.Context, s *Service, by By, inspection int64, a asked, reason string) (int64, error) {
	hold := CreateQualityHoldRequest{CompanyID: by.CompanyID, ActorID: by.UserID, Reason: reason, ReferenceModule: HoldModuleInspection, ReferenceID: inspection}
	if a.operation != 0 {
		hold.ReferenceModule, hold.ReferenceID = HoldModuleWorkOrder, a.document
	} else {
		hold.ProductID, hold.WarehouseID, hold.Qty = &a.product, &a.warehouse, a.quantity.String()
		if a.lot != 0 {
			hold.LotID = &a.lot
		}
	}
	id, err := r.InsertQualityHold(ctx, hold)
	if err != nil {
		return 0, fmt.Errorf("qms: hold the goods of an inspection: %w", err)
	}
	if err := r.queries.InspectionHeldBy(ctx, sqlc.InspectionHeldByParams{HoldID: id, ID: inspection, CompanyID: by.CompanyID}); err != nil {
		return 0, err
	}
	return id, s.recordTx(ctx, r.tx, by.UserID, AuditEntityHold, "create", id, map[string]any{"company_id": by.CompanyID, "reference_module": hold.ReferenceModule, "reference_id": hold.ReferenceID, "inspection_id": inspection})
}

// on is the repository on the transaction of somebody else.
func (s *Service) on(tx pgx.Tx) *Repository {
	return &Repository{pool: s.repo.pool, queries: sqlc.New(tx), tx: tx}
}

// GoodsArrived asks for the inspections that plans want of goods which a document has just brought: one for each product
// and lot of the document. It is part of the transaction that brings them.
func (s *Service) GoodsArrived(ctx context.Context, tx pgx.Tx, arrivals []inventory.Arrival) error {
	if len(arrivals) == 0 {
		return nil
	}
	r, by := s.on(tx), By{CompanyID: arrivals[0].CompanyID, UserID: arrivals[0].ActorID}
	rule, err := r.queries.InspectionRule(ctx, by.CompanyID)
	if err != nil || rule == RuleOff {
		return err
	}
	occasion, module := OnReceipt, HoldModuleGRN
	if arrivals[0].Production {
		occasion, module = OnProduction, HoldModuleWorkOrder
	}
	products := make([]int64, len(arrivals))
	for i, a := range arrivals {
		products[i] = a.ProductID
	}
	plans, err := r.queries.PlansFor(ctx, sqlc.PlansForParams{CompanyID: by.CompanyID, Occasion: occasion, Products: products})
	if err != nil || len(plans) == 0 {
		return err
	}
	type goods struct {
		warehouse, product int64
		lot                string
	}
	quantities, order := map[goods]fx.Decimal{}, []goods{}
	for _, a := range arrivals {
		key := goods{a.WarehouseID, a.ProductID, a.Lot}
		if _, known := quantities[key]; !known {
			order = append(order, key)
		}
		quantities[key] = quantities[key].Add(fx.Exact(a.Qty)).Round(4)
	}
	for _, key := range order {
		i := slices.IndexFunc(plans, func(p sqlc.PlansForRow) bool { return p.ProductID == key.product })
		if i < 0 {
			continue
		}
		a := asked{name: arrivals[0].Document + " · " + plans[i].Sku + " — " + plans[i].Product, module: module, document: arrivals[0].DocumentID, plan: &plans[i], product: key.product, warehouse: key.warehouse, quantity: quantities[key], hold: rule == RuleHold}
		if key.lot != "" {
			a.name += " · " + key.lot
			if a.lot, err = r.queries.LotHere(ctx, sqlc.LotHereParams{ProductID: key.product, WarehouseID: key.warehouse, LotNumber: key.lot, CompanyID: by.CompanyID}); err != nil {
				return fmt.Errorf("qms: the lot of goods that arrived: %w", err)
			}
		}
		if _, err := r.ask(ctx, s, by, a); err != nil {
			return err
		}
	}
	return nil
}

// InspectionsOf lists the inspections of a receipt or a production order, for its page.
func (s *Service) InspectionsOf(ctx context.Context, companyID int64, production bool, documentID int64) ([]inventory.Inspected, error) {
	module := HoldModuleGRN
	if production {
		module = HoldModuleWorkOrder
	}
	rows, err := s.repo.queries.InspectionsOfDocument(ctx, sqlc.InspectionsOfDocumentParams{CompanyID: companyID, ReferenceModule: module, ReferenceID: documentID})
	if err != nil {
		return nil, err
	}
	found := make([]inventory.Inspected, len(rows))
	for i, row := range rows {
		found[i] = inventory.Inspected{ID: row.ID, Name: row.Name, Status: row.Status, Held: row.Held}
	}
	return found, nil
}

// StepDone is a step of a production order that somebody has just reported as finished.
type StepDone struct {
	By
	OrderID     int64
	Order       string // its number
	OperationID int64
	Step        int32
	Name        string
	ProductID   int64
}

// StepFinished asks for the inspection that a plan wants after a step, of the good pieces that none has let pass. If one
// is open, because the step was reported again, it is about more or fewer pieces now, and withdrawn if there are none.
func (s *Service) StepFinished(ctx context.Context, tx pgx.Tx, done StepDone) error {
	r := s.on(tx)
	text, err := r.queries.StepToInspect(ctx, sqlc.StepToInspectParams{ID: done.OperationID, CompanyID: done.CompanyID})
	if err != nil {
		return err
	}
	quantity, err := fx.ParseDecimal(text)
	if err != nil {
		return err
	}
	open, err := r.queries.OpenStepInspection(ctx, sqlc.OpenStepInspectionParams{CompanyID: done.CompanyID, OperationID: done.OperationID})
	switch {
	case err == nil && quantity.IsZero():
		return s.withdraw(ctx, r, done.By, open.ID, open.HoldID, noPieces)
	case err == nil:
		sample, err := sampleOf(open.SampleKind, open.SampleNumber, quantity)
		if err != nil {
			return err
		}
		return r.queries.MeasureStepInspection(ctx, sqlc.MeasureStepInspectionParams{ID: open.ID, CompanyID: done.CompanyID, Quantity: quantity.String(), Sample: sample.String(), ActorID: done.UserID})
	case !errors.Is(err, pgx.ErrNoRows) || quantity.IsZero():
		return noRowsIsNil(err)
	}
	rule, err := r.queries.InspectionRule(ctx, done.CompanyID)
	if err != nil || rule == RuleOff {
		return err
	}
	plans, err := r.queries.PlansFor(ctx, sqlc.PlansForParams{CompanyID: done.CompanyID, Occasion: OnProduction, Step: done.Step, Products: []int64{done.ProductID}})
	if err != nil || len(plans) == 0 {
		return err
	}
	_, err = r.ask(ctx, s, done.By, asked{name: fmt.Sprintf("%s · %d %s · %s — %s", done.Order, done.Step, done.Name, plans[0].Sku, plans[0].Product), module: HoldModuleWorkOrder, document: done.OrderID, plan: &plans[0],
		product: done.ProductID, operation: done.OperationID, quantity: quantity, hold: rule == RuleHold})
	return err
}

// StepTakenBack is told when a report on a step was taken back, after LockSteps. A step that is not finished any more has
// nothing to inspect until it is, and of another it is about fewer pieces.
func (s *Service) StepTakenBack(ctx context.Context, tx pgx.Tx, step StepDone, finished bool) error {
	if !finished {
		return s.StepFinished(ctx, tx, step)
	}
	r := s.on(tx)
	open, err := r.queries.OpenStepInspection(ctx, sqlc.OpenStepInspectionParams{CompanyID: step.CompanyID, OperationID: step.OperationID})
	if err != nil {
		return noRowsIsNil(err)
	}
	return s.withdraw(ctx, r, step.By, open.ID, open.HoldID, "Laporan langkahnya ditarik kembali / The report on its step was taken back")
}

// LockSteps keeps the inspections of the steps of an order as they are until the transaction ends, and says what stops the
// order besides those that nobody has made yet: a report can be taken back while they wait.
func (s *Service) LockSteps(ctx context.Context, tx pgx.Tx, companyID, orderID int64) (hold int64, reason string, err error) {
	q := sqlc.New(tx)
	if _, err := q.LockStepInspections(ctx, sqlc.LockStepInspectionsParams{CompanyID: companyID, OrderID: orderID}); err != nil {
		return 0, "", err
	}
	stopped, err := q.OrderStopped(ctx, sqlc.OrderStoppedParams{CompanyID: companyID, OrderID: orderID})
	return stopped.ID, stopped.Reason, noRowsIsNil(err)
}

// OrderEnded withdraws the inspections of steps of an order that nobody will go on with.
func (s *Service) OrderEnded(ctx context.Context, tx pgx.Tx, by By, orderID int64) error {
	r := s.on(tx)
	waiting, err := r.queries.LockStepInspections(ctx, sqlc.LockStepInspectionsParams{CompanyID: by.CompanyID, OrderID: orderID})
	if err != nil {
		return err
	}
	for _, i := range waiting {
		if err := s.withdraw(ctx, r, by, i.ID, i.HoldID, "Perintah produksinya ditutup / Its production order was closed"); err != nil {
			return err
		}
	}
	return nil
}

const noPieces = "Tidak ada barang baik di langkah ini / There are no good pieces on this step"

func least(a, b fx.Decimal) fx.Decimal {
	if a.Cmp(b) < 0 {
		return a
	}
	return b
}

func noRowsIsNil(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return err
}

// withdraw ends an inspection that nobody has made and that the caller has locked, with the hold that waited for it.
func (s *Service) withdraw(ctx context.Context, r *Repository, by By, id, hold int64, reason string) error {
	changed, err := r.queries.WithdrawInspection(ctx, sqlc.WithdrawInspectionParams{ID: id, CompanyID: by.CompanyID, ActorID: by.UserID, Reason: reason})
	if err != nil {
		return err
	}
	if changed == 0 {
		return ErrInspectionNotOpen
	}
	if err := s.recordTx(ctx, r.tx, by.UserID, AuditEntityInspection, "withdraw", id, map[string]any{"company_id": by.CompanyID, "reason": reason}); err != nil || hold == 0 {
		return err
	}
	return s.letGo(ctx, r, by, hold, id)
}

// letGo ends the hold of an inspection.
func (s *Service) letGo(ctx context.Context, r *Repository, by By, hold, inspection int64) error {
	if err := r.ReleaseQualityHold(ctx, hold, by.CompanyID, by.UserID); err != nil {
		return err
	}
	return s.recordTx(ctx, r.tx, by.UserID, AuditEntityHold, "release", hold, map[string]any{"company_id": by.CompanyID, "inspection_id": inspection})
}

// WithdrawInspection ends an inspection that nobody will make, for example of goods that were sold or sent back before
// anybody has looked at them. One that keeps goods on hold is made instead: otherwise they would leave without it.
func (s *Service) WithdrawInspection(ctx context.Context, by By, id int64, reason string) error {
	reason = strings.TrimSpace(strings.ReplaceAll(reason, " / ", "/")) // two languages are for our own reasons
	if reason == "" || utf8.RuneCountInString(reason) > 500 {
		return refuse("Tulis alasannya, paling banyak 500 huruf / Write the reason, at most 500 letters")
	}
	return pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		r := s.on(tx)
		insp, err := r.GetInspectionForUpdate(ctx, id, by.CompanyID)
		if err != nil {
			return err
		}
		if insp.Status != "PLANNED" && insp.Status != "IN_PROGRESS" {
			return refuse("Pemeriksaan ini sudah berakhir / This inspection has ended already")
		}
		goods, err := r.queries.GoodsOfInspection(ctx, sqlc.GoodsOfInspectionParams{ID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if goods.Held {
			return refuse("Barangnya ditahan untuk pemeriksaan ini; catat hasilnya / Its goods are on hold for this inspection; record the results")
		}
		waits, err := r.queries.SupplierWaitsForInspection(ctx, sqlc.SupplierWaitsForInspectionParams{InspectionID: id, CompanyID: by.CompanyID})
		if err != nil {
			return err
		}
		if waits {
			return refuse("Kiriman pemasok di produksi menunggu hasilnya; catat hasilnya / A delivery of a supplier to production waits for it; record the results")
		}
		// A hold on goods that a count did not find goes on waiting for them.
		return s.withdraw(ctx, r, by, id, 0, reason)
	})
}

// GoodsCounted implements inventory.HoldChecker: the holds on a quantity are on what is there, those of the oldest inspections
// first, and remember what is missing. Goods that a count finds are on hold again for the holds that miss them, wherever
// they turn up, until somebody lets them go.
func (s *Service) GoodsCounted(ctx context.Context, tx pgx.Tx, count inventory.Counted) error {
	r := s.on(tx)
	if err := r.queries.LockHoldsOfProduct(ctx, sqlc.LockHoldsOfProductParams{WarehouseID: count.WarehouseID, ProductID: count.ProductID}); err != nil {
		return err
	}
	parts, err := r.queries.PartsOnHold(ctx, sqlc.PartsOnHoldParams{ProductID: count.ProductID, WarehouseID: count.WarehouseID})
	if err != nil {
		return err
	}
	short := map[int64]fx.Decimal{} // by lot: how many more are on hold than there are
	for _, part := range parts {
		held, err := fx.ParseDecimal(part.Quantity)
		if err != nil {
			return err
		}
		if _, known := short[part.LotID]; !known {
			there, err := fx.ParseDecimal(part.There)
			if err != nil {
				return err
			}
			short[part.LotID] = fx.Decimal{}.Sub(there)
		}
		short[part.LotID] = short[part.LotID].Add(held)
	}
	var lost fx.Decimal
	for _, part := range parts {
		held, _ := fx.ParseDecimal(part.Quantity)
		missing := least(held, short[part.LotID])
		if missing.Cmp(fx.Decimal{}) <= 0 {
			continue
		}
		short[part.LotID], lost = short[part.LotID].Sub(missing), lost.Add(missing)
		by := By{CompanyID: part.CompanyID, UserID: count.ActorID}
		if err := s.changeHold(ctx, r, by, part.ID, part.Whole, fx.Decimal{}.Sub(missing)); err != nil {
			return err
		}
	}

	for _, lot := range slices.Sorted(maps.Keys(count.Found)) {
		found := fx.Exact(count.Found[lot]).Round(4)
		if count.Sorted {
			found = least(found, lost)
			lost = lost.Sub(found)
		}
		if err := s.putBack(ctx, r, count, lot, found); err != nil {
			return err
		}
	}
	if !count.Sorted {
		return nil
	}
	return s.follow(ctx, r, count)
}

// follow puts goods that have left a lot for another one, or were without one, on hold there as well, if the hold is on the
// whole lot or on all that a receipt or an order brought.
func (s *Service) follow(ctx context.Context, r *Repository, count inventory.Counted) error {
	rows, err := r.queries.WholeOnHold(ctx, sqlc.WholeOnHoldParams{WarehouseID: count.WarehouseID, ProductID: count.ProductID})
	if err != nil {
		return err
	}
	units := func(in map[string]float64, lot string) int64 { return int64(math.Round(in[lot] * 10000)) }
	for len(rows) > 0 {
		hold, many := rows[0], 1
		for many < len(rows) && rows[many].ID == hold.ID {
			many++
		}
		// What a hold means of each lot, before and now. Of goods without a lot nobody knows which are meant: those that are
		// not go first, as when they leave.
		var gone int64
		stays := map[string]int64{} // so many of those that came to a lot are meant there already
		for _, row := range rows[:many] {
			before, after := units(count.Before, row.Lot), units(count.After, row.Lot)
			if row.Units > 0 {
				before, after = min(before, row.Units), min(after, row.Units)
			}
			gone += max(before-after, 0)
			stays[row.Lot] = max(after-before, 0)
			if row.Units == 0 {
				stays[row.Lot] = math.MaxInt64
			}
		}
		rows = rows[many:]
		for _, lot := range slices.Sorted(maps.Keys(count.Found)) {
			came := min(gone, max(units(count.Found, lot)-stays[lot], 0))
			if came == 0 {
				continue
			}
			gone -= came
			id, err := r.queries.LotNamed(ctx, sqlc.LotNamedParams{ProductID: count.ProductID, WarehouseID: count.WarehouseID, Lot: lot})
			if err != nil {
				return err
			}
			more := fx.Exact(float64(came) / 10000).Round(4).String()
			known, err := r.queries.AddToPart(ctx, sqlc.AddToPartParams{Whole: hold.ID, CompanyID: hold.CompanyID, ProductID: count.ProductID, WarehouseID: count.WarehouseID, LotID: id, More: more})
			if err == nil && known == 0 {
				err = r.queries.FollowGoods(ctx, sqlc.FollowGoodsParams{Whole: hold.ID, CompanyID: hold.CompanyID, ProductID: count.ProductID, WarehouseID: count.WarehouseID, LotID: id, More: more})
			}
			if err != nil {
				return err
			}
			if err := s.recordTx(ctx, r.tx, count.ActorID, AuditEntityHold, "follow", hold.ID, map[string]any{"company_id": hold.CompanyID, "product_id": count.ProductID, "lot": lot, "more_on_hold": shortNumber(more)}); err != nil {
				return err
			}
		}
	}
	return nil
}

// putBack puts goods of a lot, or without one, on hold again for the holds that miss them.
func (s *Service) putBack(ctx context.Context, r *Repository, count inventory.Counted, lot string, found fx.Decimal) error {
	if found.Cmp(fx.Decimal{}) <= 0 {
		return nil
	}
	misses, err := r.queries.HoldsToPutBack(ctx, sqlc.HoldsToPutBackParams{ProductID: count.ProductID, WarehouseID: count.WarehouseID, Lot: lot})
	if err != nil {
		return err
	}
	for _, hold := range misses {
		missing, err := fx.ParseDecimal(hold.Missing)
		if err != nil {
			return err
		}
		back, by := least(found, missing), By{CompanyID: hold.CompanyID, UserID: count.ActorID}
		if back.IsZero() {
			break
		}
		found = found.Sub(back)
		part := hold.ID
		if !hold.Here { // in a part of the hold that is on where they are now
			part = 0
			already, err := r.queries.AlreadyOnHold(ctx, sqlc.AlreadyOnHoldParams{WarehouseID: count.WarehouseID, Lot: lot, Hold: hold.ID, CompanyID: hold.CompanyID})
			known := int64(1)
			if err == nil && !already {
				known, err = r.queries.AddToPart(ctx, sqlc.AddToPartParams{Whole: hold.ID, CompanyID: hold.CompanyID, ProductID: count.ProductID, WarehouseID: count.WarehouseID, LotID: hold.LotID, More: back.String()})
			}
			if err == nil && known == 0 {
				err = r.queries.AddPart(ctx, sqlc.AddPartParams{Whole: hold.ID, CompanyID: hold.CompanyID, WarehouseID: count.WarehouseID, LotID: hold.LotID, More: back.String()})
			}
			if err != nil {
				return err
			}
		}
		if err := s.changeHold(ctx, r, by, part, hold.ID, back); err != nil {
			return err
		}
	}
	return nil
}

// changeHold puts more goods on hold that were missing, or fewer if some are. part is the row that is on them, 0 if it knows
// already, and whole the hold that remembers.
func (s *Service) changeHold(ctx context.Context, r *Repository, by By, part, whole int64, more fx.Decimal) error {
	none, missing := fx.Decimal{}.String(), fx.Decimal{}.Sub(more).String()
	rows := []sqlc.ChangeHoldParams{{ID: whole, CompanyID: by.CompanyID, More: none, Missing: missing}}
	if part == whole {
		rows[0].More = more.String()
	} else if part != 0 {
		rows = append(rows, sqlc.ChangeHoldParams{ID: part, CompanyID: by.CompanyID, More: more.String(), Missing: none})
	}
	for _, row := range rows {
		if err := r.queries.ChangeHold(ctx, row); err != nil {
			return err
		}
	}
	return s.recordTx(ctx, r.tx, by.UserID, AuditEntityHold, "count", whole, map[string]any{"company_id": by.CompanyID, "more_on_hold": more.String()})
}

// StepsBeforeReceipt refuses goods of a production order while a step that has to be inspected is not reported as finished with
// as many good pieces as the order will have made (made): nobody would have been asked to inspect the others.
func (s *Service) StepsBeforeReceipt(ctx context.Context, tx pgx.Tx, companyID, orderID int64, made fx.Decimal) error {
	q := sqlc.New(tx)
	rule, err := q.InspectionRule(ctx, companyID)
	if err != nil || rule != RuleHold {
		return err
	}
	step, err := q.StepNotReported(ctx, sqlc.StepNotReportedParams{OrderID: orderID, CompanyID: companyID, Made: made.String()})
	if err != nil {
		return noRowsIsNil(err)
	}
	name := fmt.Sprintf("%d · %s", step.Sequence, strings.ReplaceAll(step.Name, " / ", "/"))
	if step.Finished {
		return refuse(fmt.Sprintf("Di langkah %s baru %s barang baik yang dilaporkan; lebih dari itu tidak diterima tanpa diperiksa / Only %s good pieces are reported on step %s; no more than those are received without an inspection", name, step.Good, step.Good, name))
	}
	return refuse("Langkah " + name + " harus dilaporkan selesai dan diperiksa dulu / Step " + name + " has to be reported as finished and inspected first")
}

// StockInspection is an inspection of goods that are in a warehouse.
type StockInspection struct {
	By
	Name, Description      string
	ProductID, WarehouseID int64
	Lot, Quantity          string
	InspectorID            int64
	At                     *time.Time
}

// InspectStock plans an inspection of goods in stock, by the plan that there is for them. They stay from now on if there
// is one and the company wants it; without a plan they stay when they have failed.
func (s *Service) InspectStock(ctx context.Context, in StockInspection) (int64, error) {
	in.Name, in.Description, in.Lot = strings.TrimSpace(in.Name), strings.TrimSpace(in.Description), strings.TrimSpace(in.Lot)
	if utf8.RuneCountInString(in.Description) > 1000 {
		return 0, refuse("Keterangannya terlalu panjang / The description is too long")
	}
	text, err := shared.ParseAmountText(in.Quantity)
	if err != nil {
		return 0, err
	}
	quantity, err := fx.ParseDecimal(text)
	if err != nil {
		return 0, err
	}
	if quantity = quantity.Round(4); quantity.Cmp(fx.Decimal{}) <= 0 {
		return 0, refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	var id int64
	err = pgx.BeginFunc(ctx, s.repo.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		r := s.on(tx)
		product := in.ProductID
		known, err := r.ProductVisibleToCompany(ctx, product, in.CompanyID)
		if err != nil {
			return err
		}
		if !known {
			return ErrProductNotFound
		}
		if known, err = r.WarehouseInCompany(ctx, in.WarehouseID, in.CompanyID); err != nil {
			return err
		} else if !known {
			return ErrWarehouseNotFound
		}
		a := asked{name: in.Name, description: in.Description, module: "INVENTORY", inspector: in.InspectorID, at: in.At, product: product, warehouse: in.WarehouseID, quantity: quantity}
		if in.Lot != "" {
			a.lot, err = r.queries.LotHere(ctx, sqlc.LotHereParams{ProductID: product, WarehouseID: in.WarehouseID, LotNumber: in.Lot, CompanyID: in.CompanyID})
			if errors.Is(err, pgx.ErrNoRows) {
				return inventory.ErrLotShort
			}
			if err != nil {
				return err
			}
		}
		// Two people who plan at once follow each other here.
		if _, err := r.queries.LockStockToInspect(ctx, sqlc.LockStockToInspectParams{ProductID: product, WarehouseID: in.WarehouseID, CompanyID: in.CompanyID}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		there, err := r.queries.StockToInspect(ctx, sqlc.StockToInspectParams{ProductID: product, WarehouseID: in.WarehouseID, LotID: a.lot, CompanyID: in.CompanyID})
		if errors.Is(err, pgx.ErrNoRows) {
			there, err = "0", nil
		}
		if err != nil {
			return err
		}
		if free, err := fx.ParseDecimal(there); err != nil {
			return err
		} else if quantity.Cmp(free) > 0 {
			most := shortNumber(there)
			return refuse(fmt.Sprintf("Di gudang itu hanya ada %s yang belum diperiksa / That warehouse has only %s that no other inspection is about", most, most))
		}
		plans, err := r.queries.PlansFor(ctx, sqlc.PlansForParams{CompanyID: in.CompanyID, Occasion: OnStock, Products: []int64{product}})
		if err != nil {
			return err
		}
		if len(plans) > 0 {
			rule, err := r.queries.InspectionRule(ctx, in.CompanyID)
			if err != nil {
				return err
			}
			a.plan, a.hold = &plans[0], rule == RuleHold
			if a.name == "" {
				a.name = strings.Trim(plans[0].Sku+" — "+plans[0].Product+" · "+in.Lot, " ·")
			}
		}
		if a.name == "" {
			return refuse("Beri pemeriksaan ini nama / Give this inspection a name")
		}
		id, err = r.ask(ctx, s, in.By, a)
		return err
	})
	return id, err
}

// shortNumber leaves out zeros that say nothing.
func shortNumber(text string) string {
	if strings.Contains(text, ".") {
		text = strings.TrimSuffix(strings.TrimRight(text, "0"), ".")
	}
	return text
}

// Answer is what somebody found for a criterion.
type Answer struct{ Value, Note string }

// AnswerInspection records the results of an inspection that follows a plan. Whether something conforms is not for the
// inspector to say: the limits of the plan do.
func (s *Service) AnswerInspection(ctx context.Context, by By, id int64, answers map[int64]Answer) (Inspection, error) {
	return s.recordResults(ctx, id, by.CompanyID, by.UserID, func(tx *Repository, insp Inspection) ([]InspectionResultInput, error) {
		if insp.PlanID == 0 {
			return nil, refuse("Pemeriksaan ini tidak punya rencana; tulis sendiri kriterianya / This inspection has no plan; write the criteria yourself")
		}
		criteria, err := tx.criteria(ctx, by.CompanyID, insp.PlanID, insp.PlanVersion)
		if err != nil {
			return nil, err
		}
		return judge(criteria, answers)
	})
}

// judge compares what was found with the criteria of a plan.
func judge(criteria []Criterion, answers map[int64]Answer) ([]InspectionResultInput, error) {
	var results []InspectionResultInput
	for _, c := range criteria {
		answer := answers[c.ID]
		value, name := strings.TrimSpace(answer.Value), strings.ReplaceAll(c.Name, " / ", "/")
		if value == "" {
			if c.Optional {
				continue
			}
			return nil, refuse(name + ": isi hasilnya / " + name + ": enter its result")
		}
		result := InspectionResultInput{CharacteristicName: c.Name, ExpectedValue: c.Expected(), ActualValue: value, Notes: strings.TrimSpace(answer.Note)}
		if utf8.RuneCountInString(value) > inspectionResultFieldMax || utf8.RuneCountInString(result.Notes) > 1000 {
			return nil, refuse(name + ": terlalu panjang / " + name + ": too long")
		}
		if c.Kind == ByQuestion {
			switch value {
			case "yes":
				result.ActualValue, result.IsConforming = "Ya / Yes", true
			case "no":
				result.ActualValue = "Tidak / No"
			default:
				return nil, refuse(name + ": jawab ya atau tidak / " + name + ": answer yes or no")
			}
			results = append(results, result)
			continue
		}
		// Of a sample of several pieces each has its value.
		result.IsConforming = true
		for _, one := range strings.Split(value, ";") {
			text, err := shared.ParseAmountText(one)
			if err != nil {
				return nil, refuse(name + ": tulis angka, beberapa dipisah titik koma, dengan titik untuk pecahan / " + name + ": write a number, several with semicolons between them, with a point for fractions")
			}
			within, err := c.holds(text)
			if err != nil {
				return nil, err
			}
			result.IsConforming = result.IsConforming && within
		}
		results = append(results, result)
	}
	return results, nil
}

func (c Criterion) holds(value string) (bool, error) {
	found, err := fx.ParseDecimal(value)
	if err != nil {
		return false, err
	}
	for i, text := range []string{c.Lower, c.Upper} {
		if text == "" {
			continue
		}
		limit, err := fx.ParseDecimal(text)
		if err != nil {
			return false, err
		}
		if i == 0 && found.Cmp(limit) < 0 || i == 1 && found.Cmp(limit) > 0 {
			return false, nil
		}
	}
	return true, nil
}

// goodsInspected lets the goods of an inspection go that has passed, or holds what is still there of them until somebody else
// lets it go, and what a count did not find when it turns up. It returns the hold, 0 when nothing is left to hold. The caller has the balance locked.
func (s *Service) goodsInspected(ctx context.Context, tx *Repository, insp Inspection, actorID int64, results []InspectionResultInput) (int64, error) {
	by := By{CompanyID: insp.CompanyID, UserID: actorID}
	if InspectionPassed(results) {
		if insp.HoldID == 0 {
			return 0, nil
		}
		return insp.HoldID, s.letGo(ctx, tx, by, insp.HoldID, insp.ID)
	}
	name := strings.ReplaceAll(FirstNonConforming(results), " / ", "/")
	reason := "Pemeriksaan gagal: " + name + " / The inspection failed: " + name
	if insp.HoldID != 0 { // a stock take has seen to it that it is on no more than there is
		changed, err := tx.queries.SayWhyHeld(ctx, sqlc.SayWhyHeldParams{Reason: reason, ID: insp.HoldID, CompanyID: insp.CompanyID})
		if err == nil && changed == 0 {
			err = ErrStatusChanged
		}
		return insp.HoldID, err
	}
	quantity, err := fx.ParseDecimal(insp.Quantity)
	if err != nil {
		return 0, err
	}
	a := asked{product: insp.ProductID, warehouse: insp.WarehouseID, lot: insp.LotID, operation: insp.OperationID, quantity: quantity}
	if insp.ReferenceID != nil {
		a.document = *insp.ReferenceID
	}
	if insp.WarehouseID != 0 {
		text, err := tx.queries.StockNotHeld(ctx, sqlc.StockNotHeldParams{ProductID: insp.ProductID, WarehouseID: insp.WarehouseID, LotID: insp.LotID, CompanyID: insp.CompanyID, Document: fmt.Sprintf("%s %d", insp.ReferenceModule, a.document)})
		if err != nil {
			return 0, err
		}
		left, err := fx.ParseDecimal(text)
		if err != nil {
			return 0, err
		}
		a.quantity = least(quantity, left)
		if text, err = tx.queries.CountedOffSince(ctx, sqlc.CountedOffSinceParams{ID: insp.ID, CompanyID: insp.CompanyID}); err != nil {
			return 0, err
		}
		counted, err := fx.ParseDecimal(text)
		if err != nil {
			return 0, err
		}
		missing := least(quantity.Sub(a.quantity), counted)
		if a.quantity.IsZero() && missing.IsZero() {
			return 0, nil
		}
		hold, err := tx.holdGoods(ctx, s, by, insp.ID, a, reason)
		if err == nil && !missing.IsZero() {
			err = tx.queries.ChangeHold(ctx, sqlc.ChangeHoldParams{ID: hold, CompanyID: insp.CompanyID, More: fx.Decimal{}.String(), Missing: missing.String()})
		}
		return hold, err
	}
	return tx.holdGoods(ctx, s, by, insp.ID, a, reason)
}

// GoodsOf says what an inspection is about, by names.
func (s *Service) GoodsOf(ctx context.Context, companyID, id int64) (sqlc.GoodsOfInspectionRow, error) {
	row, err := s.repo.queries.GoodsOfInspection(ctx, sqlc.GoodsOfInspectionParams{ID: id, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, ErrInspectionNotFound
	}
	return row, err
}

// CriteriaOf are those that an inspection keeps to: of the version of the plan that it was made by.
func (s *Service) CriteriaOf(ctx context.Context, insp Inspection) ([]Criterion, error) {
	if insp.PlanID == 0 {
		return nil, nil
	}
	return s.repo.criteria(ctx, insp.CompanyID, insp.PlanID, insp.PlanVersion)
}
