package freight

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Posting a charge for goods divides it over the lines of their receipts and transfers. Of each share the stock takes the
// part whose goods are still in the warehouse where they arrived: what came first leaves first, so goods that arrived
// later are the ones that are there. The rest, what was sold or moved on, is a cost. What the charge is worth waits in an
// account of its own for the bill of the carrier. An own trip was paid in other ways, so its charge takes the cost out of
// the account in which that is.

// Module names the journals of charges.
const Module = "LOGISTICS.FREIGHT"

// Accounts are those that a company has chosen for freight, 0 for each that it has not.
type Accounts struct {
	Accrued    int64 // freight that waits for its bill
	Difference int64 // shares of goods that are gone, and what a bill is more or less
	Expense    int64 // freight to customers
	Own        int64 // where the costs of own trips are
	Received   int64 // stock that arrives with a receipt
	Stock      int64 // stock that arrives with a transfer
}

// Line is a line of a journal: a debit, or a credit when the amount is below zero. The warehouse says in which branch.
type Line struct {
	AccountID, WarehouseID int64
	Amount                 fx.Decimal
}

// Entry is a journal of a charge. Each posting of it has a number, and can be undone once.
type Entry struct {
	CompanyID, ChargeID int64
	Number              string
	Posting             int
	Undo                bool
	ActorID             int64
	Lines               []Line
}

// SourceID identifies the journal.
func (e Entry) SourceID() uuid.UUID {
	key := fmt.Sprintf("FREIGHT:%d:%d", e.ChargeID, e.Posting)
	if e.Undo {
		key += ":UNDO"
	}
	return uuid.NewSHA1(uuid.Nil, []byte(key))
}

// Books posts what freight does to the ledger. *integration.Hooks does it.
type Books interface {
	FreightAccounts(ctx context.Context, tx pgx.Tx, companyID int64) (Accounts, error)
	MaterialInProgress(ctx context.Context, tx pgx.Tx, companyID, warehouseID, productID int64) (quantity fx.Decimal, account int64, err error)
	PostFreight(ctx context.Context, tx pgx.Tx, entry Entry) error
}

// Share is what goods take of a charge.
type Share struct {
	Kind, Document          string // RECEIPT or TRANSFER, and its number
	DocumentID, LineID      int64
	ProductID               int64
	SKU, Product            string
	WarehouseID             int64
	Warehouse               string
	Quantity, Weight, Value string // that arrived; the weight is empty when the product has none
	Amount, StillThere      string
	InStock                 string // of the amount
	onHand, later           string // of the product in the warehouse, and what of it came afterwards
}

// NotInStock is the rest of the amount.
func (s Share) NotInStock() string { return money(decimal(s.Amount).Sub(decimal(s.InStock))) }

// Goods without a line on a stock card never came to this stock, so nothing of them is there.
//
// Later goods are those that arrived after the ones of a line. What had left this warehouse and came back does not count.
const later = `COALESCE((SELECT SUM(k.qty_in) FROM inventory_cards k JOIN inventory_tx m ON m.id=k.tx_id LEFT JOIN inventory_tx r ON r.id=m.returns_tx_id WHERE k.warehouse_id=g.warehouse_id AND k.product_id=g.product_id AND k.id>g.arrived AND r.warehouse_id IS DISTINCT FROM g.warehouse_id),0)::text`

// receiptCard is the line of the stock card with which goods of a receipt arrived. Releases before 000161 named the movement
// after the number of the receipt, which may repeat, and the product; its reference does not repeat.
const receiptCard = `(SELECT MAX(k.id) FROM inventory_cards k JOIN inventory_tx m ON m.id=k.tx_id WHERE k.warehouse_id=g.warehouse_id AND k.product_id=l.product_id
	AND (k.tx_code='GRN-'||g.id||'-'||l.id OR k.tx_code='GRN-'||g.number||'-'||l.product_id AND m.ref_id=uuid_generate_v5(uuid_nil(),'GRN:'||g.id||':'||l.product_id)))`

// arrivedLines ends where sharesOf goes on.
const arrivedLines = `goods AS (
	SELECT 'RECEIPT' AS kind,g.id AS document_id,g.number,l.id AS line_id,g.warehouse_id,l.product_id,l.qty,COALESCE(l.value,l.qty*l.unit_cost)*COALESCE(g.fx_rate,1) AS value,
		` + receiptCard + ` AS arrived
	FROM c JOIN grns g ON g.status='POSTED' AND (g.po_id=c.po_id OR EXISTS (SELECT 1 FROM freight_charge_goods y WHERE y.charge_id=c.id AND y.grn_id=g.id)) JOIN grn_lines l ON l.grn_id=g.id
	UNION ALL SELECT 'TRANSFER',t.id,t.transfer_number,l.id,t.to_warehouse_id,l.product_id,l.quantity_received,l.quantity_received*COALESCE(l.unit_cost,0),
		(SELECT MAX(k.id) FROM inventory_cards k WHERE k.warehouse_id=t.to_warehouse_id AND k.product_id=l.product_id AND k.tx_code LIKE 'TO-'||l.id||'-IN-%')
	FROM c JOIN transfer_orders t ON t.company_id=c.company_id AND t.status='RECEIVED' AND (t.id=c.transfer_order_id OR EXISTS (SELECT 1 FROM freight_charge_goods y WHERE y.charge_id=c.id AND y.transfer_order_id=t.id) OR EXISTS (SELECT 1 FROM load_documents d WHERE d.load_id=c.load_id AND d.transfer_order_id=t.id AND d.active)) JOIN transfer_order_lines l ON l.transfer_order_id=t.id AND l.quantity_received>0`

const (
	sharesOf   = `) SELECT g.kind,g.number,g.document_id,g.line_id,g.product_id,p.sku,p.name,g.warehouse_id,w.name,TRIM_SCALE(g.qty)::text,COALESCE(TRIM_SCALE(g.qty*p.weight_kg)::text,''),ROUND(g.value,2)::text,`
	sharesFrom = `,
		CASE WHEN g.arrived IS NULL THEN '0' ELSE COALESCE((SELECT s.qty FROM inventory_balances s WHERE s.warehouse_id=g.warehouse_id AND s.product_id=g.product_id),0)::text END,` + later + `
	FROM goods g JOIN warehouses w ON w.id=g.warehouse_id JOIN branches b ON b.id=w.branch_id AND b.company_id=$1 JOIN products p ON p.id=g.product_id ORDER BY g.kind,g.document_id,g.line_id`
)

const (
	arrivedShares = `WITH c AS (SELECT c.id,c.company_id,COALESCE(c.po_id,x.po_id) AS po_id,x.transfer_order_id,c.load_id FROM freight_charges c LEFT JOIN shipments x ON x.id=c.shipment_id AND x.company_id=c.company_id WHERE c.company_id=$1 AND c.id=$2), ` +
		arrivedLines + sharesOf + `'0','0','0'` + sharesFrom
	postedShares = `WITH goods AS (SELECT CASE WHEN a.grn_line_id IS NULL THEN 'TRANSFER' ELSE 'RECEIPT' END AS kind,COALESCE(g.id,t.id) AS document_id,COALESCE(g.number,t.transfer_number) AS number,COALESCE(a.grn_line_id,a.transfer_line_id) AS line_id,a.warehouse_id,a.product_id,a.quantity AS qty,
			COALESCE(COALESCE(l.value,l.qty*l.unit_cost)*COALESCE(g.fx_rate,1),tl.quantity_received*tl.unit_cost,0) AS value,a.amount,a.still_there,a.in_stock,NULL::bigint AS arrived
		FROM freight_allocations a LEFT JOIN grn_lines l ON l.id=a.grn_line_id LEFT JOIN grns g ON g.id=l.grn_id LEFT JOIN transfer_order_lines tl ON tl.id=a.transfer_line_id LEFT JOIN transfer_orders t ON t.id=tl.transfer_order_id WHERE a.company_id=$1 AND a.charge_id=$2` +
		sharesOf + `g.amount::text,TRIM_SCALE(g.still_there)::text,g.in_stock::text` + sharesFrom
)

func readShares(ctx context.Context, db querier, statement string, company, charge int64) ([]Share, error) {
	rows, err := db.Query(ctx, statement, company, charge)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (s Share, err error) {
		err = row.Scan(&s.Kind, &s.Document, &s.DocumentID, &s.LineID, &s.ProductID, &s.SKU, &s.Product, &s.WarehouseID, &s.Warehouse, &s.Quantity, &s.Weight, &s.Value, &s.Amount, &s.StillThere, &s.InStock, &s.onHand, &s.later)
		return s, err
	})
}

// left is how much of the goods of a line is still where it arrived.
func (s Share) left() fx.Decimal {
	there, zero := decimal(s.onHand).Sub(decimal(s.later)), fx.Decimal{}
	if there.Cmp(zero) <= 0 {
		return zero
	}
	if quantity := decimal(s.Quantity); there.Cmp(quantity) > 0 {
		return quantity
	}
	return there
}

// down rounds an amount above zero down to cents.
func down(amount fx.Decimal) fx.Decimal {
	rounded := amount.Round(2)
	if rounded.Cmp(amount) > 0 {
		rounded = rounded.Sub(fx.MustDecimal("0.01"))
	}
	return rounded
}

// divide gives every measure its part of an amount in cents. The last one takes what rounding leaves, so nothing is lost
// and nobody gets less than nothing. It returns nil when there is nothing to divide by.
func divide(amount fx.Decimal, measures []fx.Decimal) []fx.Decimal {
	var total fx.Decimal
	last := -1
	for i, m := range measures {
		if m.Cmp(fx.Decimal{}) > 0 {
			total, last = total.Add(m), i
		}
	}
	if last < 0 {
		return nil
	}
	parts, rest := make([]fx.Decimal, len(measures)), amount
	for i, m := range measures[:last] {
		if m.Cmp(fx.Decimal{}) > 0 {
			parts[i] = down(amount.Mul(m).Div(total))
			rest = rest.Sub(parts[i])
		}
	}
	parts[last] = rest
	return parts
}

// plan divides an amount over goods, and says how much of each share is for goods that are still there.
func plan(shares []Share, basis string, amount fx.Decimal) error {
	if len(shares) == 0 {
		return wrong("Barangnya belum tiba", "The goods have not arrived yet")
	}
	measures := make([]fx.Decimal, len(shares))
	for i, s := range shares {
		switch basis {
		case ByWeight:
			if s.Weight == "" {
				return wrong("Tulis berat "+s.Product+" pada data produk, atau bagi menurut jumlah atau nilai", "Enter the weight of "+s.Product+" on the page of the product, or divide by quantity or value")
			}
			measures[i] = decimal(s.Weight)
		case ByQuantity:
			measures[i] = decimal(s.Quantity)
		default:
			measures[i] = decimal(s.Value)
		}
	}
	parts := divide(amount, measures)
	if parts == nil {
		return wrong("Barang ini tidak bernilai; bagi menurut jumlah atau berat", "These goods are worth nothing; divide by quantity or weight")
	}
	for i := range shares {
		left, quantity := shares[i].left(), decimal(shares[i].Quantity)
		inStock := parts[i]
		if left.Cmp(quantity) < 0 {
			inStock = down(parts[i].Mul(left).Div(quantity))
		}
		shares[i].Amount, shares[i].StillThere, shares[i].InStock = parts[i].String(), left.String(), inStock.String()
	}
	return nil
}

// Shares are those of a posted charge, or what posting it now would do.
func (s *Charges) Shares(ctx context.Context, c Charge, company int64) ([]Share, error) {
	if c.Is(FreightChargeStatusPosted) {
		return readShares(ctx, s.pool, postedShares, company, c.ID)
	}
	if c.Purpose != ForGoods {
		return nil, nil
	}
	shares, err := readShares(ctx, s.pool, arrivedShares, company, c.ID)
	if err != nil {
		return nil, err
	}
	base, _, err := s.worth(ctx, company, c)
	if err != nil {
		return shares, err
	}
	return shares, plan(shares, c.Basis, base)
}

// worth is a charge in the currency of the company at the rate of today.
func (s *Charges) worth(ctx context.Context, company int64, c Charge) (amount, rate fx.Decimal, err error) {
	base, err := s.baseCurrency(ctx, s.pool, company)
	if err != nil {
		return amount, rate, err
	}
	if strings.EqualFold(base, c.Currency) {
		return decimal(c.Amount), fx.MustDecimal("1"), nil
	}
	quote, err := s.rates.Resolve(ctx, base, c.Currency, shared.BusinessToday())
	if err != nil {
		return amount, rate, err
	}
	amount, err = fx.CalculateBaseAmount(decimal(c.Amount), quote.Rate)
	return amount.Round(2), quote.Rate, err
}

// Missing names the accounts that a company has to choose before it can post a charge, in Indonesian and in English.
func (a Accounts) Missing(c Charge) (indonesian, english []string) {
	need := func(account int64, in, en string) {
		if account == 0 {
			indonesian, english = append(indonesian, in), append(english, en)
		}
	}
	if c.Own() {
		need(a.Own, "biaya perjalanan sendiri", "costs of own trips")
	} else {
		need(a.Accrued, "biaya pengiriman belum ditagih", "freight not billed yet")
	}
	if c.Purpose == AsExpense {
		need(a.Expense, "biaya pengiriman ke pelanggan", "freight to customers")
	} else {
		need(a.Difference, "selisih biaya pengiriman", "difference of freight")
	}
	return indonesian, english
}

// Ready says why a charge cannot be posted now, or nil.
func (s *Charges) Ready(ctx context.Context, company int64, c Charge) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		_, err := s.ready(ctx, tx, company, c)
		return err
	})
}

func (s *Charges) ready(ctx context.Context, tx pgx.Tx, company int64, c Charge) (Accounts, error) {
	accounts, err := s.books.FreightAccounts(ctx, tx, company)
	if err != nil {
		return accounts, err
	}
	if in, en := accounts.Missing(c); len(in) > 0 {
		return accounts, wrong("Biaya pengiriman tidak dibukukan sebelum akunnya dipilih pada pemetaan akun: "+strings.Join(in, ", "), "Freight is not posted before its accounts are chosen in the account mapping: "+strings.Join(en, ", "))
	}
	if !c.Own() && c.CarrierID == 0 {
		return accounts, wrong("Pilih dahulu ekspedisi yang akan menagihnya", "Choose the carrier that will send the bill first")
	}
	return accounts, nil
}

// Post puts a charge into the ledger, and its shares into the stock. The journal and the stock change together or not at
// all, and once: a page that is out of date is refused.
func (s *Charges) Post(ctx context.Context, by Actor, id int64, seen string) error {
	before, err := s.Get(ctx, by.CompanyID, id)
	if err != nil {
		return err
	}
	base, rate, err := s.worth(ctx, by.CompanyID, before)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := s.held(ctx, tx, by.CompanyID, id, seen, FreightChargeStatusCalculated)
		if err != nil {
			return err
		}
		if c.Version != before.Version { // the rate is that of another currency
			return errMovedOn
		}
		if base.Cmp(fx.Decimal{}) <= 0 {
			return wrong("Biaya ini bernilai nol", "This charge is worth nothing")
		}
		accounts, err := s.ready(ctx, tx, by.CompanyID, c)
		if err != nil {
			return err
		}
		credit, cost := accounts.Accrued, accounts.Difference
		if c.Own() {
			credit = accounts.Own
		}
		entry := Entry{CompanyID: by.CompanyID, ChargeID: id, Number: c.Number, Posting: c.Postings + 1, ActorID: by.UserID}
		var place *int64
		if c.Purpose == AsExpense {
			cost = accounts.Expense
			if err := tx.QueryRow(ctx, `SELECT COALESCE(x.origin_warehouse_id,l.origin_warehouse_id) FROM freight_charges c LEFT JOIN shipments x ON x.id=c.shipment_id LEFT JOIN loads l ON l.id=c.load_id WHERE c.company_id=$1 AND c.id=$2`, by.CompanyID, id).Scan(&place); err != nil {
				return err
			}
			var at int64
			if place != nil {
				at = *place
			}
			entry.Lines = []Line{{cost, at, base}, {credit, at, fx.Decimal{}.Sub(base)}}
		} else if entry.Lines, err = s.capitalize(ctx, tx, by, c, entry.Posting, base, accounts, credit); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE freight_charges SET status='POSTED',postings=$3,posted_on=$4,posted_by=$5,base_amount=$6::text::numeric,fx_rate=$7::text::numeric,credit_account_id=$8,cost_account_id=$9,warehouse_id=$10,updated_at=clock_timestamp() WHERE company_id=$1 AND id=$2`,
			by.CompanyID, id, entry.Posting, shared.BusinessToday(), by.UserID, base.String(), rate.String(), credit, cost, place); err != nil {
			return err
		}
		if err := s.record(ctx, tx, by, "freight.posted", id, map[string]any{"about": money(base)}); err != nil {
			return err
		}
		return s.books.PostFreight(ctx, tx, entry)
	})
}

// spot is the stock of a product in a warehouse. Receipts and transfers are apart, because their accounts can be.
type spot struct {
	kind               string
	warehouse, product int64
}

func (s *Charges) lock(ctx context.Context, tx pgx.Tx, shares []Share) error {
	keys := make([]inventory.StockKey, len(shares))
	for i, share := range shares {
		keys[i] = inventory.StockKey{WarehouseID: share.WarehouseID, ProductID: share.ProductID}
	}
	return s.stock.LockStockTx(ctx, tx, keys)
}

// bySpot groups shares, keeping their order.
func bySpot(shares []Share) (order []spot, groups map[spot][]int) {
	groups = map[spot][]int{}
	for i, share := range shares {
		at := spot{share.Kind, share.WarehouseID, share.ProductID}
		if groups[at] == nil {
			order = append(order, at)
		}
		groups[at] = append(groups[at], i)
	}
	return order, groups
}

func stockCode(charge int64, posting int, at spot, undo bool) string {
	code := fmt.Sprintf("FRT-%d-%d-%c%d-%d", charge, posting, at.kind[0], at.warehouse, at.product)
	if undo {
		code += "-UNDO"
	}
	return code
}

func reference(charge int64) string {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "FREIGHT:%d", charge)).String()
}

// capitalize divides a charge over its goods, raises what the stock is worth, and returns the lines for the ledger.
func (s *Charges) capitalize(ctx context.Context, tx pgx.Tx, by Actor, c Charge, posting int, base fx.Decimal, accounts Accounts, credit int64) ([]Line, error) {
	shares, err := readShares(ctx, tx, arrivedShares, by.CompanyID, c.ID)
	if err != nil {
		return nil, err
	}
	if err := s.lock(ctx, tx, shares); err != nil {
		return nil, err
	}
	// Once more: the stock stays as it is from here on. What has arrived since the first look has not been locked.
	keys := len(shares)
	if shares, err = readShares(ctx, tx, arrivedShares, by.CompanyID, c.ID); err != nil {
		return nil, err
	}
	if len(shares) != keys {
		return nil, errMovedOn
	}
	if err := plan(shares, c.Basis, base); err != nil {
		return nil, err
	}
	books := newSums()
	order, groups := bySpot(shares)
	for _, at := range order {
		var value fx.Decimal
		last := -1
		for _, i := range groups[at] {
			if value = value.Add(decimal(shares[i].InStock)); decimal(shares[i].StillThere).Cmp(fx.Decimal{}) > 0 {
				last = i
			}
		}
		done, err := s.stock.RevalueTx(ctx, tx, inventory.RevaluationInput{Code: stockCode(c.ID, posting, at, false), WarehouseID: at.warehouse, ProductID: at.product, Value: value, Note: "Freight " + c.Number, RefModule: "FREIGHT", RefID: reference(c.ID), ActorID: by.UserID})
		if err != nil {
			return nil, err
		}
		if last >= 0 { // the average is rounded, so the stock may take a little more or less
			shares[last].InStock = decimal(shares[last].InStock).Add(done.Changed.Sub(value)).String()
		}
		for _, i := range groups[at] {
			share := shares[i]
			stock, column := accounts.Received, `grn_line_id`
			if share.Kind == "TRANSFER" {
				stock, column = accounts.Stock, `transfer_line_id`
			}
			if stock == 0 {
				return nil, wrong("Pilih akun persediaan pada pemetaan akun", "Choose the account of the stock in the account mapping")
			}
			statement := `INSERT INTO freight_allocations(company_id,charge_id,grn_line_id,warehouse_id,product_id,quantity,amount,still_there,in_stock,stock_qty,cost_added,stock_account_id) VALUES($1,$2,$3,$4,$5,$6::text::numeric,$7::text::numeric,$8::text::numeric,$9::text::numeric,$10::text::numeric,$11::text::numeric,$12)`
			if column == `transfer_line_id` {
				statement = `INSERT INTO freight_allocations(company_id,charge_id,transfer_line_id,warehouse_id,product_id,quantity,amount,still_there,in_stock,stock_qty,cost_added,stock_account_id) VALUES($1,$2,$3,$4,$5,$6::text::numeric,$7::text::numeric,$8::text::numeric,$9::text::numeric,$10::text::numeric,$11::text::numeric,$12)`
			}
			if _, err := tx.Exec(ctx, statement, by.CompanyID, c.ID, share.LineID, share.WarehouseID, share.ProductID, share.Quantity, share.Amount, share.StillThere, share.InStock, done.Quantity.String(), done.CostAdded.String(), stock); err != nil {
				return nil, err
			}
			books.add(stock, at.warehouse, decimal(share.InStock))
			books.add(accounts.Difference, at.warehouse, decimal(share.NotInStock()))
			books.add(credit, at.warehouse, fx.Decimal{}.Sub(decimal(share.Amount)))
		}
		if last >= 0 {
			account := accounts.Received
			if at.kind == "TRANSFER" {
				account = accounts.Stock
			}
			if err := s.inProgress(ctx, tx, books, by.CompanyID, at, account, done); err != nil {
				return nil, err
			}
		}
	}
	return books.lines(), nil
}

// sums adds up the lines of a journal by account and warehouse.
type sums struct {
	order []Line
	at    map[[2]int64]int
}

func newSums() *sums { return &sums{at: map[[2]int64]int{}} }

func (s *sums) add(account, warehouse int64, amount fx.Decimal) {
	key := [2]int64{account, warehouse}
	i, known := s.at[key]
	if !known {
		i = len(s.order)
		s.at[key], s.order = i, append(s.order, Line{AccountID: account, WarehouseID: warehouse})
	}
	s.order[i].Amount = s.order[i].Amount.Add(amount)
}

// lines are those with an amount, debits first.
func (s *sums) lines() (lines []Line) {
	for _, debit := range []bool{true, false} {
		for _, line := range s.order {
			if !line.Amount.IsZero() && (line.Amount.Cmp(fx.Decimal{}) > 0) == debit {
				lines = append(lines, line)
			}
		}
	}
	return lines
}

// Undo takes a posted charge back in full, as long as no supplier invoice names it. The stock costs what it would have cost
// without the charge; the rest comes out of the account of costs.
func (s *Charges) Undo(ctx context.Context, by Actor, id int64, seen, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 1000 {
		return wrong("Tuliskan alasannya", "Give a reason")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := s.held(ctx, tx, by.CompanyID, id, seen, FreightChargeStatusPosted)
		if err != nil {
			return err
		}
		if c.InvoiceID != 0 {
			return wrong("Faktur "+c.Invoice+" memuat biaya ini; batalkan faktur itu dahulu", "Invoice "+c.Invoice+" is for this charge; void that invoice first")
		}
		entry := Entry{CompanyID: by.CompanyID, ChargeID: id, Number: c.Number, Posting: c.Postings, Undo: true, ActorID: by.UserID}
		if c.Purpose == AsExpense {
			base := decimal(c.Base)
			entry.Lines = []Line{{c.CreditAccount, c.WarehouseID, base}, {c.CostAccount, c.WarehouseID, fx.Decimal{}.Sub(base)}}
		} else if entry.Lines, err = s.release(ctx, tx, by, c); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM freight_allocations WHERE company_id=$1 AND charge_id=$2`, by.CompanyID, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE freight_charges SET status='CALCULATED',posted_on=NULL,posted_by=NULL,base_amount=NULL,fx_rate=NULL,credit_account_id=NULL,cost_account_id=NULL,warehouse_id=NULL,updated_at=clock_timestamp() WHERE company_id=$1 AND id=$2`, by.CompanyID, id); err != nil {
			return err
		}
		if err := s.record(ctx, tx, by, "freight.undone", id, map[string]any{"about": reason}); err != nil {
			return err
		}
		return s.books.PostFreight(ctx, tx, entry)
	})
}

// release takes a charge out of the stock again and returns the lines for the ledger. Posting it raised the average cost, so
// what is left of it is found by following that, wherever the goods are now; what has left with goods that were sold is in
// the costs by now, and comes out of those.
func (s *Charges) release(ctx context.Context, tx pgx.Tx, by Actor, c Charge) ([]Line, error) {
	shares, err := readShares(ctx, tx, postedShares, by.CompanyID, c.ID)
	if err != nil {
		return nil, err
	}
	left, err := s.leftInStock(ctx, tx, by.CompanyID, c)
	if err != nil {
		return nil, err
	}
	locked, held := slices.Clone(shares), map[spot]bool{}
	for at := range left {
		locked, held[at] = append(locked, Share{WarehouseID: at.warehouse, ProductID: at.product}), true
	}
	if err := s.lock(ctx, tx, locked); err != nil {
		return nil, err
	}
	// Once more, because the stock stays as it is from here on.
	if left, err = s.leftInStock(ctx, tx, by.CompanyID, c); err != nil {
		return nil, err
	}
	accounts, err := s.books.FreightAccounts(ctx, tx, by.CompanyID)
	if err != nil {
		return nil, err
	}
	raised, err := stockAccounts(ctx, tx, by.CompanyID, c.ID)
	if err != nil {
		return nil, err
	}
	books := newSums()
	for _, share := range shares {
		books.add(c.CreditAccount, share.WarehouseID, decimal(share.Amount))
		books.add(c.CostAccount, share.WarehouseID, fx.Decimal{}.Sub(decimal(share.Amount)))
	}
	for _, at := range slices.SortedFunc(maps.Keys(left), func(a, b spot) int {
		return cmp.Or(cmp.Compare(a.warehouse, b.warehouse), cmp.Compare(a.product, b.product), strings.Compare(a.kind, b.kind))
	}) {
		if !held[at] {
			return nil, errMovedOn
		}
		done, err := s.stock.RevalueTx(ctx, tx, inventory.RevaluationInput{Code: stockCode(c.ID, c.Postings, at, true), WarehouseID: at.warehouse, ProductID: at.product, Value: fx.Decimal{}.Sub(left[at]), Note: "Freight undone " + c.Number, RefModule: "FREIGHT", RefID: reference(c.ID), ActorID: by.UserID})
		if err != nil {
			return nil, err
		}
		// Goods that were moved to another warehouse arrived there in the account of transfers.
		account := cmp.Or(raised[at], accounts.Stock, accounts.Received)
		if account == 0 {
			return nil, wrong("Pilih akun persediaan pada pemetaan akun", "Choose the account of the stock in the account mapping")
		}
		books.add(account, at.warehouse, done.Changed)
		books.add(c.CostAccount, at.warehouse, fx.Decimal{}.Sub(done.Changed))
		if err := s.inProgress(ctx, tx, books, by.CompanyID, at, account, done); err != nil {
			return nil, err
		}
	}
	return books.lines(), nil
}

// inProgress moves the part of a change that belongs to material which production orders hold there. They took it at the
// average cost of that warehouse, and its value is in the account of work in progress.
func (s *Charges) inProgress(ctx context.Context, tx pgx.Tx, books *sums, company int64, at spot, account int64, done inventory.Revaluation) error {
	held, progress, err := s.books.MaterialInProgress(ctx, tx, company, at.warehouse, at.product)
	if err != nil || progress == 0 || done.Changed.IsZero() {
		return err
	}
	part := done.Changed
	if held.Cmp(done.Quantity) < 0 {
		part = part.Mul(held).Div(done.Quantity).Round(2)
	}
	books.add(progress, at.warehouse, part)
	books.add(account, at.warehouse, fx.Decimal{}.Sub(part))
	return nil
}

// leftInStock is what is left of a posted charge, by the stock in which it is.
func (s *Charges) leftInStock(ctx context.Context, tx pgx.Tx, company int64, c Charge) (map[spot]fx.Decimal, error) {
	raises, err := many[struct {
		Kind                   string
		WarehouseID, ProductID int64
		Value                  string
	}](ctx, tx, `SELECT DISTINCT CASE WHEN grn_line_id IS NULL THEN 'TRANSFER' ELSE 'RECEIPT' END,warehouse_id,product_id,(stock_qty*cost_added)::text FROM freight_allocations WHERE company_id=$1 AND charge_id=$2 AND cost_added<>0`, company, c.ID)
	if err != nil {
		return nil, err
	}
	left := map[spot]fx.Decimal{}
	for _, r := range raises {
		at := spot{r.Kind, r.WarehouseID, r.ProductID}
		found, err := s.stock.LeftOfTx(ctx, tx, company, inventory.RevaluationInput{Code: stockCode(c.ID, c.Postings, at, false), WarehouseID: r.WarehouseID, ProductID: r.ProductID, Value: decimal(r.Value)})
		if err != nil {
			return nil, err
		}
		for warehouse, value := range found {
			at.warehouse = warehouse
			left[at] = left[at].Add(value)
		}
	}
	return left, nil
}

// stockAccounts are those that took the shares of a posted charge.
func stockAccounts(ctx context.Context, tx pgx.Tx, company, charge int64) (map[spot]int64, error) {
	taken, err := many[struct {
		Kind                              string
		WarehouseID, ProductID, AccountID int64
	}](ctx, tx, `SELECT DISTINCT CASE WHEN grn_line_id IS NULL THEN 'TRANSFER' ELSE 'RECEIPT' END,warehouse_id,product_id,stock_account_id FROM freight_allocations WHERE company_id=$1 AND charge_id=$2`, company, charge)
	accounts := map[spot]int64{}
	for _, t := range taken {
		accounts[spot{t.Kind, t.WarehouseID, t.ProductID}] = t.AccountID
	}
	return accounts, err
}

// Arrived posts the charges of an order that waited for its goods, once all of them are there. What cannot be posted waits
// on, and its page says why: a receipt does not fail because of its freight.
func (s *Charges) Arrived(ctx context.Context, by Actor, receipt int64) {
	waiting, err := many[struct{ ID int64 }](ctx, s.pool, `SELECT c.id FROM grns g JOIN pos o ON o.id=g.po_id AND o.company_id=$1 JOIN freight_charges c ON c.company_id=o.company_id AND c.status='CALCULATED' AND c.purpose='GOODS' LEFT JOIN shipments x ON x.id=c.shipment_id
		WHERE g.id=$2 AND g.status='POSTED' AND COALESCE(c.po_id,x.po_id)=o.id AND NOT EXISTS (SELECT 1 FROM po_matching_facts f WHERE f.po_id=o.id AND f.received_qty<f.ordered_qty) ORDER BY c.id`, by.CompanyID, receipt)
	if err != nil {
		s.logger.ErrorContext(ctx, "freight that waits for goods", slog.Int64("receipt", receipt), slog.Any("error", err))
		return
	}
	for _, charge := range waiting {
		if err := s.Post(ctx, by, charge.ID, ""); err != nil {
			s.logger.WarnContext(ctx, "freight waits on", slog.Int64("charge", charge.ID), slog.Any("error", err))
		}
	}
}
