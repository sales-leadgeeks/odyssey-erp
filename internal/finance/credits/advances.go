package credits

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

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
	ErrVATChoice  = errors.New("credits: VAT of the advance is not chosen")
	ErrVATOff     = errors.New("credits: advances of the company have no VAT")
	ErrVATBooks   = errors.New("credits: VAT needs books in rupiah and an account")
	ErrTaxNumber  = errors.New("credits: number of the tax invoice of the supplier")
	ErrPlan       = errors.New("credits: advance cannot be planned for the invoice")
	ErrPlanned    = errors.New("credits: planned advance cannot be used")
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
		ErrVATChoice:  "Pilih tarif PPN uang muka ini, atau tanpa PPN / Choose the VAT rate of this advance, or no VAT",
		ErrVATOff:     "Perusahaan tidak mencatat PPN atas uang muka pada tanggal itu; lihat Pilihan di daftar uang muka / The company records no VAT on advances of that day; see Choices in the list of advances",
		ErrVATBooks:   "PPN atas uang muka memerlukan pembukuan dalam rupiah dan akun PPN di Pemetaan akun / VAT on advances needs books in rupiah and the account for VAT under Account mappings",
		ErrTaxNumber:  "Isi nomor faktur pajak dari pemasok / Enter the number of the tax invoice of the supplier",
		ErrPlan:       "Uang muka hanya dapat direncanakan untuk draf faktur dari pihak dan mata uang yang sama / An advance can only be planned for an invoice in draft of the same party and currency",
		ErrPlanned:    "Uang muka yang direncanakan untuk faktur ini tidak dapat dipakai lagi seperti itu: sisanya, sisa faktur, atau PPN-nya kurang. Ubah rencananya pada halaman faktur, lalu posting lagi / An advance that was planned for this invoice cannot be used like that any more: too little is left of it, of the invoice, or of its VAT. Change the plan on the page of the invoice, and post again",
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
	VATRate                         string    // the id of a rate, "0" for none, empty if nobody has chosen
	TaxNumber                       string    // of the tax invoice that a supplier gave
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
	taxed, err := s.vatFor(ctx, side, companyID, base, in, amount, quote.Rate)
	if err != nil {
		return 0, err
	}
	if in.TaxNumber = strings.TrimSpace(in.TaxNumber); taxed.Base.IsZero() {
		in.TaxNumber = ""
	} else if side == Payable && in.TaxNumber == "" {
		return 0, ErrTaxNumber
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
		series, query := shared.CustomerAdvanceNumbers, `INSERT INTO ar_payments(number,customer_id,company_id,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,advance_account_id,sales_order_id,vat,vat_base,vat_account_id)
			VALUES($1,$2,$3,$4::numeric,$4::numeric,$5::numeric,$6::date,$7,$8,$9,$10,$11,$12::numeric,$13::date,$14,NOW(),NULLIF($15::bigint,0),$16,NULLIF($17::bigint,0),$18::numeric,$19::numeric,NULLIF($20::bigint,0)) RETURNING id`
		if side == Payable {
			party = `SELECT 1 FROM suppliers WHERE id=$1 AND (company_id=$2 OR company_id IS NULL) AND is_active FOR KEY SHARE`
			series, query = shared.SupplierAdvanceNumbers, `INSERT INTO ap_payments(number,supplier_id,company_id,amount,original_currency_amount,base_amount,paid_at,method,note,created_by,currency,base_currency,fx_rate,fx_rate_date,fx_rate_source,fx_rate_locked_at,bank_account_id,advance_account_id,purchase_order_id,vat,vat_base,vat_account_id,tax_number)
			VALUES($1,$2,$3,$4::numeric,$4::numeric,$5::numeric,$6::date,$7,$8,$9,$10,$11,$12::numeric,$13::date,$14,NOW(),NULLIF($15::bigint,0),$16,NULLIF($17::bigint,0),$18::numeric,$19::numeric,NULLIF($20::bigint,0),$21) RETURNING id`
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
		if err := s.taxMonth(ctx, tx, companyID, in.Day, taxed); err != nil {
			return err
		}
		var vatAccount int64
		if !taxed.Base.IsZero() {
			module, key := "AR", "ar.invoice.tax"
			if side == Payable {
				module, key = "AP", "ap.invoice.tax_input"
			}
			mapping, err := mappings.NewRepository(tx).Get(ctx, companyID, module, key)
			if errors.Is(err, acctshared.ErrMappingNotFound) {
				return ErrVATBooks
			}
			if err != nil {
				return err
			}
			vatAccount = mapping.AccountID
		}
		number, err := shared.NextDocumentNumber(ctx, tx, series, companyID, in.Day)
		if err != nil {
			return err
		}
		values := []any{number, in.PartyID, companyID, amount.String(), worth.String(), in.Day.Format(time.DateOnly), in.Method, strings.TrimSpace(in.Note), actorID, in.Currency, base,
			quote.Rate.String(), quote.RateDate.Format(time.DateOnly), quote.Source, in.BankAccountID, account, in.OrderID, taxed.Amount.String(), taxed.Base.String(), vatAccount}
		if side == Payable {
			values = append(values, in.TaxNumber)
		}
		if err := tx.QueryRow(ctx, query, values...).Scan(&id); err != nil {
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
		return audit(ctx, tx, side, companyID, actorID, "record", id, map[string]any{"payment": number, "advance": true, "party_id": in.PartyID, "order_id": in.OrderID, "amount": amount.String(), "currency": in.Currency, "fx_rate": quote.Rate.String(), "vat": taxed.Base.String(), "vat_rate_id": in.VATRate, "bank_row": in.Statement.String()})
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
		mover := Mover{Side: side}
		if _, err := tx.Exec(ctx, mover.sql(`SELECT 1 FROM {ar}_invoices WHERE id=$1 AND company_id=$2 FOR UPDATE`), invoiceID, companyID); err != nil {
			return err
		}
		var vatted bool
		if err := tx.QueryRow(ctx, mover.sql(`SELECT COALESCE(SUM(a.vat_base),0)<>0 FROM {ar}_payment_allocations a JOIN {ar}_payments p ON p.id=a.{ar}_payment_id WHERE p.id=$1 AND p.company_id=$2 AND a.{ar}_invoice_id=$3`), id, companyID, invoiceID).Scan(&vatted); err != nil {
			return err
		}
		if vatted {
			if err := unwritten(ctx, tx, side, companyID, invoiceID, ErrWritten); err != nil {
				return err
			}
		}
		return s.release(ctx, tx, side, companyID, actorID, id, invoiceID, note)
	})
}

// release is Release in a transaction that has locked the invoice, whatever its tax invoice says.
func (s *Service) release(ctx context.Context, tx pgx.Tx, side Side, companyID, actorID, id, invoiceID int64, note string) error {
	credit, _, err := free(ctx, tx, side, companyID, id)
	if err != nil {
		return err
	}
	if !credit.Advance {
		return ErrNotFound
	}
	mover := Mover{Side: side, Ledger: s.ledger, Tax: s.tax}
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
}

// OnlyAdvances says whether advances alone, and tax that was withheld, have settled an invoice, so that it can be voided.
func (s *Service) OnlyAdvances(ctx context.Context, side Side, companyID, invoiceID int64) (only bool, err error) {
	err = s.pool.QueryRow(ctx, Mover{Side: side}.sql(`SELECT COALESCE((SELECT i.status='PAID' AND i.opening_id IS NULL AND i.total<=(SELECT COALESCE(SUM(a.amount),0) FROM {ar}_payment_allocations a JOIN {ar}_payments p ON p.id=a.{ar}_payment_id WHERE a.{ar}_invoice_id=i.id AND (p.advance_account_id IS NOT NULL OR p.amount=0))
		FROM {ar}_invoices i WHERE i.id=$1 AND i.company_id=$2),FALSE)`), invoiceID, companyID).Scan(&only)
	return only, err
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
	rows, err := s.pool.Query(ctx, `WITH mine AS (SELECT u.advance_account_id AS id,SUM(ROUND(u.amount*u.rate,2)-u.vat_base) AS amount FROM unused_money($3::date) u WHERE u.side=$1 AND u.company_id=$2 AND u.advance_account_id IS NOT NULL GROUP BY 1),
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
	// From which day an advance of a customer or to a supplier has VAT of its own; nil for never.
	CustomerVAT, SupplierVAT *time.Time
}

// vatted reports whether advances of a side have VAT on a day.
func (s Settings) vatted(side Side, day time.Time) bool {
	from := s.CustomerVAT
	if side == Payable {
		from = s.SupplierVAT
	}
	return from != nil && from.Format(time.DateOnly) <= day.Format(time.DateOnly)
}

// VATRate is one that an advance can have on a day.
type VATRate struct {
	ID      int64
	Name    string
	Percent string // of the amount without it
}

// VATRates returns the reviewed rates of a day. None is in the program.
func (s *Service) VATRates(ctx context.Context, day time.Time) ([]VATRate, error) {
	rows, err := s.pool.Query(ctx, vatRates+` ORDER BY v.luxury_only,v.rate_bps DESC,v.id`, day.Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[VATRate])
}

const vatRates = `SELECT v.id,v.name,TRIM_SCALE(v.rate_bps::numeric*v.dpp_numerator/v.dpp_denominator/100)::text FROM tax_vat_rates v JOIN tax_rule_versions r ON r.id=v.rule_version_id
	WHERE r.reviewed_at IS NOT NULL AND r.effective_from<=$1::date AND (r.effective_to IS NULL OR r.effective_to>=$1::date) AND v.rate_bps>0`

// vatFor returns what of an amount is VAT: it is included, and in rupiah it is whole.
func (s *Service) vatFor(ctx context.Context, side Side, companyID int64, base string, in Advance, amount, rate fx.Decimal) (vat, error) {
	set, err := s.Settings(ctx, companyID)
	if err != nil {
		return vat{}, err
	}
	chosen, _ := strconv.ParseInt(in.VATRate, 10, 64)
	switch {
	case !set.vatted(side, in.Day) && chosen != 0:
		return vat{}, ErrVATOff
	case !set.vatted(side, in.Day):
		return vat{}, nil
	case in.VATRate == "":
		return vat{}, ErrVATChoice
	case chosen == 0:
		return vat{}, nil
	case base != "IDR":
		return vat{}, ErrVATBooks
	}
	var share string // of the amount with it
	err = s.pool.QueryRow(ctx, `SELECT (v.rate_bps::numeric*v.dpp_numerator/(v.rate_bps::numeric*v.dpp_numerator+10000*v.dpp_denominator))::text FROM tax_vat_rates v JOIN tax_rule_versions r ON r.id=v.rule_version_id
		WHERE v.id=$2 AND r.reviewed_at IS NOT NULL AND r.effective_from<=$1::date AND (r.effective_to IS NULL OR r.effective_to>=$1::date) AND v.rate_bps>0`, in.Day.Format(time.DateOnly), chosen).Scan(&share)
	if errors.Is(err, pgx.ErrNoRows) {
		return vat{}, ErrVATChoice
	}
	if err != nil {
		return vat{}, err
	}
	part, err := fx.ParseDecimal(share)
	if err != nil {
		return vat{}, err
	}
	taxed := vat{Amount: amount.Mul(part).Round(placesOf(in.Currency)), Base: amount.Mul(rate).Mul(part).Round(0)}
	if taxed.Base.IsZero() { // less than a rupiah
		return vat{}, nil
	}
	return taxed, nil
}

// Settings returns them.
func (s *Service) Settings(ctx context.Context, companyID int64) (set Settings, err error) {
	row, err := sqlc.New(s.pool).AdvanceSettings(ctx, companyID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Settings{}, nil
	}
	day := func(d pgtype.Date) *time.Time {
		if !d.Valid {
			return nil
		}
		return &d.Time
	}
	return Settings{Revalued: row.Revalued, CustomerVAT: day(row.CustomerVatFrom), SupplierVAT: day(row.SupplierVatFrom)}, err
}

// SetSettings stores them.
func (s *Service) SetSettings(ctx context.Context, companyID, actorID int64, set Settings) error {
	day := func(d *time.Time) (stored pgtype.Date, said string) {
		if d == nil {
			return stored, "never"
		}
		return pgtype.Date{Time: *d, Valid: true}, d.Format(time.DateOnly)
	}
	customers, customersFrom := day(set.CustomerVAT)
	suppliers, suppliersFrom := day(set.SupplierVAT)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := sqlc.New(tx).SetAdvanceSettings(ctx, sqlc.SetAdvanceSettingsParams{CompanyID: companyID, Revalued: set.Revalued, CustomerVatFrom: customers, SupplierVatFrom: suppliers, ChangedBy: actorID}); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "advance_settings.change", Entity: "company", EntityID: strconv.FormatInt(companyID, 10), Meta: map[string]any{"revalued": set.Revalued, "customer_vat_from": customersFrom, "supplier_vat_from": suppliersFrom}})
	})
}

// Shown are the advances on the page of an invoice or an order.
type Shown struct {
	Path      string // of the pages of advances
	Advances  []Credit
	Plans     []Plan // of an invoice in draft
	InvoiceID int64  // or zero for an order
	Draft     bool   // the invoice cannot use any yet
	Uses      bool   // the viewer may use them
	Settled   bool   // the invoice is paid with advances alone, and can be voided
	New       string // where the viewer records one for the order
}
