package freight

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// A charge is what it costs to bring goods: the bill of a carrier, the price of a rate card, or what a trip of the company
// has cost. Somebody prepares it and says what it is for. Posting divides it over the goods once they are there, see
// posting.go. The bill of the carrier becomes a supplier invoice for one or several charges, which clears the account in
// which they wait; until then they are open.

// Where the amount of a charge comes from, what it is, and by what it is divided.
const (
	SourceBill     = "BILL"
	SourceRateCard = "RATE_CARD"
	SourceTrip     = "TRIP"

	ForGoods   = "GOODS"
	AsExpense  = "EXPENSE"
	ByWeight   = "WEIGHT"
	ByQuantity = "QUANTITY"
	ByValue    = "VALUE"
)

// What a form can choose from.
var (
	Sources  = []string{SourceBill, SourceRateCard, SourceTrip}
	Purposes = []string{ForGoods, AsExpense}
	Bases    = []string{ByValue, ByQuantity, ByWeight}
)

// ErrChargeNotFound is about a charge that the company does not have.
var ErrChargeNotFound = errors.New("freight: charge not found")

var errMovedOn = shared.NewValidationError("", "Biaya ini sudah berubah; lihat keadaannya sekarang / This charge has moved on; see how it is now")

func init() {
	shared.RegisterUserSafeMessage(ErrChargeNotFound, "Biaya pengiriman ini tidak ditemukan / There is no such freight charge")
}

func wrong(indonesian, english string) error {
	return shared.NewValidationError("", indonesian+" / "+english)
}

// Stock changes what goods in a warehouse are worth. *inventory.Service does it.
type Stock interface {
	LockStockTx(ctx context.Context, tx pgx.Tx, keys []inventory.StockKey) error
	RevalueTx(ctx context.Context, tx pgx.Tx, in inventory.RevaluationInput) (inventory.Revaluation, error)
	LeftOfTx(ctx context.Context, tx pgx.Tx, companyID int64, in inventory.RevaluationInput) (map[int64]fx.Decimal, error)
}

// Rates knows what a currency is worth. *fx.Resolver does it.
type Rates interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

// Charges is the service.
type Charges struct {
	logger *slog.Logger
	pool   *pgxpool.Pool
	stock  Stock
	books  Books
	rates  Rates
	prices RateCalculator
}

// NewCharges returns the service.
func NewCharges(logger *slog.Logger, pool *pgxpool.Pool, stock Stock, books Books, rates Rates, cards Repository) *Charges {
	return &Charges{logger: logger, pool: pool, stock: stock, books: books, rates: rates, prices: NewRateCalculator(cards)}
}

// Actor is who does something, and in which company.
type Actor struct{ UserID, CompanyID int64 }

// Charge is a freight charge.
type Charge struct {
	ID                             int64
	Number, Status                 string
	Source, Purpose, Basis         string
	CarrierID                      int64
	Carrier                        string
	SupplierID                     int64
	Supplier                       string
	RateCardID, TripID             int64
	Trip                           string
	OrderID                        int64 // whose goods it brings, also through its shipment
	Order                          string
	ShipmentID                     int64
	Shipment                       string
	LoadID                         int64
	Load                           string
	Goods                          string // the numbers of what it is for
	From, To                       string
	Amount, Currency, TaxPct       string
	Document                       string // the number of the bill
	DocumentDate                   *time.Time
	Weight, Volume                 string
	Notes, Reason, Creator         string
	CreatedAt                      time.Time
	Postings                       int
	PostedOn                       *time.Time
	Poster                         string
	Base, Rate                     string // in the currency of the company, once it is posted
	InStock                        string // of that: what the stock is worth more, on that day
	CreditAccount, CostAccount     int64
	WarehouseID                    int64
	InvoiceID                      int64 // the supplier invoice that bills it
	Invoice, InvoiceStatus, Billed string
	Version                        string // changes with the charge; a page sends the one that it showed
}

// Is reports whether the charge has one of the statuses.
func (c Charge) Is(statuses ...FreightChargeStatus) bool {
	return slices.Contains(statuses, FreightChargeStatus(c.Status))
}

// Own reports whether vehicles of the company carried it: nobody sends a bill for that.
func (c Charge) Own() bool { return c.Source == SourceTrip }

// Stage says how far the charge has come, its bill and the payment of it included.
func (c Charge) Stage() string {
	switch {
	case !c.Is(FreightChargeStatusPosted):
		return c.Status
	case c.Own():
		return "SETTLED"
	case c.InvoiceID == 0:
		return "ACCRUED"
	case c.InvoiceStatus == "DRAFT":
		return "BILLED"
	case c.InvoiceStatus == "PAID":
		return "PAID"
	}
	return "INVOICED"
}

// NotInStock is the part of a posted charge that is in the account of costs.
func (c Charge) NotInStock() string { return money(decimal(c.Base).Sub(decimal(c.InStock))) }

// Difference is what the bill is more than the charge that was posted, or less.
func (c Charge) Difference() string {
	if c.InvoiceID == 0 {
		return ""
	}
	return money(decimal(c.Billed).Sub(decimal(c.Base)))
}

// decimal reads a number that the database has written.
func decimal(text string) fx.Decimal {
	value, err := fx.ParseDecimal(text)
	if err != nil {
		return fx.Decimal{}
	}
	return value
}

// money writes an amount with its cents.
func money(amount fx.Decimal) string {
	return strconv.FormatFloat(amount.Round(2).Float64(), 'f', 2, 64)
}

// A line of a draft invoice counts, because the draft may be posted. One with a quantity of zero is not billed by its
// invoice once that is posted. charges.go, posting.go and internal/ap/freight.go have to agree about this.
const billedBy = `i.id,i.number,i.status,ROUND(l.subtotal*COALESCE(i.fx_rate,1),2) AS net FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id
	WHERE l.freight_charge_id=c.id AND i.status<>'VOID' AND (i.status='DRAFT' OR l.quantity>0) ORDER BY i.id DESC LIMIT 1`

const charges = `SELECT c.id,COALESCE(c.number,'#'||c.id) AS number,c.status,c.source,c.purpose,c.basis,COALESCE(c.carrier_id,0),COALESCE(k.carrier_name,'') AS carrier,COALESCE(k.supplier_id,0),COALESCE(s.name,''),
		COALESCE(c.rate_card_id,0),COALESCE(c.trip_id,0),COALESCE(t.trip_number,''),COALESCE(o.id,0) AS order_id,COALESCE(o.number,''),COALESCE(x.id,0),COALESCE(x.shipment_number,''),COALESCE(l.id,0),COALESCE(l.load_number,''),
		CONCAT_WS(', ',o.number,CASE WHEN o.id IS NULL THEN x.shipment_number END,l.load_number,(SELECT STRING_AGG(COALESCE(g.number,f.transfer_number),', ' ORDER BY y.id) FROM freight_charge_goods y LEFT JOIN grns g ON g.id=y.grn_id LEFT JOIN transfer_orders f ON f.id=y.transfer_order_id WHERE y.charge_id=c.id)) AS goods,
		c.origin_city,c.destination_city,ROUND(c.freight_total,2)::text,c.currency,TRIM_SCALE(c.tax_pct)::text,COALESCE(c.invoice_number,''),c.invoice_date,COALESCE(TRIM_SCALE(c.weight_kg)::text,''),COALESCE(TRIM_SCALE(c.volume_cbm)::text,''),
		COALESCE(c.notes,''),c.reason,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=c.created_by),''),c.created_at,c.postings,c.posted_on,COALESCE((SELECT COALESCE(NULLIF(u.name,''),u.email) FROM users u WHERE u.id=c.posted_by),''),
		COALESCE(c.base_amount,0)::text,COALESCE(TRIM_SCALE(c.fx_rate)::text,''),COALESCE((SELECT SUM(a.in_stock) FROM freight_allocations a WHERE a.charge_id=c.id),0)::text,COALESCE(c.credit_account_id,0),COALESCE(c.cost_account_id,0),COALESCE(c.warehouse_id,0),
		COALESCE(i.id,0),COALESCE(i.number,''),COALESCE(i.status,''),COALESCE(i.net,0)::text,EXTRACT(EPOCH FROM c.updated_at)::text
	FROM freight_charges c LEFT JOIN carriers k ON k.id=c.carrier_id LEFT JOIN suppliers s ON s.id=k.supplier_id LEFT JOIN trips t ON t.id=c.trip_id LEFT JOIN shipments x ON x.id=c.shipment_id LEFT JOIN loads l ON l.id=c.load_id
		LEFT JOIN pos o ON o.id=COALESCE(c.po_id,x.po_id) LEFT JOIN LATERAL (SELECT ` + billedBy + `) i ON TRUE
	WHERE c.company_id=$1`

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func many[T any](ctx context.Context, db querier, sql string, args ...any) ([]T, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}

func readCharge(ctx context.Context, db querier, company, id int64) (Charge, error) {
	found, err := many[Charge](ctx, db, charges+` AND c.id=$2`, company, id)
	if err == nil && len(found) == 0 {
		err = ErrChargeNotFound
	}
	if err != nil {
		return Charge{}, err
	}
	return found[0], nil
}

// Get returns a charge.
func (s *Charges) Get(ctx context.Context, company, id int64) (Charge, error) {
	return readCharge(ctx, s.pool, company, id)
}

// Stages are those that a list can show.
var Stages = []string{"CALCULATED", "ACCRUED", "BILLED", "INVOICED", "PAID", "SETTLED", "CANCELLED"}

const perPage = 50

// List returns the charges at a stage, or all of them, and whether there are more.
func (s *Charges) List(ctx context.Context, company int64, stage, search string, page int) ([]Charge, bool, error) {
	list, err := many[Charge](ctx, s.pool, charges+` AND ($2='' OR $2=CASE WHEN c.status<>'POSTED' THEN c.status WHEN c.source='TRIP' THEN 'SETTLED' WHEN i.id IS NULL THEN 'ACCRUED' WHEN i.status='DRAFT' THEN 'BILLED' WHEN i.status='PAID' THEN 'PAID' ELSE 'INVOICED' END)
		AND ($3='' OR POSITION(LOWER($3) IN LOWER(CONCAT_WS(' ',c.number,k.carrier_name,o.number,x.shipment_number,l.load_number,t.trip_number,c.invoice_number,i.number,
			(SELECT STRING_AGG(COALESCE(g.number,f.transfer_number),' ') FROM freight_charge_goods y LEFT JOIN grns g ON g.id=y.grn_id LEFT JOIN transfer_orders f ON f.id=y.transfer_order_id WHERE y.charge_id=c.id))))>0)
		ORDER BY c.id DESC LIMIT $4 OFFSET $5`, company, stage, strings.TrimSpace(search), perPage+1, (max(page, 1)-1)*perPage)
	if len(list) > perPage {
		return list[:perPage], true, err
	}
	return list, false, err
}

// OfOrder lists the charges of a purchase order, and those for receipts of it.
func (s *Charges) OfOrder(ctx context.Context, company, order int64) ([]Charge, error) {
	return many[Charge](ctx, s.pool, charges+` AND (o.id=$2 OR EXISTS (SELECT 1 FROM freight_charge_goods y JOIN grns g ON g.id=y.grn_id WHERE y.charge_id=c.id AND g.po_id=$2)) ORDER BY c.id`, company, order)
}

// ToBillWith lists what the same carrier can bill with a charge: open ones in the same currency.
func (s *Charges) ToBillWith(ctx context.Context, company int64, c Charge) ([]Charge, error) {
	return many[Charge](ctx, s.pool, charges+` AND c.id<>$2 AND c.status='POSTED' AND c.source<>'TRIP' AND i.id IS NULL AND k.supplier_id=$3 AND c.currency=$4 ORDER BY c.id`, company, c.ID, c.SupplierID, c.Currency)
}

// SameBill names what else has the number of the bill of a charge, from the same supplier: other charges, and invoices that
// are not for them. A bill can be for several charges, so this is no mistake by itself, but it can be one entered twice.
func (s *Charges) SameBill(ctx context.Context, company int64, c Charge) (others []Charge, invoices []string, err error) {
	if strings.TrimSpace(c.Document) == "" || c.CarrierID == 0 || c.Is(FreightChargeStatusCancelled) {
		return nil, nil, nil
	}
	if others, err = many[Charge](ctx, s.pool, charges+` AND c.id<>$2 AND c.status<>'CANCELLED' AND LOWER(BTRIM(c.invoice_number))=LOWER(BTRIM($3)) AND (c.carrier_id=$4 OR k.supplier_id=NULLIF($5::bigint,0)) AND ($6::bigint=0 OR i.id IS DISTINCT FROM $6) ORDER BY c.id`,
		company, c.ID, c.Document, c.CarrierID, c.SupplierID, c.InvoiceID); err != nil {
		return nil, nil, err
	}
	known := []int64{c.InvoiceID}
	for _, other := range others {
		known = append(known, other.InvoiceID)
	}
	rows, err := s.pool.Query(ctx, `SELECT number FROM ap_invoices WHERE company_id=$1 AND supplier_id=$2 AND status<>'VOID' AND LOWER(BTRIM(supplier_document_number))=LOWER(BTRIM($3)) AND NOT id=ANY($4) ORDER BY id`, company, c.SupplierID, c.Document, known)
	if err != nil {
		return nil, nil, err
	}
	invoices, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return others, invoices, err
}

// Good is a document that a charge can be for.
type Good struct {
	Kind          string // ORDER, RECEIPT, TRANSFER, SHIPMENT or LOAD
	ID            int64
	Number, Party string
}

// Label is how a form names it.
func (g Good) Label() string { return g.Kind + " " + g.Number }

const goodsOfCompany = `(SELECT 1 AS n,'ORDER' AS kind,o.id,o.number,COALESCE(s.name,'') AS party FROM pos o LEFT JOIN suppliers s ON s.id=o.supplier_id WHERE o.company_id=$1 AND o.status IN ('APPROVED','CLOSED') AND NOT o.is_service
		UNION ALL SELECT 2,'RECEIPT',g.id,g.number,COALESCE(s.name,'') FROM grns g JOIN warehouses w ON w.id=g.warehouse_id JOIN branches b ON b.id=w.branch_id LEFT JOIN suppliers s ON s.id=g.supplier_id WHERE b.company_id=$1 AND g.status='POSTED'
		UNION ALL SELECT 3,'TRANSFER',t.id,t.transfer_number,f.name||' → '||w.name FROM transfer_orders t JOIN warehouses f ON f.id=t.from_warehouse_id JOIN warehouses w ON w.id=t.to_warehouse_id WHERE t.company_id=$1 AND t.status IN ('APPROVED','IN_TRANSIT','RECEIVED')
		UNION ALL SELECT 4,'SHIPMENT',x.id,x.shipment_number,COALESCE(x.destination_city,'') FROM shipments x WHERE x.company_id=$1 AND x.status<>'CANCELLED'
		UNION ALL SELECT 5,'LOAD',l.id,l.load_number,COALESCE((SELECT STRING_AGG(d.number,', ' ORDER BY d.stop,d.id) FROM v_load_documents d WHERE d.load_id=l.id),'') FROM loads l JOIN v_loads v ON v.id=l.id WHERE l.company_id=$1 AND v.state IN ('IN_TRANSIT','DELIVERED')) g`

// GoodsListed is how many documents of each kind a form lists. Older ones are named by their number.
const GoodsListed = 200

// Goods lists what a charge can be for, the latest of each kind and those that are chosen already.
func (s *Charges) Goods(ctx context.Context, company int64, chosen []string) ([]Good, error) {
	return many[Good](ctx, s.pool, `SELECT kind,id,number,party FROM (SELECT g.*,ROW_NUMBER() OVER (PARTITION BY n ORDER BY id DESC) AS place FROM `+goodsOfCompany+`) g WHERE place<=$2 OR kind||' '||number=ANY($3) ORDER BY n,id DESC`, company, GoodsListed, chosen)
}

// Labels are the documents that a charge names itself, as a form does.
func (s *Charges) Labels(ctx context.Context, company, id int64) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT 'ORDER '||o.number FROM freight_charges c JOIN pos o ON o.id=c.po_id WHERE c.company_id=$1 AND c.id=$2
		UNION ALL SELECT 'SHIPMENT '||x.shipment_number FROM freight_charges c JOIN shipments x ON x.id=c.shipment_id WHERE c.company_id=$1 AND c.id=$2
		UNION ALL SELECT 'LOAD '||l.load_number FROM freight_charges c JOIN loads l ON l.id=c.load_id WHERE c.company_id=$1 AND c.id=$2
		UNION ALL SELECT COALESCE('RECEIPT '||g.number,'TRANSFER '||t.transfer_number) FROM freight_charge_goods y LEFT JOIN grns g ON g.id=y.grn_id LEFT JOIN transfer_orders t ON t.id=y.transfer_order_id WHERE y.company_id=$1 AND y.charge_id=$2`, company, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// OpenTrip is a trip with costs that are in no charge yet.
type OpenTrip struct {
	ID              int64
	Number, Vehicle string
	Cost            string
}

// OpenTrips lists them, the one of a charge included.
func (s *Charges) OpenTrips(ctx context.Context, company, charge int64) ([]OpenTrip, error) {
	return many[OpenTrip](ctx, s.pool, `SELECT t.id,t.trip_number,v.license_plate,SUM(c.amount)::text FROM trips t JOIN vehicles v ON v.id=t.vehicle_id JOIN trip_costs c ON c.trip_id=t.id AND (c.freight_charge_id IS NULL OR c.freight_charge_id=$2) WHERE t.company_id=$1 AND t.status IN ('IN_PROGRESS','COMPLETED') GROUP BY t.id,v.id ORDER BY t.id DESC`, company, charge)
}

// Choice is a carrier or a rate card to choose from.
type Choice struct {
	ID   int64
	Name string
}

// Carriers lists those that work for the company.
func (s *Charges) Carriers(ctx context.Context, company int64) ([]Choice, error) {
	return many[Choice](ctx, s.pool, `SELECT id,carrier_name FROM carriers WHERE company_id=$1 AND status='ACTIVE' ORDER BY carrier_name,id`, company)
}

// Cards lists the rate cards that count today.
func (s *Charges) Cards(ctx context.Context, company int64) ([]Choice, error) {
	return many[Choice](ctx, s.pool, `SELECT r.id,CONCAT_WS(' · ',r.origin_city||' → '||r.destination_city,k.carrier_name,r.service_level,COALESCE(TRIM_SCALE(r.min_weight)::text,'0')||'–'||COALESCE(TRIM_SCALE(r.max_weight)::text,'∞')||' kg') FROM rate_cards r LEFT JOIN carriers k ON k.id=r.carrier_id
		WHERE r.company_id=$1 AND r.is_active AND r.effective_date<=$2 AND (r.expiration_date IS NULL OR r.expiration_date>=$2) ORDER BY r.origin_city,r.destination_city,k.carrier_name,r.min_weight,r.id`, company, shared.BusinessToday())
}

// Draft is what somebody enters.
type Draft struct {
	Source, Purpose, Basis        string
	CarrierID, RateCardID, TripID int64
	Amount, Currency, TaxPct      string
	Document                      string
	DocumentDate                  *time.Time
	Weight, Volume                string
	Goods                         []string // labels, or numbers alone
	Notes                         string
}

func oneOf(value string, list []string) error {
	if !slices.Contains(list, value) {
		return shared.ErrInvalidInput
	}
	return nil
}

// Save writes a charge down, or changes the one with the id while it is not posted.
func (s *Charges) Save(ctx context.Context, by Actor, id int64, in Draft) (int64, error) {
	if err := errors.Join(oneOf(in.Source, Sources), oneOf(in.Purpose, Purposes), oneOf(in.Basis, Bases)); err != nil {
		return id, shared.ErrInvalidInput
	}
	if in.Source == SourceTrip && in.TripID <= 0 {
		return id, wrong("Pilih perjalanannya", "Choose the trip")
	}
	if in.Source == SourceTrip && in.Purpose != ForGoods {
		return id, wrong("Biaya perjalanan sendiri sudah menjadi beban; pilih barang yang dibawanya", "What an own trip costs is an expense already; choose the goods that it has brought")
	}
	priced, err := s.priced(ctx, by.CompanyID, &in)
	if err != nil {
		return id, err
	}
	base, err := s.baseCurrency(ctx, s.pool, by.CompanyID)
	if err != nil {
		return id, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := errors.Join(shared.FirstTime(ctx, tx), shared.StillAsSeen(ctx)); err != nil {
			return err
		}
		action := "freight.changed"
		if id != 0 {
			if _, err := s.held(ctx, tx, by.CompanyID, id, "", FreightChargeStatusCalculated); err != nil {
				return err
			}
		} else {
			action = "freight.created"
			number, err := shared.NextDocumentNumber(ctx, tx, shared.FreightChargeNumbers, by.CompanyID, shared.BusinessToday())
			if err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `INSERT INTO freight_charges(company_id,number,origin_city,destination_city,base_charge,freight_total,currency,status,created_by) VALUES($1,$2,'','',0,0,$3,'CALCULATED',$4) RETURNING id`, by.CompanyID, number, base, by.UserID).Scan(&id); err != nil {
				return err
			}
		}
		if in.Source == SourceTrip {
			in.Currency, in.TaxPct, in.CarrierID = base, "0", 0
			if priced.total, err = tripCosts(ctx, tx, by.CompanyID, id, in.TripID); err != nil {
				return err
			}
			priced.base = priced.total
		} else {
			in.TripID = 0
			if _, err := tripCosts(ctx, tx, by.CompanyID, id, 0); err != nil {
				return err
			}
		}
		var carrier bool
		if err := tx.QueryRow(ctx, `SELECT $2=0 OR EXISTS (SELECT 1 FROM carriers WHERE company_id=$1 AND id=$2)`, by.CompanyID, in.CarrierID).Scan(&carrier); err != nil || !carrier {
			return errors.Join(err, wrong("Ekspedisi ini tidak ditemukan", "There is no such carrier"))
		}
		goods, err := chosen(ctx, tx, by.CompanyID, id, in.Goods)
		if err != nil {
			return err
		}
		if goods["LOAD"] > 0 && in.Purpose == ForGoods {
			var sold bool // customers do not get goods that cost more
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM load_documents WHERE company_id=$1 AND load_id=$2 AND delivery_order_id IS NOT NULL AND active)`, by.CompanyID, goods["LOAD"]).Scan(&sold); err != nil {
				return err
			}
			if sold {
				return wrong("Muatan ini juga membawa pengiriman ke pelanggan. Jadikan biayanya beban, atau bagi: satu biaya untuk transfernya dan satu sebagai beban", "This load took deliveries to customers, too. Make the charge an expense, or divide it: one charge for the transfers and one as an expense")
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE freight_charges SET source=$3,purpose=$4,basis=$5,carrier_id=NULLIF($6::bigint,0),rate_card_id=NULLIF($7::bigint,0),trip_id=NULLIF($8::bigint,0),po_id=NULLIF($9::bigint,0),shipment_id=NULLIF($10::bigint,0),load_id=NULLIF($26::bigint,0),
				base_charge=$11::text::numeric,weight_charge=$12::text::numeric,volume_charge=$13::text::numeric,surcharge_total=$14::text::numeric,freight_total=$15::text::numeric,currency=$16,tax_pct=$17::text::numeric,
				invoice_number=NULLIF($18,''),invoice_date=$19,weight_kg=NULLIF($20::text,'')::numeric,volume_cbm=NULLIF($21::text,'')::numeric,notes=NULLIF($22,''),origin_city=$23,destination_city=$24,service_level=NULLIF($25,''),updated_at=clock_timestamp() WHERE company_id=$1 AND id=$2`,
			by.CompanyID, id, in.Source, in.Purpose, in.Basis, in.CarrierID, in.RateCardID, in.TripID, goods["ORDER"], goods["SHIPMENT"], priced.base.String(), priced.weight.String(), priced.volume.String(), priced.surcharges.String(), priced.total.String(), in.Currency, in.TaxPct,
			in.Document, in.DocumentDate, in.Weight, in.Volume, in.Notes, priced.from, priced.to, priced.level, goods["LOAD"]); err != nil {
			return err
		}
		return s.record(ctx, tx, by, action, id, map[string]any{"about": in.Currency + " " + money(priced.total)})
	})
	return id, err
}

// tooMuch is more than the columns hold.
var tooMuch = fx.MustDecimal("10000000000")

// price is what a charge is made of.
type price struct {
	base, weight, volume, surcharges, total fx.Decimal
	from, to, level                         string
}

// priced works out the amount of a bill or a rate card, and completes what somebody entered.
func (s *Charges) priced(ctx context.Context, company int64, in *Draft) (p price, err error) {
	switch in.Source {
	case SourceBill:
		in.RateCardID = 0
		amount, err := fx.ParseDecimal(in.Amount)
		if err != nil || amount.Round(2).Cmp(fx.Decimal{}) <= 0 || amount.Cmp(tooMuch) >= 0 {
			return p, wrong("Isi nilai tagihan tanpa pajak, di atas nol", "Enter the amount of the bill without tax, above zero")
		}
		if in.Currency, err = fx.Currency(in.Currency); err != nil {
			return p, wrong("Tulis mata uang dengan tiga huruf, misalnya IDR", "Write the currency with three letters, such as IDR")
		}
		p.base, p.total = amount.Round(2), amount.Round(2)
	case SourceRateCard:
		weight, err := measured(in.Weight)
		volume, err2 := measured(in.Volume)
		if err := errors.Join(err, err2); err != nil {
			return p, shared.ErrInvalidAmount
		}
		card, err := s.prices.PriceOf(ctx, company, in.RateCardID, weight, volume)
		if err != nil {
			s.logger.WarnContext(ctx, "price of a rate card", slog.Any("error", err))
			return p, wrong("Pilih tarif yang berlaku untuk berat ini", "Choose a rate card that applies to this weight")
		}
		if card.CarrierID != nil {
			in.CarrierID = *card.CarrierID
		}
		in.Currency = card.Currency
		p.base, p.surcharges, p.total = decimal(card.BaseCharge.Amount), decimal(card.SurchargeTotal.Amount), decimal(card.FreightTotal.Amount).Round(2)
		if card.WeightCharge != nil {
			p.weight = decimal(card.WeightCharge.Amount).Round(4)
		}
		if card.VolumeCharge != nil {
			p.volume = decimal(card.VolumeCharge.Amount).Round(4)
		}
		if p.total.Cmp(fx.Decimal{}) <= 0 {
			return p, wrong("Tarif ini tidak menghasilkan biaya untuk berat dan isi ini", "This rate card has no price for this weight and volume")
		}
		if err := s.pool.QueryRow(ctx, `SELECT origin_city,destination_city,service_level FROM rate_cards WHERE company_id=$1 AND id=$2`, company, in.RateCardID).Scan(&p.from, &p.to, &p.level); err != nil {
			return p, err
		}
	default:
		in.RateCardID = 0
	}
	for _, text := range []string{in.Weight, in.Volume} {
		if text != "" && (decimal(text).Cmp(fx.Decimal{}) <= 0 || decimal(text).Cmp(tooMuch) >= 0) {
			return p, shared.ErrInvalidAmount
		}
	}
	if p.total.Cmp(tooMuch) >= 0 {
		return p, shared.ErrInvalidAmount
	}
	if in.TaxPct == "" {
		in.TaxPct = "0"
	}
	if tax, err := fx.ParseDecimal(in.TaxPct); err != nil || tax.Cmp(fx.Decimal{}) < 0 || tax.Cmp(fx.MustDecimal("100")) > 0 {
		return p, shared.ErrInvalidAmount
	}
	return p, nil
}

func measured(text string) (*accountingmoney.Money, error) {
	if text == "" {
		return nil, nil
	}
	value, err := accountingmoney.Parse(text, 4)
	return &value, err
}

// tripCosts puts the costs of a trip that are in no charge into one, and takes back those of another trip. It returns
// what they are together.
func tripCosts(ctx context.Context, tx pgx.Tx, company, charge, trip int64) (total fx.Decimal, err error) {
	if _, err := tx.Exec(ctx, `UPDATE trip_costs SET freight_charge_id=NULL WHERE company_id=$1 AND freight_charge_id=$2`, company, charge); err != nil || trip == 0 {
		if trip == 0 && err == nil {
			return total, nil
		}
		return total, err
	}
	// Whoever adds or removes a cost holds the trip, too.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM trips WHERE company_id=$1 AND id=$2 FOR UPDATE`, company, trip); err != nil {
		return total, err
	}
	var text string
	err = tx.QueryRow(ctx, `WITH mine AS (UPDATE trip_costs c SET freight_charge_id=$2 FROM trips t WHERE t.id=$3 AND t.company_id=$1 AND t.status IN ('IN_PROGRESS','COMPLETED') AND c.trip_id=t.id AND c.freight_charge_id IS NULL RETURNING c.amount)
		SELECT COALESCE(SUM(amount),0)::text FROM mine`, company, charge, trip).Scan(&text)
	if total = decimal(text); err == nil && total.IsZero() {
		err = wrong("Perjalanan ini tidak memiliki biaya yang belum dipakai", "This trip has no costs that are in no other charge")
	}
	return total, err
}

var errMixture = wrong("Pilih satu pesanan, satu kiriman, satu muatan, atau beberapa penerimaan dan transfer; bukan campuran", "Choose one order, one shipment, one load, or several receipts and transfers, and no mixture of them")

// chosen stores what a charge is for. It returns the order, the shipment or the load of it, which its own row has.
func chosen(ctx context.Context, tx pgx.Tx, company, charge int64, labels []string) (map[string]int64, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM freight_charge_goods WHERE company_id=$1 AND charge_id=$2`, company, charge); err != nil {
		return nil, err
	}
	if len(labels) > 200 {
		return nil, shared.ErrInvalidInput
	}
	single, others := map[string]int64{}, 0
	seen := map[Good]bool{} // one may be named twice, by its number and from the list
	for _, label := range labels {
		if label = strings.TrimSpace(label); label == "" {
			continue
		}
		found, err := many[Good](ctx, tx, `SELECT kind,id,number,party FROM `+goodsOfCompany+` WHERE $2 IN (number,kind||' '||number) ORDER BY n`, company, label)
		if err != nil {
			return nil, err
		}
		if name := shared.CleanText(label, 60); len(found) == 0 {
			return nil, wrong(name+" tidak ditemukan", name+" was not found")
		} else if len(found) > 1 {
			return nil, wrong(name+" adalah nomor dari beberapa dokumen; pilih dari daftar", name+" is the number of several documents; choose it from the list")
		}
		good := found[0]
		if seen[good] {
			continue
		}
		seen[good] = true
		statement := `INSERT INTO freight_charge_goods(company_id,charge_id,grn_id) VALUES($1,$2,$3)`
		switch good.Kind {
		case "ORDER", "SHIPMENT", "LOAD":
			if len(single) > 0 {
				return nil, errMixture
			}
			single[good.Kind] = good.ID
			continue
		case "TRANSFER":
			statement = `INSERT INTO freight_charge_goods(company_id,charge_id,transfer_order_id) VALUES($1,$2,$3)`
		}
		if _, err := tx.Exec(ctx, statement, company, charge, good.ID); err != nil {
			return nil, err
		}
		others++
	}
	if len(single) > 0 && others > 0 {
		return nil, errMixture
	}
	return single, nil
}

func (s *Charges) baseCurrency(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, company int64) (currency string, err error) {
	err = db.QueryRow(ctx, `SELECT UPPER(base_currency) FROM companies WHERE id=$1`, company).Scan(&currency)
	return currency, err
}

func (s *Charges) record(ctx context.Context, tx pgx.Tx, by Actor, what string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: what, Entity: "freight_charge", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// held waits for others who change a charge and returns it, if it has one of the statuses. seen is the version that the
// page showed, empty for whoever does not say.
func (s *Charges) held(ctx context.Context, tx pgx.Tx, company, id int64, seen string, statuses ...FreightChargeStatus) (Charge, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM freight_charges WHERE company_id=$1 AND id=$2 FOR UPDATE`, company, id); err != nil {
		return Charge{}, err
	}
	c, err := readCharge(ctx, tx, company, id)
	if err == nil && (!c.Is(statuses...) || seen != "" && seen != c.Version) {
		err = errMovedOn
	}
	return c, err
}

// SetAside takes a charge that is not posted off the list of what is open, with a reason.
func (s *Charges) SetAside(ctx context.Context, by Actor, id int64, seen, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" || len(reason) > 1000 {
		return wrong("Tuliskan alasannya", "Give a reason")
	}
	return s.turn(ctx, by, id, seen, FreightChargeStatusCalculated, FreightChargeStatusCancelled, reason)
}

// TakeUp puts it back.
func (s *Charges) TakeUp(ctx context.Context, by Actor, id int64, seen string) error {
	return s.turn(ctx, by, id, seen, FreightChargeStatusCancelled, FreightChargeStatusCalculated, "")
}

func (s *Charges) turn(ctx context.Context, by Actor, id int64, seen string, from, to FreightChargeStatus, reason string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		c, err := s.held(ctx, tx, by.CompanyID, id, seen, from)
		if err != nil {
			return err
		}
		if c.Own() { // its costs are free for another charge as long as it is set aside
			trip := c.TripID
			if to == FreightChargeStatusCancelled {
				trip = 0
			}
			total, err := tripCosts(ctx, tx, by.CompanyID, id, trip)
			if err != nil {
				return err
			}
			if trip != 0 {
				if _, err := tx.Exec(ctx, `UPDATE freight_charges SET base_charge=$3::text::numeric,freight_total=$3::text::numeric WHERE company_id=$1 AND id=$2`, by.CompanyID, id, total.String()); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE freight_charges SET status=$3,reason=$4,updated_at=clock_timestamp() WHERE company_id=$1 AND id=$2`, by.CompanyID, id, to, reason); err != nil {
			return err
		}
		what := "freight.set_aside"
		if to == FreightChargeStatusCalculated {
			what = "freight.taken_up"
		}
		return s.record(ctx, tx, by, what, id, map[string]any{"about": reason})
	})
}

// Event is somebody's step in the life of a charge.
type Event struct {
	At                  time.Time
	Actor, What, Detail string
}

// History lists who did what.
func (s *Charges) History(ctx context.Context, company, id int64) ([]Event, error) {
	return many[Event](ctx, s.pool, `SELECT a.occurred_at,COALESCE(NULLIF(u.name,''),u.email,''),REPLACE(a.action,'freight.',''),COALESCE(a.meta->>'about','') FROM audit_logs a LEFT JOIN users u ON u.id=a.actor_id WHERE a.company_id=$1 AND a.entity='freight_charge' AND a.entity_id=$2::bigint::text ORDER BY a.id`, company, id)
}

// JournalLine is a line of a journal that a charge has made.
type JournalLine struct {
	EntryID       int64
	Number        string
	Date          time.Time
	Memo          string
	Account, Name string
	Debit, Credit string
}

// Journals lists what the charge has done to the ledger, also when that was undone.
func (s *Charges) Journals(ctx context.Context, company int64, c Charge) ([]JournalLine, error) {
	sources := make([]string, 0, 2*c.Postings)
	for n := 1; n <= c.Postings; n++ {
		for _, undo := range []bool{false, true} {
			sources = append(sources, Entry{ChargeID: c.ID, Posting: n, Undo: undo}.SourceID().String())
		}
	}
	return many[JournalLine](ctx, s.pool, `SELECT e.id,e.number::text,e.date,COALESCE(e.memo,''),a.code,a.name,l.debit::text,l.credit::text FROM source_links x JOIN journal_entries e ON e.id=x.je_id JOIN journal_lines l ON l.je_id=e.id JOIN accounts a ON a.id=l.account_id
		WHERE e.company_id=$1 AND x.module=$2 AND x.ref_id=ANY($3::uuid[]) ORDER BY e.id,l.id`, company, Module, sources)
}
