package pos

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

var (
	ErrSessionClosed = errors.New("pos: session is not open")
	ErrTerminalBusy  = errors.New("pos: terminal has an open session")
	ErrPriceChanged  = errors.New("pos: price has changed")
	ErrNoTax         = errors.New("pos: product has no tax")
	ErrNoProduct     = errors.New("pos: product cannot be sold")
	ErrDiscount      = errors.New("pos: discount is not allowed")
	ErrUnit          = errors.New("pos: product is not sold in this unit")
	ErrNoUnitPrice   = errors.New("pos: unit comes to nothing at the price of the base unit")
	ErrUneven        = errors.New("pos: quantity does not come out in the base unit")
	ErrPartOfUnit    = errors.New("pos: a part of a unit comes back")
	ErrNothingToPay  = errors.New("pos: nothing to pay")
	ErrPaidInPart    = errors.New("pos: session has a ticket that is paid in part")
	ErrNoDrawer      = errors.New("pos: no open drawer")
	ErrCurrency      = errors.New("pos: ticket is not in the currency of the company")
	ErrReason        = errors.New("pos: refund needs a reason")
	ErrTooMany       = errors.New("pos: more comes back than was sold")
	ErrOldTicket     = errors.New("pos: ticket of an earlier release")
	ErrOwnDrawer     = errors.New("pos: difference of one's own drawer")
	ErrAccepted      = errors.New("pos: difference was accepted before")
	ErrNoDifference  = errors.New("pos: drawer has no difference")
	ErrRecorded      = errors.New("pos: return was recorded before")
	ErrDrawerDay     = errors.New("pos: difference is posted after the session began and not in the future")
)

func init() {
	for err, message := range map[error]string{
		ErrInvalidState:  "Tidak dapat dilakukan pada status tiket ini / Not possible in the current status of the ticket",
		ErrInvalidAmount: "Jumlah tidak dapat dipakai / The amount cannot be used",
		ErrSessionClosed: "Buka sesi kasir Anda dahulu / Open your till session first",
		ErrTerminalBusy:  "Terminal ini sedang dipakai kasir lain; sesinya harus ditutup dahulu / Another cashier uses this terminal; that session has to be closed first",
		ErrPriceChanged:  "Harga produk berubah; muat ulang katalog / The price of a product has changed; reload the catalog",
		ErrNoTax:         "Produk ini belum memiliki pajak; pilih pajaknya di data produk, 0% bila tidak kena pajak / This product has no tax yet; choose one in the product data, 0% if it is not taxed",
		ErrNoProduct:     "Produk ini tidak dapat dijual / This product cannot be sold",
		ErrUnit:          "Produk ini tidak dijual dalam satuan ini lagi; muat ulang katalog / This product is not sold in this unit any more; reload the catalog",
		ErrNoUnitPrice:   "Satuan ini belum memiliki harga: menurut harga satuan dasarnya nilainya kurang dari satu sen. Isi harga untuk satuan ini di daftar harga / This unit has no price: at the price of the base unit it comes to less than a cent. Give the unit a price in a price list",
		ErrUneven:        "Jumlah ini tidak pas dalam satuan dasar produknya; kembalikan lebih banyak, atau semuanya / This quantity does not come out in the base unit of the product; take back more of it, or all",
		ErrPartOfUnit:    "Barang kembali dalam satuan pada tiket, misalnya satu karton utuh, karena harganya untuk satuan itu. Bila pelanggan menyimpan sebagian: terima kembali seluruh kartonnya, lalu jual yang disimpan sebagai penjualan baru / Goods come back in the unit of the ticket, such as a whole carton, because the price is for that. If the customer keeps some of it: take the whole carton back, and sell what is kept as a new sale",
		ErrDiscount:      "Hanya pengelola yang dapat memberi diskon / Only a manager can give a discount",
		ErrNothingToPay:  "Total tiket harus lebih dari nol / The total of the ticket must be more than zero",
		ErrPaidInPart:    "Ada tiket yang baru dibayar sebagian; selesaikan atau kembalikan uangnya dahulu / A ticket is paid in part; complete it or give the money back first",
		ErrNoDrawer:      "Buka sesi di terminal ini dahulu; uangnya keluar dari laci itu / Open a session on this terminal first; the money comes out of its drawer",
		ErrCurrency:      "Tiket ini bukan dalam mata uang perusahaan / This ticket is not in the currency of the company",
		ErrReason:        "Tulis alasan pengembalian / Enter the reason for the refund",
		ErrTooMany:       "Lebih banyak dari yang masih ada pada tiket / More than what is left of the ticket",
		ErrOldTicket:     "Tiket dari versi sebelumnya hanya dapat dikembalikan seluruhnya / A ticket of an earlier release can only be refunded as a whole",
		ErrOwnDrawer:     "Selisih laci diterima oleh orang lain, bukan kasirnya atau yang menghitungnya / Somebody else accepts the difference of a drawer, not its cashier or who counted it",
		ErrAccepted:      "Selisih ini sudah diterima / This difference has been accepted already",
		ErrNoDifference:  "Laci ini tidak memiliki selisih / This drawer has no difference",
		ErrRecorded:      "Pengembalian ini sudah dicatat; buka lagi halaman tiketnya untuk yang berikutnya / This return was recorded before; open the page of the ticket again for the next one",
		ErrDrawerDay:     "Tanggal jurnal tidak boleh sebelum sesi dibuka atau setelah hari ini / The date of the journal is not before the session was opened, nor after today",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// PaidInPartError names a ticket that keeps a session from being closed.
type PaidInPartError struct{ Number string }

func (e *PaidInPartError) Error() string { return ErrPaidInPart.Error() + ": " + e.Number }
func (e *PaidInPartError) Unwrap() error { return ErrPaidInPart }

// Cashier is who stands at the till. Whoever manages the point of sale may also
// finish what another cashier has begun.
type Cashier struct {
	UserID, CompanyID int64
	Manages           bool
}

// Money is what was taken or given back by one method, and the account of the
// ledger that it went to; none is known for what an earlier release took.
type Money struct {
	Method  string
	Amount  float64
	Account int64
}

// SalePostedEvent is what a completed ticket posts, in the currency of the
// company.
type SalePostedEvent struct {
	TicketID, ActorID int64
	Gross, Tax        float64
	Money             []Money
}

// RefundPostedEvent is what goes back. Whole says that nothing of the ticket had
// gone back before and nothing stays.
type RefundPostedEvent struct {
	TicketID, RefundID, ActorID int64
	Whole                       bool
	Gross, Tax                  float64
	Money                       []Money
}

// DrawerPostedEvent is what a drawer had too much, or too little when Difference
// is negative.
type DrawerPostedEvent struct {
	SessionID, ActorID int64
	Difference         float64
	Day                time.Time
}

// Ledger posts on the transaction of the ticket: neither exists without the
// other.
type Ledger interface {
	// HandlePOSSalePosted returns the account that the money of each method went to.
	HandlePOSSalePosted(ctx context.Context, tx pgx.Tx, evt SalePostedEvent) (map[string]int64, error)
	// HandlePOSRefunded takes back what the sale has posted, or the part of it.
	HandlePOSRefunded(ctx context.Context, tx pgx.Tx, evt RefundPostedEvent) error
	HandleDrawerAccepted(ctx context.Context, tx pgx.Tx, evt DrawerPostedEvent) error
}

// Till opens and closes drawers and sells. Each step is one transaction, which
// locks the ticket, then the session, then stock, then the period.
type Till struct {
	pool   *pgxpool.Pool
	stock  *inventory.Service
	ledger Ledger
	lists  bool // of prices are asked
}

// ByLists sells at the prices of the general price list of a company. Nobody at a till says who they are, so the lists of
// customers do not count here.
func (t *Till) ByLists() { t.lists = true }

// NewTill returns a till that posts to stock and ledger. The database queues what tax has to record.
func NewTill(pool *pgxpool.Pool, stock *inventory.Service, ledger Ledger) *Till {
	return &Till{pool: pool, stock: stock, ledger: ledger}
}

func (t *Till) inTx(ctx context.Context, do func(tx pgx.Tx) error) error {
	return pgx.BeginTxFunc(ctx, t.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, do)
}

// Session is one cashier at one drawer.
type Session struct {
	ID            int64  `json:"id"`
	TerminalID    int64  `json:"terminal_id"`
	CashierID     int64  `json:"cashier_id"`
	Status        string `json:"status"`
	FloatCents    int64  `json:"opening_float_cents"`
	ExpectedCents int64  `json:"expected_cents"`
	CountedCents  int64  `json:"closing_cents"`
	VarianceCents int64  `json:"variance_cents"`
}

// Open puts the cashier at a terminal. The drawer that is open already is
// returned to its own cashier and refused to another.
func (t *Till) Open(ctx context.Context, c Cashier, terminalID, floatCents int64) (Session, error) {
	if floatCents < 0 {
		return Session{}, ErrInvalidAmount
	}
	var s Session
	err := t.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT id FROM pos_terminals WHERE id=$1 AND company_id=$2 AND active FOR UPDATE`, terminalID, c.CompanyID).Scan(&s.TerminalID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT id,cashier_id,status,(opening_float*100)::bigint FROM pos_sessions WHERE terminal_id=$1 AND status='OPEN' ORDER BY (cashier_id=$2) DESC,id DESC LIMIT 1`, terminalID, c.UserID).Scan(&s.ID, &s.CashierID, &s.Status, &s.FloatCents)
		if err == nil {
			if s.CashierID != c.UserID {
				return ErrTerminalBusy
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO pos_sessions(company_id,terminal_id,cashier_id,opening_float) VALUES($1,$2,$3,$4/100.0) RETURNING id,cashier_id,status,(opening_float*100)::bigint`, c.CompanyID, terminalID, c.UserID, floatCents).Scan(&s.ID, &s.CashierID, &s.Status, &s.FloatCents)
	})
	if err != nil {
		return Session{}, err
	}
	return s, nil
}

// Close counts the drawer. Payments that are being taken finish first, tickets
// nobody has paid are voided, and one that is paid in part has to be decided.
func (t *Till) Close(ctx context.Context, c Cashier, sessionID, countedCents int64) (Session, error) {
	if countedCents < 0 {
		return Session{}, ErrInvalidAmount
	}
	s := Session{ID: sessionID, CountedCents: countedCents}
	err := t.inTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT terminal_id,cashier_id,status,(opening_float*100)::bigint FROM pos_sessions WHERE id=$1 AND company_id=$2 AND (cashier_id=$3 OR $4) FOR UPDATE`, sessionID, c.CompanyID, c.UserID, c.Manages).Scan(&s.TerminalID, &s.CashierID, &s.Status, &s.FloatCents)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if s.Status != "OPEN" {
			return ErrSessionClosed
		}
		// Money taken, less what was given back out of this drawer. An earlier
		// release did not record the drawer of a refund: it was that of the sale.
		var paidInPart *string
		if err := tx.QueryRow(ctx, `SELECT
				(SELECT MIN(t.number) FROM pos_tickets t JOIN pos_payments p ON p.ticket_id=t.id WHERE t.session_id=$1 AND t.status='DRAFT'),
				((SELECT opening_float FROM pos_sessions WHERE id=$1)
				+COALESCE((SELECT SUM(p.amount) FROM pos_payments p JOIN pos_tickets t ON t.id=p.ticket_id WHERE t.session_id=$1 AND p.method='CASH'
					AND NOT (t.status='REFUNDED' AND NOT EXISTS(SELECT 1 FROM pos_refunds r WHERE r.ticket_id=t.id))),0)
				-COALESCE((SELECT SUM(cash_amount) FROM pos_refunds WHERE session_id=$1),0))*100`, sessionID).Scan(&paidInPart, &s.ExpectedCents); err != nil {
			return err
		}
		if paidInPart != nil {
			return &PaidInPartError{Number: *paidInPart}
		}
		// A ticket that somebody holds is waiting for this session, and will find
		// it closed.
		if _, err := tx.Exec(ctx, `UPDATE pos_tickets SET status='VOID' WHERE id IN (SELECT id FROM pos_tickets WHERE session_id=$1 AND status='DRAFT' ORDER BY id FOR UPDATE SKIP LOCKED)`, sessionID); err != nil {
			return err
		}
		s.Status, s.VarianceCents = "CLOSED", countedCents-s.ExpectedCents
		_, err = tx.Exec(ctx, `UPDATE pos_sessions SET closing_amount=$2/100.0,variance=$3/100.0,status='CLOSED',closed_at=NOW(),closed_by=$4 WHERE id=$1`, sessionID, countedCents, s.VarianceCents, c.UserID)
		return err
	})
	if err != nil {
		return Session{}, err
	}
	return s, nil
}

// drawer holds a session open until the transaction ends, so that it cannot be
// counted meanwhile.
func drawer(ctx context.Context, tx pgx.Tx, c Cashier, sessionID int64) error {
	var id int64
	err := tx.QueryRow(ctx, `SELECT id FROM pos_sessions WHERE id=$1 AND company_id=$2 AND (cashier_id=$3 OR $4) AND status='OPEN' FOR SHARE`, sessionID, c.CompanyID, c.UserID, c.Manages).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSessionClosed
	}
	return err
}

// maxCents bounds a line, so that its tax cannot overflow.
const maxCents = 1e13

// lineTax rounds half up. basisPoints is the rate of the tax in hundredths of a
// percent.
func lineTax(netCents, basisPoints int64) int64 { return (netCents*basisPoints + 5000) / 10000 }

// Sell writes a ticket at the prices and taxes of the product data. A price that
// the till sends along has to be the same; its totals are not looked at.
func (t *Till) Sell(ctx context.Context, c Cashier, in Ticket) (Ticket, error) {
	if len(in.Lines) == 0 {
		return Ticket{}, ErrNothingToPay
	}
	out := Ticket{CompanyID: c.CompanyID, SessionID: in.SessionID, Status: "DRAFT", Lines: in.Lines}
	err := t.inTx(ctx, func(tx pgx.Tx) error {
		if err := drawer(ctx, tx, c, in.SessionID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, c.CompanyID).Scan(&out.Currency); err != nil {
			return err
		}
		if in.Currency != "" && !strings.EqualFold(in.Currency, out.Currency) {
			return ErrCurrency
		}
		held, written := make([]prices.Held, len(out.Lines)), make([]units.Written, len(out.Lines))
		if t.lists {
			var err error
			asked := make([]prices.Asked, len(out.Lines))
			for i, line := range out.Lines {
				if written[i], err = unitOf(ctx, tx, line); err != nil {
					return err
				}
				asked[i] = prices.Asked{ProductID: line.ProductID, Unit: written[i].Unit, Quantity: float64(line.Quantity), Pieces: float64(line.Quantity)}
				if !written[i].Base() {
					if asked[i].Pieces, err = written[i].ToBase(float64(line.Quantity), written[i].Name); err != nil {
						return err
					}
				}
			}
			if held, err = prices.Find(ctx, tx, prices.Terms{CompanyID: c.CompanyID, Currency: out.Currency, Day: shared.BusinessToday()}, asked); err != nil {
				return err
			}
		}
		for i := range out.Lines {
			line := &out.Lines[i]
			if line.Quantity <= 0 || line.DiscountCents < 0 {
				return ErrInvalidAmount
			}
			if line.DiscountCents > 0 && !c.Manages {
				return ErrDiscount
			}
			var priceCents int64
			var rate *int64
			err := tx.QueryRow(ctx, `SELECT (p.price*100)::bigint,(x.rate*100)::bigint FROM products p LEFT JOIN taxes x ON x.id=p.tax_id
				WHERE p.id=$1 AND p.is_active AND p.deleted_at IS NULL AND (p.company_id=$2 OR p.company_id IS NULL)`, line.ProductID, c.CompanyID).Scan(&priceCents, &rate)
			if held[i].OfList() || !written[i].Base() {
				priceCents = cents(held[i].Price)
			}
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				return ErrNoProduct
			case err != nil:
				return err
			case rate == nil:
				return ErrNoTax
			case !written[i].Base() && held[i].Source == "": // nobody has decided to give it away
				return ErrNoUnitPrice
			case line.UnitPriceCents != 0 && line.UnitPriceCents != priceCents:
				return ErrPriceChanged
			}
			line.UnitPriceCents = priceCents
			if line.Quantity > maxCents/max(priceCents, 1) {
				return ErrInvalidAmount
			}
			net := line.Quantity*priceCents - line.DiscountCents
			if net < 0 {
				return ErrInvalidAmount
			}
			line.TaxCents = lineTax(net, *rate)
			out.SubtotalCents += net
			out.TaxCents += line.TaxCents
		}
		if out.TotalCents = out.SubtotalCents + out.TaxCents; out.TotalCents <= 0 {
			return ErrNothingToPay
		}
		if err := tx.QueryRow(ctx, `INSERT INTO pos_tickets(id,company_id,session_id,number,currency,subtotal,tax_amount,total,status,created_by)
			SELECT id,$1,$2,'POS-'||to_char(NOW(),'YYYYMMDDHH24MISSMS')||'-'||id,$3,$4/100.0,$5/100.0,$6/100.0,'DRAFT',$7 FROM (SELECT nextval('pos_tickets_id_seq') AS id) n RETURNING id,number`,
			c.CompanyID, in.SessionID, out.Currency, out.SubtotalCents, out.TaxCents, out.TotalCents, c.UserID).Scan(&out.ID, &out.Number); err != nil {
			return err
		}
		for i, line := range out.Lines {
			quantity, price := float64(line.Quantity), float64(line.UnitPriceCents)/100
			if !written[i].Base() {
				var err error
				if quantity, price, written[i], err = written[i].Write(quantity, price, written[i].Name, 2); err != nil {
					return err
				}
			}
			var stored int64
			if err := tx.QueryRow(ctx, `INSERT INTO pos_ticket_lines(ticket_id,product_id,quantity,unit_price,discount,tax_amount,price_source,price_list_period_id) VALUES($1,$2,$3::float8::numeric,$4::float8::numeric,$5/100.0,$6/100.0,NULLIF($7,''),$8) RETURNING id`, out.ID, line.ProductID, quantity, price, line.DiscountCents, line.TaxCents, held[i].Source, held[i].PeriodID).Scan(&stored); err != nil {
				return err
			}
			if err := units.Keep(ctx, tx, units.TicketLines, stored, written[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Ticket{}, err
	}
	return out, nil
}

// unitOf finds the unit that a line names. The till counts whole units.
func unitOf(ctx context.Context, tx pgx.Tx, line Line) (w units.Written, err error) {
	name := strings.TrimSpace(line.Unit)
	if name == "" {
		return w, nil
	}
	var base string
	err = tx.QueryRow(ctx, `SELECT b.code,COALESCE(x.id,0),COALESCE(u.code,''),COALESCE(x.num,1),COALESCE(x.den,1) FROM products p JOIN units b ON b.id=p.unit_id
		LEFT JOIN (product_units x JOIN units u ON u.id=x.unit_id) ON x.product_id=p.id AND x.sells AND x.active AND LOWER(u.code)=LOWER($2) WHERE p.id=$1`, line.ProductID, name).Scan(&base, &w.ID, &w.Name, &w.Num, &w.Den)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return w, ErrNoProduct
	case err == nil && w.Base() && !strings.EqualFold(name, base):
		return w, ErrUnit
	}
	return w, err
}

// ticket locks a ticket and reads it with what has been paid.
func ticket(ctx context.Context, tx pgx.Tx, companyID, id int64) (Ticket, error) {
	var t Ticket
	err := tx.QueryRow(ctx, `SELECT id,company_id,session_id,number,currency,(subtotal*100)::bigint,(tax_amount*100)::bigint,(total*100)::bigint,status FROM pos_tickets WHERE company_id=$1 AND id=$2 FOR UPDATE`, companyID, id).
		Scan(&t.ID, &t.CompanyID, &t.SessionID, &t.Number, &t.Currency, &t.SubtotalCents, &t.TaxCents, &t.TotalCents, &t.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return Ticket{}, ErrNotFound
	}
	if err != nil {
		return Ticket{}, err
	}
	err = tx.QueryRow(ctx, `SELECT COALESCE(SUM(amount*100),0)::bigint FROM pos_payments WHERE ticket_id=$1`, id).Scan(&t.PaidCents)
	return t, err
}

// movements are the stock movements of a ticket: goods leave the warehouse of the
// terminal, if it has one.
func movements(ctx context.Context, tx pgx.Tx, ticketID, actorID int64) ([]inventory.AdjustmentInput, error) {
	rows, err := tx.Query(ctx, `SELECT l.id,l.product_id,l.quantity::float8,m.warehouse_id FROM pos_ticket_lines l JOIN pos_tickets t ON t.id=l.ticket_id JOIN pos_sessions s ON s.id=t.session_id JOIN pos_terminals m ON m.id=s.terminal_id
		WHERE l.ticket_id=$1 AND m.warehouse_id IS NOT NULL ORDER BY l.id`, ticketID)
	if err != nil {
		return nil, err
	}
	var moves []inventory.AdjustmentInput
	var line, product, warehouse int64
	var quantity float64
	_, err = pgx.ForEachRow(rows, []any{&line, &product, &quantity, &warehouse}, func() error {
		moves = append(moves, inventory.AdjustmentInput{Code: saleCode(ticketID, line), WarehouseID: warehouse, ProductID: product, Qty: -quantity, Note: "POS sale", ActorID: actorID, RefModule: "POS"})
		return nil
	})
	return moves, err
}

// Pay takes a payment. The one that settles the ticket completes it, with its
// goods and its journal; if either is refused, nothing has been paid. A repeated
// key gets the first answer.
func (t *Till) Pay(ctx context.Context, c Cashier, ticketID int64, p Payment) (Payment, error) {
	p.TicketID, p.IdempotencyKey = ticketID, strings.TrimSpace(p.IdempotencyKey)
	if p.AmountCents <= 0 || p.IdempotencyKey == "" || !slices.Contains([]string{"CASH", "BANK", "CARD"}, p.Method) {
		return Payment{}, ErrInvalidAmount
	}
	var moved []inventory.AdjustmentInput
	err := t.inTx(ctx, func(tx pgx.Tx) error {
		sold, err := ticket(ctx, tx, c.CompanyID, ticketID)
		if err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `SELECT id,method,(amount*100)::bigint,COALESCE(reference,'') FROM pos_payments WHERE ticket_id=$1 AND idempotency_key=$2`, ticketID, p.IdempotencyKey).Scan(&p.ID, &p.Method, &p.AmountCents, &p.Reference)
		p.TicketStatus = sold.Status
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := drawer(ctx, tx, c, sold.SessionID); err != nil {
			return err
		}
		if sold.Status != "DRAFT" {
			return ErrInvalidState
		}
		var base string
		if err := tx.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, c.CompanyID).Scan(&base); err != nil {
			return err
		}
		if !strings.EqualFold(base, strings.TrimSpace(sold.Currency)) {
			return ErrCurrency // written by an earlier release
		}
		if sold.PaidCents+p.AmountCents > sold.TotalCents {
			return ErrInvalidAmount
		}
		if err := tx.QueryRow(ctx, `INSERT INTO pos_payments(ticket_id,method,amount,reference,idempotency_key) VALUES($1,$2,$3/100.0,$4,$5) RETURNING id`, ticketID, p.Method, p.AmountCents, p.Reference, p.IdempotencyKey).Scan(&p.ID); err != nil {
			return err
		}
		if sold.PaidCents+p.AmountCents < sold.TotalCents {
			return nil
		}
		p.TicketStatus = "COMPLETED"
		if _, err := tx.Exec(ctx, `UPDATE pos_tickets SET status=$2,completed_at=NOW() WHERE id=$1`, ticketID, p.TicketStatus); err != nil {
			return err
		}
		if moved, err = movements(ctx, tx, ticketID, c.UserID); err != nil {
			return err
		}
		if len(moved) > 0 {
			if _, err := t.stock.PostAdjustmentsTx(ctx, tx, moved); err != nil {
				return err
			}
		}
		taken, err := moneyLeft(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		accounts, err := t.ledger.HandlePOSSalePosted(ctx, tx, SalePostedEvent{TicketID: ticketID, ActorID: c.UserID, Gross: float64(sold.TotalCents) / 100, Tax: float64(sold.TaxCents) / 100, Money: money(taken)})
		if err != nil {
			return err
		}
		for method, account := range accounts {
			if _, err := tx.Exec(ctx, `UPDATE pos_payments SET account_id=$3 WHERE ticket_id=$1 AND method=$2`, ticketID, method, account); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Payment{}, err
	}
	for _, move := range moved {
		t.stock.RecordAdjustmentAudit(ctx, move)
	}
	return p, nil
}

// saleCode names the movement that took the goods of a line out of stock.
func saleCode(ticketID, lineID int64) string { return fmt.Sprintf("POS-SALE-%d-%d", ticketID, lineID) }
