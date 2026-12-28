package credits

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	acctshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// An advance is money that comes or goes before there is an invoice: a payment that names no invoice but whom it is of,
// maybe an order, and the account of the ledger that has it. Everything else is as for other unused money.

// Errors of advances.
var (
	ErrNoAccount  = errors.New("credits: company has no account for advances")
	ErrOwnAccount = errors.New("credits: account of advances is that of invoices")
	ErrParty      = errors.New("credits: party of the advance")
	ErrOrder      = errors.New("credits: order of the advance")
	ErrOrderLeft  = errors.New("credits: advance is more than is left of the order")
	ErrAdvanceDay = errors.New("credits: day of the advance")
	ErrCurrency   = errors.New("credits: currency of the advance")
	ErrDirection  = errors.New("credits: row of the statement goes the other way")
	ErrNotUsed    = errors.New("credits: advance is not used for the invoice")
)

func init() {
	for err, message := range map[error]string{
		ErrNoAccount:  "Pilih dahulu akun untuk uang muka di Akuntansi > Pemetaan akun / First choose the account for advances under Accounting > Account mappings",
		ErrOwnAccount: "Akun uang muka sama dengan akun piutang atau utang; pilih akun tersendiri di Akuntansi > Pemetaan akun / The account for advances is that of receivables or payables; choose one of its own under Accounting > Account mappings",
		ErrParty:      "Pilih pelanggan atau pemasok yang aktif / Choose a customer or supplier who is active",
		ErrOrder:      "Pilih pesanan yang disetujui dari pihak dan mata uang yang sama / Choose a confirmed order of the same party and currency",
		ErrOrderLeft:  "Lebih banyak daripada sisa pesanan yang belum ditagih, dikurangi uang muka yang sudah ada / More than what is left of the order without an invoice, less the advances that are there already",
		ErrAdvanceDay: "Tanggal uang muka tidak boleh sesudah hari ini / The day of an advance cannot be after today",
		ErrCurrency:   "Pilih mata uang yang dikenal, dan yang sama dengan rekening banknya / Choose a currency that is known, and the same as that of the bank account",
		ErrDirection:  "Uang masuk adalah uang muka pelanggan, uang keluar uang muka kepada pemasok / Money that came in is an advance of a customer, money that went out one to a supplier",
		ErrNotUsed:    "Uang muka ini tidak dipakai untuk faktur itu / This advance is not used for that invoice",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Advance is what somebody records.
type Advance struct {
	PartyID, OrderID, BankAccountID int64
	Currency, Amount                string // empty currency: that of the company
	Day                             time.Time
	Method, Note                    string
	Statement                       uuid.UUID // the row that says so, which has the bank account, day and amount
}

// Order is one that an advance can be for.
type Order struct {
	ID       int64
	Number   string
	PartyID  int64
	Party    string
	Currency string
	Left     string // without an invoice and an advance
}

// The orders of company $1 that take advances, with what is left of each. Invoices of a customer name their order or a
// delivery of it. Whatever is left of an order is without the advances for it that are not used yet: used ones are in an
// invoice.
const (
	salesOrders = `SELECT o.id,o.doc_number,o.customer_id AS party_id,c.name AS party,o.currency::text AS currency,(o.total_amount-COALESCE((SELECT SUM(i.total) FROM ar_invoices i WHERE i.status IN ('POSTED','PAID') AND i.id IN (SELECT x.id FROM ar_invoices x WHERE x.so_id=o.id UNION SELECT x.id FROM ar_invoices x JOIN delivery_orders d ON d.id=x.delivery_order_id WHERE d.sales_order_id=o.id)),0)
			-COALESCE((SELECT SUM(k.open) FROM payment_credits k WHERE k.side='ar' AND k.order_id=o.id),0))::numeric(18,2) AS "left"
		FROM sales_orders o JOIN customers c ON c.id=o.customer_id AND c.company_id=o.company_id WHERE o.company_id=$1 AND o.status IN ('CONFIRMED','PROCESSING','COMPLETED')`
	purchaseOrders = `SELECT p.id,p.number,p.supplier_id AS party_id,s.name AS party,p.currency::text AS currency,(` + forecasting.NotInvoiced + `-COALESCE((SELECT SUM(k.open) FROM payment_credits k WHERE k.side='ap' AND k.order_id=p.id),0))::numeric(18,2) AS "left"
		FROM pos p JOIN suppliers s ON s.id=p.supplier_id WHERE p.company_id=$1 AND p.status='APPROVED'`
)

// Orders returns the orders of a company that an advance can be for, the latest first and at most 500.
func (s *Service) Orders(ctx context.Context, side Side, companyID int64) ([]Order, error) {
	query := `SELECT o.id,o.doc_number,o.party_id,o.party,o.currency,o."left"::text FROM (` + salesOrders + `) o WHERE o."left">0 ORDER BY o.id DESC LIMIT 500`
	if side == Payable {
		query = `SELECT o.id,o.number,o.party_id,o.party,o.currency,o."left"::text FROM (` + purchaseOrders + `) o WHERE o."left">0 ORDER BY o.id DESC LIMIT 500`
	}
	rows, err := s.pool.Query(ctx, query, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Order])
}

// takes refuses an advance that an order does not take. The order is locked, so that two advances count each other.
func takes(ctx context.Context, tx pgx.Tx, side Side, companyID int64, in Advance, currency string, amount fx.Decimal) error {
	lock, query := `SELECT 1 FROM sales_orders WHERE id=$1 AND company_id=$2 FOR NO KEY UPDATE`, `SELECT o.party_id=$3 AND o.currency=$4,o."left"::text FROM (`+salesOrders+`) o WHERE o.id=$2`
	if side == Payable {
		lock, query = `SELECT 1 FROM pos WHERE id=$1 AND company_id=$2 FOR NO KEY UPDATE`, `SELECT o.party_id=$3 AND o.currency=$4,o."left"::text FROM (`+purchaseOrders+`) o WHERE o.id=$2`
	}
	if _, err := tx.Exec(ctx, lock, in.OrderID, companyID); err != nil {
		return err
	}
	var same bool
	var text string
	err := tx.QueryRow(ctx, query, companyID, in.OrderID, in.PartyID, currency).Scan(&same, &text)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !same {
		return ErrOrder
	}
	if err != nil {
		return err
	}
	left, err := fx.ParseDecimal(text)
	if err == nil && amount.Cmp(left) > 0 {
		err = ErrOrderLeft
	}
	return err
}

// accountFor returns the account that a company has chosen for advances. It cannot be that of invoices: the ageing would
// not agree with it any more.
func accountFor(ctx context.Context, tx pgx.Tx, side Side, companyID int64) (int64, error) {
	module, key, others := "AR", "ar.advance", []string{"ar.invoice.ar", "ar.payment.ar"}
	if side == Payable {
		module, key, others = "AP", "ap.advance", []string{"ap.invoice.ap", "ap.payment.ap"}
	}
	repo := mappings.NewRepository(tx)
	chosen, err := repo.Get(ctx, companyID, module, key)
	if errors.Is(err, acctshared.ErrMappingNotFound) {
		return 0, ErrNoAccount
	}
	if err != nil {
		return 0, err
	}
	for _, other := range others {
		control, err := repo.Get(ctx, companyID, module, other)
		if err != nil && !errors.Is(err, acctshared.ErrMappingNotFound) {
			return 0, err
		}
		if err == nil && control.AccountID == chosen.AccountID {
			return 0, ErrOwnAccount
		}
	}
	return chosen.AccountID, nil
}

// Row returns the row of a statement that is to become an advance of a side.
func (s *Service) Row(ctx context.Context, side Side, companyID int64, id uuid.UUID) (banking.Unclaimed, error) {
	if s.banks == nil {
		return banking.Unclaimed{}, banking.ErrNotFound
	}
	row, err := s.banks.Unclaimed(ctx, companyID, id)
	if err == nil && row.Out != (side == Payable) {
		err = ErrDirection
	}
	return row, err
}

// Record stores and posts an advance. It returns the payment.
func (s *Service) Record(ctx context.Context, side Side, companyID, actorID int64, in Advance) (id int64, err error) {
	ctx = shared.WithAuditCompany(ctx, companyID)
	var amount fx.Decimal
	if in.Statement != uuid.Nil {
		row, err := s.Row(ctx, side, companyID, in.Statement)
		if err != nil {
			return 0, err
		}
		in.BankAccountID, in.Currency, in.Day, amount = row.Bank.ID, row.Bank.Currency, row.Day, row.Amount
	} else if amount, err = money(in.Amount); err != nil {
		return 0, err
	}
	if in.Day.Format(time.DateOnly) > shared.BusinessToday().Format(time.DateOnly) {
		return 0, ErrAdvanceDay
	}
	base, err := choices.NewService(s.pool).BaseCurrency(ctx, companyID)
	if err != nil {
		return 0, err
	}
	if in.Currency = strings.ToUpper(strings.TrimSpace(in.Currency)); in.Currency == "" {
		in.Currency = base
	}
	if !shared.CurrencyInUse(in.Currency) {
		return 0, ErrCurrency
	}
	if in.Method = strings.TrimSpace(in.Method); in.Method == "" {
		in.Method = "TRANSFER"
	}
	// Before the transaction: it reads on a connection of its own.
	quote := fx.FXQuote{Rate: fx.MustDecimal("1"), RateDate: in.Day, Source: "INTERNAL"}
	if in.Currency != base {
		if s.rates == nil {
			return 0, errors.New("credits: nobody says the exchange rate")
		}
		if quote, err = s.rates.Resolve(ctx, base, in.Currency, in.Day); err != nil {
			return 0, err
		}
	}
	worth := amount.Mul(quote.Rate).Round(2)
	if amount.Cmp(tooLarge) >= 0 || worth.Cmp(tooLarge) >= 0 {
		return 0, ErrTooLarge
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		if in.Statement != uuid.Nil {
			if _, err := s.banks.Take(ctx, tx, companyID, in.Statement); err != nil {
				return err
			}
		}
		if in.OrderID != 0 {
			if err := takes(ctx, tx, side, companyID, in, in.Currency, amount); err != nil {
				return err
			}
		}
		party := `SELECT 1 FROM customers WHERE id=$1 AND company_id=$2 AND is_active FOR KEY SHARE`
		series, query := shared.CustomerAdvanceNumbers, `INSERT INTO ar_payments(number,customer_id,company_id,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,advance_account_id,sales_order_id)
			VALUES($1,$2,$3,$4::numeric,$4::numeric,$5::numeric,$6::date,$7,$8,$9,$10,$11,$12::numeric,$13::date,$14,NOW(),NULLIF($15::bigint,0),$16,NULLIF($17::bigint,0)) RETURNING id`
		if side == Payable {
			party = `SELECT 1 FROM suppliers WHERE id=$1 AND (company_id=$2 OR company_id IS NULL) AND is_active FOR KEY SHARE`
			series, query = shared.SupplierAdvanceNumbers, `INSERT INTO ap_payments(number,supplier_id,company_id,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,advance_account_id,purchase_order_id)
			VALUES($1,$2,$3,$4::numeric,$4::numeric,$5::numeric,$6::date,$7,$8,$9,$10,$11,$12::numeric,$13::date,$14,NOW(),NULLIF($15::bigint,0),$16,NULLIF($17::bigint,0)) RETURNING id`
		}
		if found, err := tx.Exec(ctx, party, in.PartyID, companyID); err != nil {
			return err
		} else if found.RowsAffected() == 0 {
			return ErrParty
		}
		account, err := accountFor(ctx, tx, side, companyID)
		if err != nil {
			return err
		}
		number, err := shared.NextDocumentNumber(ctx, tx, series, companyID, in.Day)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, query, number, in.PartyID, companyID, amount.String(), worth.String(), in.Day.Format(time.DateOnly), in.Method, strings.TrimSpace(in.Note), actorID, in.Currency, base,
			quote.Rate.String(), quote.RateDate.Format(time.DateOnly), quote.Source, in.BankAccountID, account, in.OrderID).Scan(&id); err != nil {
			return err
		}
		if err := s.ledger.PostAdvanceTx(ctx, tx, string(side), id, number, worth, in.Day, actorID); err != nil {
			return err
		}
		if in.Statement != uuid.Nil {
			if err := s.banks.MatchPayment(ctx, tx, banking.Actor{UserID: actorID, CompanyID: companyID}, in.Statement, string(side), id); err != nil {
				return err
			}
		}
		return audit(ctx, tx, side, companyID, actorID, "record", id, map[string]any{"payment": number, "advance": true, "party_id": in.PartyID, "order_id": in.OrderID, "amount": amount.String(), "currency": in.Currency, "fx_rate": quote.Rate.String(), "bank_row": in.Statement.String()})
	})
	return id, err
}

// Release takes back that an advance was used for an invoice, today: the invoice is owed again, and the money is an
// advance as before. The invoice can be voided then.
func (s *Service) Release(ctx context.Context, side Side, companyID, actorID, id, invoiceID int64, note string) error {
	if note = strings.TrimSpace(note); note == "" {
		return ErrReason
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		mover := Mover{Side: side, Ledger: s.ledger, Tax: s.tax}
		if _, err := tx.Exec(ctx, mover.sql(`SELECT 1 FROM {ar}_invoices WHERE id=$1 AND company_id=$2 FOR UPDATE`), invoiceID, companyID); err != nil {
			return err
		}
		credit, _, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		if !credit.Advance {
			return ErrNotFound
		}
		var number, text string
		err = tx.QueryRow(ctx, mover.sql(`SELECT i.number,SUM(a.amount)::text FROM {ar}_payment_allocations a JOIN {ar}_invoices i ON i.id=a.{ar}_invoice_id WHERE a.{ar}_payment_id=$1 AND i.id=$2 GROUP BY i.id HAVING SUM(a.amount)>0`), id, invoiceID).Scan(&number, &text)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotUsed
		}
		if err != nil {
			return err
		}
		used, err := fx.ParseDecimal(text)
		if err != nil {
			return err
		}
		if err := mover.off(ctx, tx, id, invoiceID, used, used, actorID); err != nil {
			return err
		}
		if side == Payable { // receivables have a trigger for it
			if _, err := tx.Exec(ctx, `UPDATE ap_invoices i SET status='POSTED',updated_at=NOW() WHERE i.id=$1 AND i.status='PAID' AND (SELECT b.balance FROM invoice_balances b WHERE b.side='ap' AND b.id=i.id)>0`, invoiceID); err != nil {
				return err
			}
		}
		return audit(ctx, tx, side, companyID, actorID, "release", id, map[string]any{"payment": credit.Number, "invoice": number, "amount": used.Round(2).String(), "note": note})
	})
}

// Advances returns the advances of a company that were not reversed, those that are not used up first, at most 500.
func (s *Service) Advances(ctx context.Context, side Side, companyID int64) ([]Credit, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+creditColumns+`
		FROM payment_credits k JOIN companies co ON co.id=k.company_id WHERE k.side=$1 AND k.company_id=$2 AND k.advance_account_id IS NOT NULL ORDER BY k.open=0,k.party,k.paid_at,k.id LIMIT 500`, side, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scan)
}

// Of returns the advances that an invoice can use, those for its order first. An invoice in draft can use none yet.
func (s *Service) Of(ctx context.Context, side Side, companyID, invoiceID int64) ([]Credit, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+creditColumns+`
		FROM invoice_balances i JOIN payment_credits k ON k.side=i.side AND k.company_id=i.company_id AND k.party_id=i.party_id AND k.currency=i.currency JOIN companies co ON co.id=k.company_id
		WHERE i.side=$1 AND i.company_id=$2 AND i.id=$3 AND i.status IN ('DRAFT','POSTED') AND i.balance>0 AND k.advance_account_id IS NOT NULL AND k.open>0
		ORDER BY COALESCE(invoice_of_order(i.side,i.id,k.order_id),FALSE) DESC,k.order_id IS NOT NULL,k.paid_at,k.id LIMIT 50`, side, companyID, invoiceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scan)
}

// OfOrder returns the advances for an order that are not used up.
func (s *Service) OfOrder(ctx context.Context, side Side, companyID, orderID int64) ([]Credit, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+creditColumns+`
		FROM payment_credits k JOIN companies co ON co.id=k.company_id WHERE k.side=$1 AND k.company_id=$2 AND k.order_id=$3 AND k.open>0 ORDER BY k.paid_at,k.id LIMIT 50`, side, companyID, orderID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scan)
}

// Balance compares the advances of a side with an account of the ledger, both in the currency of the company.
type Balance struct {
	Account, Advances, Ledger, Difference string
}

// Balances returns what the accounts of advances have at the end of a day, and what the advances themselves come to.
func (s *Service) Balances(ctx context.Context, side Side, companyID int64, day time.Time) ([]Balance, error) {
	module, key := "AR", "ar.advance"
	if side == Payable {
		module, key = "AP", "ap.advance"
	}
	var chosen int64
	if mapping, err := mappings.NewRepository(s.pool).Get(ctx, companyID, module, key); err == nil {
		chosen = mapping.AccountID
	} else if !errors.Is(err, acctshared.ErrMappingNotFound) {
		return nil, err
	}
	rows, err := s.pool.Query(ctx, `WITH mine AS (SELECT u.advance_account_id AS id,SUM(ROUND(u.amount*u.rate,2)) AS amount FROM unused_money($3::date) u WHERE u.side=$1 AND u.company_id=$2 AND u.advance_account_id IS NOT NULL GROUP BY 1),
			places AS (SELECT id FROM mine UNION SELECT $4::bigint WHERE $4::bigint<>0),
			books AS (SELECT l.account_id AS id,SUM(CASE $1 WHEN 'ar' THEN l.credit-l.debit ELSE l.debit-l.credit END) AS amount FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE e.company_id=$2 AND e.status='POSTED' AND e.date<=$3::date AND l.account_id IN (SELECT id FROM places) GROUP BY 1)
		SELECT a.code||' '||a.name,COALESCE(m.amount,0)::numeric(18,2)::text,COALESCE(b.amount,0)::numeric(18,2)::text,(COALESCE(b.amount,0)-COALESCE(m.amount,0))::numeric(18,2)::text
		FROM places p JOIN accounts a ON a.id=p.id LEFT JOIN mine m ON m.id=p.id LEFT JOIN books b ON b.id=p.id ORDER BY a.code`, side, companyID, day.Format(time.DateOnly), chosen)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Balance])
}

// Settings are what the accountant of a company chooses about advances.
type Settings struct {
	Revalued bool // at the end of a month, like money that is open
}

// Settings returns them.
func (s *Service) Settings(ctx context.Context, companyID int64) (set Settings, err error) {
	revalued, err := sqlc.New(s.pool).AdvancesRevalued(ctx, companyID)
	return Settings{Revalued: revalued}, err
}

// SetSettings stores them.
func (s *Service) SetSettings(ctx context.Context, companyID, actorID int64, set Settings) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := sqlc.New(tx).SetAdvancesRevalued(ctx, sqlc.SetAdvancesRevaluedParams{CompanyID: companyID, Revalued: set.Revalued, ChangedBy: actorID}); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "advance_settings.change", Entity: "company", EntityID: strconv.FormatInt(companyID, 10), Meta: map[string]any{"revalued": set.Revalued}})
	})
}

// Shown are the advances on the page of an invoice or an order.
type Shown struct {
	Path      string // of the pages of advances
	Advances  []Credit
	InvoiceID int64  // or zero for an order
	Draft     bool   // the invoice cannot use any yet
	Uses      bool   // the viewer may use them
	New       string // where the viewer records one for the order
}
