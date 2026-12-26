// Package banking keeps the bank accounts of a company: what goes in and out, transfers
// between them, and the statements of the bank.
package banking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Refusals. Each has a text for the user.
var (
	ErrNotFound      = errors.New("banking: not found")
	ErrInvalid       = errors.New("banking: entry is not valid")
	ErrAmount        = errors.New("banking: amount is not valid")
	ErrDate          = errors.New("banking: date is not valid")
	ErrLedger        = errors.New("banking: ledger account cannot be used")
	ErrSameAccount   = errors.New("banking: transfer to the same account")
	ErrReceived      = errors.New("banking: received amount is required")
	ErrBooked        = errors.New("banking: transaction is not waiting to be booked")
	ErrReconciled    = errors.New("banking: transaction is reconciled")
	ErrNotReconciled = errors.New("banking: transaction is not reconciled")
	ErrNotTheSame    = errors.New("banking: transactions are not the same money")
	ErrRecorded      = errors.New("banking: an entry of the same amount is recorded")
	ErrInactive      = errors.New("banking: account is not active")
	ErrWorthless     = errors.New("banking: amount is worth nothing in the ledger")
	ErrOneCurrency   = errors.New("banking: received amount differs in one currency")
	ErrExists        = errors.New("banking: bank account exists")
	ErrImportUsed    = errors.New("banking: rows of the import are in use")
	ErrNoRows        = errors.New("banking: no rows were chosen")
	ErrTwice         = errors.New("banking: already recorded")
)

func init() {
	for err, text := range map[error]string{
		ErrNotFound:      "Rekening atau transaksi tidak ditemukan di perusahaan ini / The account or transaction was not found in this company",
		ErrInvalid:       "Isian belum lengkap atau tidak sah / The entry is incomplete or not valid",
		ErrAmount:        "Masukkan jumlah dengan paling banyak dua desimal, misalnya 1250.50 / Enter an amount with at most two decimals, such as 1250.50",
		ErrDate:          "Masukkan tanggal / Enter the date",
		ErrLedger:        "Pilih akun buku besar yang aktif dari perusahaan ini; rekening bank memerlukan akun aset / Choose an active ledger account of this company; a bank account needs an asset account",
		ErrSameAccount:   "Pilih dua rekening yang berbeda / Choose two different accounts",
		ErrReceived:      "Mata uangnya berbeda; masukkan juga jumlah yang diterima / The currencies differ; enter the received amount as well",
		ErrBooked:        "Transaksi ini tidak menunggu pembukuan; muat ulang halaman / This transaction is not waiting to be booked; reload the page",
		ErrReconciled:    "Transaksi ini sudah dicocokkan / This transaction has been reconciled already",
		ErrNotReconciled: "Transaksi ini tidak sedang dicocokkan / This transaction is not reconciled",
		ErrRecorded:      "Di rekening ini sudah dicatat transaksi dengan jumlah yang sama: cocokkan mutasi ini dengannya, atau posting bila uangnya lain / A transaction of the same amount is recorded in this account: match this row with it, or post it if it is other money",
		ErrNotTheSame:    "Pilih transaksi yang sudah dicatat di rekening ini dengan jumlah yang sama; muat ulang halaman / Choose a transaction that was recorded in this account with the same amount; reload the page",
		ErrInactive:      "Rekening ini atau akun buku besarnya tidak aktif / This bank account or its ledger account is not active",
		ErrWorthless:     "Jumlah ini bernilai nol dalam mata uang perusahaan, jadi tidak dapat dijurnal / This amount is worth nothing in the currency of the company, so it cannot be posted",
		ErrOneCurrency:   "Mata uangnya sama; kosongkan jumlah yang diterima, dan catat biaya bank sebagai transaksi sendiri / The currency is the same; leave the received amount empty and record bank charges as a transaction of their own",
		ErrExists:        "Rekening dengan nama dan nomor ini sudah ada / A bank account with this name and number exists already",
		ErrImportUsed:    "Impor ini tidak dapat dibatalkan: sebagian barisnya sudah dijurnal atau dicocokkan, atau berasal dari umpan bank / This import cannot be undone: some of its rows have been posted or matched, or it came from a bank feed",
		ErrNoRows:        "Pilih setidaknya satu baris / Choose at least one row",
		ErrTwice:         "Transaksi ini sudah dicatat / This transaction has been recorded already",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// Ledger posts journals in a transaction of the caller.
type Ledger interface {
	PostJournalInTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error)
	ReverseSourceInTx(ctx context.Context, tx pgx.Tx, in journals.SourceReversal) (journals.JournalEntry, error)
}

// Rates finds the exchange rate of a day.
type Rates interface {
	Resolve(ctx context.Context, base, quote string, date time.Time) (fx.FXQuote, error)
}

// BankAccount is an account at a bank. Its amounts are in its own currency.
type BankAccount struct {
	ID             int64
	CompanyID      int64
	Name           string
	AccountNumber  string
	Currency       string
	GLAccountID    int64
	GLAccount      string // code and name
	InitialBalance string
	IsActive       bool
	LedgerActive   bool
}

// usable reports whether money can be recorded in the account.
func (a BankAccount) usable() error {
	if a.IsActive && a.LedgerActive {
		return nil
	}
	return ErrInactive
}

// Summary is an account with what is on it, and the part that no journal knows of yet.
type Summary struct {
	Account  BankAccount
	Balance  string
	Unbooked string
	Waiting  int
}

// Transaction is what went in, or out when the amount is negative.
type Transaction struct {
	ID          uuid.UUID
	Date        time.Time
	Amount      string
	Out         bool
	Description string
	Reference   string
	Status      string
	JournalID   *int64
	Balance     string // of the account after it
	Same        []Same // recorded entries that a waiting row of a statement can be
}

// Same is an entry that was recorded here before the bank reported it.
type Same struct {
	ID          uuid.UUID
	Date        time.Time
	Description string
}

// Matched reports that the money is counted with an entry that was recorded before.
func (t Transaction) Matched() bool { return t.Status == statusMatched }

// Waiting reports that no journal knows of the transaction yet.
func (t Transaction) Waiting() bool { return t.JournalID == nil && t.Status == "PENDING" }

// Actor is who does something, in the company of their session.
type Actor struct{ UserID, CompanyID int64 }

// Service keeps bank accounts.
type Service struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	ledger Ledger
	rates  Rates
	audit  *shared.AuditLogger
}

// NewService returns a service. One without a ledger, as in the worker, only imports
// statements.
func NewService(pool *pgxpool.Pool, logger *slog.Logger, ledger Ledger, rates Rates) *Service {
	return &Service{pool: pool, logger: logger, ledger: ledger, rates: rates, audit: shared.NewAuditLogger(pool)}
}

func (s *Service) record(ctx context.Context, tx pgx.Tx, actor Actor, action, entity, id string, meta map[string]any) error {
	meta["company_id"] = actor.CompanyID
	return s.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: actor.UserID, Action: action, Entity: entity, EntityID: id, Meta: meta})
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

const accountColumns = `b.id,b.company_id,b.name,b.account_number,b.currency,b.gl_account_id,a.code||' '||a.name,b.initial_balance::text,b.is_active,a.is_active`

// Account returns a bank account of a company.
func (s *Service) Account(ctx context.Context, company, id int64) (BankAccount, error) {
	return account(ctx, s.pool, company, id)
}

func account(ctx context.Context, db querier, company, id int64) (BankAccount, error) {
	rows, err := db.Query(ctx, `SELECT `+accountColumns+` FROM bank_accounts b JOIN accounts a ON a.id=b.gl_account_id WHERE b.company_id=$1 AND b.id=$2`, company, id)
	if err != nil {
		return BankAccount{}, err
	}
	found, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[BankAccount])
	if errors.Is(err, pgx.ErrNoRows) {
		return found, ErrNotFound
	}
	return found, err
}

// statusMatched is the state of a row of a statement whose money another transaction of
// the account counts already. The row is kept, so that a second import knows it.
const statusMatched = "MATCHED"

const waiting = `t.status='PENDING' AND t.gl_journal_id IS NULL`

// Accounts lists the bank accounts of a company with their balances.
func (s *Service) Accounts(ctx context.Context, company, only int64) ([]Summary, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+accountColumns+`,(b.initial_balance+COALESCE(m.total,0))::text,COALESCE(m.unbooked,0)::text,COALESCE(m.waiting,0)::int
		FROM bank_accounts b JOIN accounts a ON a.id=b.gl_account_id
		LEFT JOIN LATERAL (SELECT SUM(t.amount) FILTER (WHERE t.status<>'MATCHED') AS total,SUM(t.amount) FILTER (WHERE `+waiting+`) AS unbooked,COUNT(*) FILTER (WHERE `+waiting+`) AS waiting FROM bank_transactions t WHERE t.bank_account_id=b.id) m ON TRUE
		WHERE b.company_id=$1 AND ($2::bigint=0 OR b.id=$2) ORDER BY b.name,b.id`, company, only)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Summary, error) {
		var s Summary
		a := &s.Account
		err := row.Scan(&a.ID, &a.CompanyID, &a.Name, &a.AccountNumber, &a.Currency, &a.GLAccountID, &a.GLAccount, &a.InitialBalance, &a.IsActive, &a.LedgerActive, &s.Balance, &s.Unbooked, &s.Waiting)
		return s, err
	})
}

const pageSize = 100

// Transactions returns one page of an account, newest first, and whether there are more.
func (s *Service) Transactions(ctx context.Context, account BankAccount, page int) ([]Transaction, bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,date::timestamptz,amount::text,amount<0,description,COALESCE(reference,''),status,gl_journal_id,balance::text FROM (
			SELECT t.*,$2::numeric+COALESCE(SUM(t.amount) FILTER (WHERE t.status<>'MATCHED') OVER (ORDER BY t.date,t.created_at,t.id),0) AS balance FROM bank_transactions t WHERE t.bank_account_id=$1) t
		ORDER BY date DESC,created_at DESC,id DESC LIMIT $3 OFFSET $4`, account.ID, account.InitialBalance, pageSize+1, (page-1)*pageSize)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (t Transaction, err error) {
		err = row.Scan(&t.ID, &t.Date, &t.Amount, &t.Out, &t.Description, &t.Reference, &t.Status, &t.JournalID, &t.Balance)
		return t, err
	})
	if err != nil {
		return nil, false, err
	}
	more := len(list) > pageSize
	if more {
		list = list[:pageSize]
	}
	return list, more, s.findSame(ctx, account.ID, list)
}

// sameMoney is the condition that r, which the account counts already, can be the waiting
// row t of a statement: a bank reports a payment some days before or after it was entered.
// r waits for nothing itself, and is the same as no other row.
const sameMoney = `r.bank_account_id=t.bank_account_id AND r.id<>t.id AND r.amount=t.amount AND r.date BETWEEN t.date-31 AND t.date+31
	AND r.status IN ('PENDING','CLEARED','RECONCILED') AND (r.status<>'PENDING' OR r.gl_journal_id IS NOT NULL)
	AND NOT EXISTS (SELECT 1 FROM bank_transactions other WHERE other.same_as=r.id)`

func (s *Service) findSame(ctx context.Context, account int64, list []Transaction) error {
	places, ids := map[uuid.UUID]int{}, []uuid.UUID{}
	for i, t := range list {
		if t.Waiting() {
			places[t.ID], ids = i, append(ids, t.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	rows, err := s.pool.Query(ctx, `SELECT t.id,r.id,r.date::timestamptz,r.description FROM bank_transactions t
		CROSS JOIN LATERAL (SELECT r.id,r.date,r.description FROM bank_transactions r WHERE `+sameMoney+` ORDER BY ABS(r.date-t.date),r.created_at,r.id LIMIT 10) r
		WHERE t.bank_account_id=$1 AND t.id=ANY($2)`, account, ids)
	if err != nil {
		return err
	}
	var id uuid.UUID
	var same Same
	_, err = pgx.ForEachRow(rows, []any{&id, &same.ID, &same.Date, &same.Description}, func() error {
		t := &list[places[id]]
		t.Same = append(t.Same, same)
		return nil
	})
	return err
}

// LedgerAccount can be chosen in a form.
type LedgerAccount struct {
	ID         int64
	Code, Name string
	Asset      bool
}

const usable = `(a.company_id IS NULL OR a.company_id=$1) AND a.is_active`

// LedgerAccounts lists the accounts of the ledger that take postings.
func (s *Service) LedgerAccounts(ctx context.Context, company int64) ([]LedgerAccount, error) {
	rows, err := s.pool.Query(ctx, `SELECT a.id,a.code,a.name,a.type='ASSET' FROM accounts a WHERE `+usable+` ORDER BY a.code`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[LedgerAccount])
}

func mayPost(ctx context.Context, db querier, company, ledgerAccount int64, asset bool) error {
	var may bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a WHERE a.id=$2 AND `+usable+` AND (NOT $3 OR a.type='ASSET'))`, company, ledgerAccount, asset).Scan(&may)
	if err == nil && !may {
		return ErrLedger
	}
	return err
}

var largest = fx.MustDecimal("9999999999999.99") // NUMERIC(15,2)

// amountOf reads an amount with at most two decimals.
func amountOf(text string) (fx.Decimal, error) {
	text, err := shared.ParseAmountText(text)
	if err != nil {
		return fx.Decimal{}, ErrAmount
	}
	if _, decimals, _ := strings.Cut(text, "."); len(decimals) > 2 {
		return fx.Decimal{}, ErrAmount
	}
	value, err := fx.ParseDecimal(text)
	if err != nil || value.Cmp(largest) > 0 || value.Cmp(fx.Decimal{}.Sub(largest)) < 0 {
		return fx.Decimal{}, ErrAmount
	}
	return value, nil
}

func negative(value fx.Decimal) fx.Decimal { return fx.Decimal{}.Sub(value) }

// NewAccount is a bank account to be added.
type NewAccount struct {
	Name, AccountNumber, Currency, InitialBalance string
	GLAccountID                                   int64
}

// CreateAccount adds a bank account. The opening balance is not posted: the ledger has
// it from its own opening entry.
func (s *Service) CreateAccount(ctx context.Context, actor Actor, in NewAccount) (int64, error) {
	in.Name, in.AccountNumber, in.Currency = strings.TrimSpace(in.Name), strings.TrimSpace(in.AccountNumber), strings.ToUpper(strings.TrimSpace(in.Currency))
	if in.Name == "" || in.AccountNumber == "" || len(in.Name) > 200 || len(in.AccountNumber) > 100 || len(in.Currency) != 3 || strings.Trim(in.Currency, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
		return 0, ErrInvalid
	}
	opening := fx.Decimal{}
	if strings.TrimSpace(in.InitialBalance) != "" {
		var err error
		if opening, err = amountOf(in.InitialBalance); err != nil {
			return 0, err
		}
	}
	var id int64
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := mayPost(ctx, tx, actor.CompanyID, in.GLAccountID, true); err != nil {
			return err
		}
		// One at a time, or a double click would add the account twice.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, actor.CompanyID); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_accounts WHERE company_id=$1 AND LOWER(name)=LOWER($2) AND account_number=$3 AND currency=$4)`, actor.CompanyID, in.Name, in.AccountNumber, in.Currency).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrExists
		}
		if err := tx.QueryRow(ctx, `INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id,initial_balance,is_active) VALUES($1,$2,$3,$4,$5,$6::numeric,TRUE) RETURNING id`,
			actor.CompanyID, in.Name, in.AccountNumber, in.Currency, in.GLAccountID, opening.String()).Scan(&id); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_account.created", "bank_account", strconv.FormatInt(id, 10), map[string]any{"name": in.Name, "currency": in.Currency, "gl_account_id": in.GLAccountID})
	})
	return id, err
}

// Entry is money that went into an account, or out of it when Amount is negative.
type Entry struct {
	Request                uuid.UUID // of the form, so that it counts once
	Date                   time.Time
	Amount                 string
	Received               string // of a transfer into another currency
	Description, Reference string
	Contra                 int64 // the other side in the ledger
	From, To               int64 // of a transfer
}

// OpenPeriod returns the ledger period of a date, unless the company has closed it or nobody keeps it.
func OpenPeriod(ctx context.Context, db querier, company int64, date time.Time) (int64, error) {
	var period int64
	err := db.QueryRow(ctx, `SELECT p.id FROM periods p WHERE p.id=ledger_period_of($1,$2::date) AND ledger_period_status(p.id,ARRAY[$1::bigint])='OPEN' AND ledger_period_kept(p.id)`, company, date).Scan(&period)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, accountingshared.ErrInvalidPeriod
	}
	return period, err
}

// rate returns what one unit of a currency is worth in that of the company on a day.
func (s *Service) rate(ctx context.Context, company int64, currency string, date time.Time) (fx.Decimal, error) {
	var base string
	if err := s.pool.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, company).Scan(&base); err != nil {
		return fx.Decimal{}, err
	}
	if base == currency {
		return fx.MustDecimal("1"), nil
	}
	if s.rates == nil {
		return fx.Decimal{}, fx.ErrRateNotFound
	}
	quote, err := s.rates.Resolve(ctx, base, currency, date)
	return quote.Rate, err
}

// inBase returns what an amount is worth in the currency of the company on a day.
func (s *Service) inBase(ctx context.Context, company int64, currency string, amount fx.Decimal, date time.Time) (fx.Decimal, error) {
	rate, err := s.rate(ctx, company, currency, date)
	return amount.Mul(rate).Round(2), err
}

// post moves base, which is positive, from one ledger account to another.
func (s *Service) post(ctx context.Context, tx pgx.Tx, actor Actor, module string, source uuid.UUID, date time.Time, memo string, debit, credit int64, base fx.Decimal) (*int64, error) {
	if s.ledger == nil {
		return nil, errors.New("banking: no ledger")
	}
	if base.Cmp(fx.Decimal{}) <= 0 {
		return nil, ErrWorthless
	}
	period, err := OpenPeriod(ctx, tx, actor.CompanyID, date)
	if err != nil {
		return nil, err
	}
	entry, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: actor.CompanyID, PeriodID: period, Date: date, SourceModule: module, SourceID: source, Memo: memo, PostedBy: actor.UserID, OpenPeriodOnly: true,
		Lines: []journals.PostingLineInput{{AccountID: debit, DebitDecimal: base}, {AccountID: credit, CreditDecimal: base}}})
	if errors.Is(err, accountingshared.ErrSourceAlreadyLinked) {
		return nil, ErrTwice
	}
	return &entry.ID, err
}

const (
	moduleEntry    = "FINANCE.BANKING"
	moduleTransfer = "FINANCE.BANKING.TRANSFER"
)

// sides returns the accounts to debit and credit for money that went into the bank, or
// out of it.
func sides(bank, contra int64, out bool) (debit, credit int64) {
	if out {
		return contra, bank
	}
	return bank, contra
}

func positive(value fx.Decimal) fx.Decimal {
	if value.Cmp(fx.Decimal{}) < 0 {
		return negative(value)
	}
	return value
}

func (in *Entry) check() error {
	in.Description, in.Reference = strings.TrimSpace(in.Description), strings.TrimSpace(in.Reference)
	switch {
	case in.Date.IsZero():
		return ErrDate
	case in.Description == "" || len(in.Description) > 500 || len(in.Reference) > 200:
		return ErrInvalid
	}
	if in.Request == uuid.Nil {
		in.Request = uuid.New()
	}
	return nil
}

func insert(ctx context.Context, tx pgx.Tx, id uuid.UUID, account int64, in Entry, amount fx.Decimal, description string, journal *int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO bank_transactions(id,bank_account_id,date,amount,description,reference,status,gl_journal_id) VALUES($1,$2,$3,$4::numeric,$5,NULLIF($6,''),'CLEARED',$7)`,
		id, account, in.Date, amount.String(), description, in.Reference, journal)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return ErrTwice
	}
	return err
}

// Record books money that went in or out of an account, with its journal.
func (s *Service) Record(ctx context.Context, actor Actor, accountID int64, in Entry) error {
	if err := in.check(); err != nil {
		return err
	}
	amount, err := amountOf(in.Amount)
	if err != nil || amount.IsZero() {
		return ErrAmount
	}
	bank, err := account(ctx, s.pool, actor.CompanyID, accountID)
	if err != nil {
		return err
	}
	if err := bank.usable(); err != nil {
		return err
	}
	base, err := s.inBase(ctx, actor.CompanyID, bank.Currency, positive(amount), in.Date)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := mayPost(ctx, tx, actor.CompanyID, in.Contra, false); err != nil {
			return err
		}
		if in.Contra == bank.GLAccountID {
			return ErrLedger
		}
		debit, credit := sides(bank.GLAccountID, in.Contra, amount.Cmp(fx.Decimal{}) < 0)
		journal, err := s.post(ctx, tx, actor, moduleEntry, in.Request, in.Date, in.Description, debit, credit, base)
		if err != nil {
			return err
		}
		if err := insert(ctx, tx, in.Request, bank.ID, in, amount, in.Description, journal); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_transaction.recorded", "bank_transaction", in.Request.String(), map[string]any{"bank_account_id": bank.ID, "amount": amount.String(), "journal_id": journal})
	})
}

// Transfer moves money between two accounts of the company, with one journal.
func (s *Service) Transfer(ctx context.Context, actor Actor, in Entry) error {
	if err := in.check(); err != nil {
		return err
	}
	if in.From == in.To {
		return ErrSameAccount
	}
	sent, err := amountOf(in.Amount)
	if err != nil || sent.Cmp(fx.Decimal{}) <= 0 {
		return ErrAmount
	}
	from, err := account(ctx, s.pool, actor.CompanyID, in.From)
	if err != nil {
		return err
	}
	to, err := account(ctx, s.pool, actor.CompanyID, in.To)
	if err != nil {
		return err
	}
	if err := errors.Join(from.usable(), to.usable()); err != nil {
		return ErrInactive
	}
	received := sent
	if strings.TrimSpace(in.Received) != "" {
		if received, err = amountOf(in.Received); err != nil || received.Cmp(fx.Decimal{}) <= 0 {
			return ErrAmount
		}
		if from.Currency == to.Currency && received.Cmp(sent) != 0 {
			return ErrOneCurrency
		}
	} else if from.Currency != to.Currency {
		return ErrReceived
	}
	// The side in the currency of the company says what the transfer is worth. When
	// both are foreign, what was sent does, at the rate of the day.
	var worth fx.Decimal
	var base string
	if err := s.pool.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, actor.CompanyID).Scan(&base); err != nil {
		return err
	}
	if to.Currency == base {
		worth = received
	} else if worth, err = s.inBase(ctx, actor.CompanyID, from.Currency, sent, in.Date); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Two accounts of the bank can share one of the ledger, which then has nothing
		// to move.
		var journal *int64
		if from.GLAccountID != to.GLAccountID {
			if journal, err = s.post(ctx, tx, actor, moduleTransfer, in.Request, in.Date, in.Description, to.GLAccountID, from.GLAccountID, worth); err != nil {
				return err
			}
		} else if _, err := OpenPeriod(ctx, tx, actor.CompanyID, in.Date); err != nil {
			return err
		}
		if err := insert(ctx, tx, in.Request, from.ID, in, negative(sent), fmt.Sprintf("Transfer to %s: %s", to.Name, in.Description), journal); err != nil {
			return err
		}
		if err := insert(ctx, tx, uuid.NewSHA1(in.Request, []byte("received")), to.ID, in, received, fmt.Sprintf("Transfer from %s: %s", from.Name, in.Description), journal); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_transaction.transferred", "bank_transaction", in.Request.String(), map[string]any{"from": from.ID, "to": to.ID, "sent": sent.String(), "received": received.String(), "journal_id": journal})
	})
}

// lockTransaction reads a transaction of the company for a change.
func lockTransaction(ctx context.Context, tx pgx.Tx, company int64, id uuid.UUID) (t Transaction, bank BankAccount, err error) {
	err = tx.QueryRow(ctx, `SELECT t.id,t.bank_account_id,t.date::timestamptz,t.amount::text,t.description,t.status,t.gl_journal_id FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1 AND t.id=$2 FOR UPDATE OF t`, company, id).
		Scan(&t.ID, &bank.ID, &t.Date, &t.Amount, &t.Description, &t.Status, &t.JournalID)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, bank, ErrNotFound
	}
	if err != nil {
		return t, bank, err
	}
	bank, err = account(ctx, tx, company, bank.ID)
	return t, bank, err
}

// Book posts a journal for each of some transactions that came with a statement, with the
// same account on the other side: all of them or none.
func (s *Service) Book(ctx context.Context, actor Actor, accountID int64, ids []uuid.UUID, contra int64) error {
	bank, err := account(ctx, s.pool, actor.CompanyID, accountID)
	if err != nil {
		return err
	}
	if err := bank.usable(); err != nil {
		return err
	}
	if len(ids) == 0 || len(ids) > pageSize {
		return ErrNoRows
	}
	// The rates are read before anything is locked.
	rows, err := s.pool.Query(ctx, `SELECT DISTINCT date::timestamptz FROM bank_transactions WHERE bank_account_id=$1 AND id=ANY($2)`, bank.ID, ids)
	if err != nil {
		return err
	}
	days, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	if err != nil {
		return err
	}
	rates := map[string]fx.Decimal{}
	for _, day := range days {
		if rates[day.Format(time.DateOnly)], err = s.rate(ctx, actor.CompanyID, bank.Currency, day); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT id,date::timestamptz,amount::text,description,status,gl_journal_id FROM bank_transactions WHERE bank_account_id=$1 AND id=ANY($2) ORDER BY id FOR UPDATE`, bank.ID, ids)
		if err != nil {
			return err
		}
		waiting, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (t Transaction, err error) {
			err = row.Scan(&t.ID, &t.Date, &t.Amount, &t.Description, &t.Status, &t.JournalID)
			return t, err
		})
		if err != nil {
			return err
		}
		if len(waiting) != len(ids) || slices.ContainsFunc(waiting, func(t Transaction) bool { return !t.Waiting() }) {
			return ErrBooked
		}
		if err := mayPost(ctx, tx, actor.CompanyID, contra, false); err != nil {
			return err
		}
		if contra == bank.GLAccountID {
			return ErrLedger
		}
		// Posting locks the accounting period, so everybody takes them in one order.
		slices.SortStableFunc(waiting, func(a, b Transaction) int { return a.Date.Compare(b.Date) })
		for _, t := range waiting {
			amount, err := amountOf(t.Amount)
			if err != nil {
				return err
			}
			rate, known := rates[t.Date.Format(time.DateOnly)]
			if !known {
				return ErrBooked // its date changed meanwhile
			}
			debit, credit := sides(bank.GLAccountID, contra, amount.Cmp(fx.Decimal{}) < 0)
			journal, err := s.post(ctx, tx, actor, moduleEntry, t.ID, t.Date, t.Description, debit, credit, positive(amount).Mul(rate).Round(2))
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE bank_transactions SET status='CLEARED',gl_journal_id=$2,updated_at=NOW() WHERE id=$1`, t.ID, journal); err != nil {
				return err
			}
			if err := s.record(ctx, tx, actor, "bank_transaction.booked", "bank_transaction", t.ID.String(), map[string]any{"contra_account_id": contra, "journal_id": journal}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Reconcile marks a transaction as found on the statement of the bank and in the ledger.
// It keeps its journal; one without a journal is in the ledger through another document.
// When a row of a statement is the same money as an entry that was recorded here before,
// that entry is reconciled, and the row no longer counts.
func (s *Service) Reconcile(ctx context.Context, actor Actor, id, sameAs uuid.UUID) (bankAccount int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if sameAs != uuid.Nil { // both, always in the same order
			if _, err := tx.Exec(ctx, `SELECT 1 FROM bank_transactions WHERE id=ANY($1) ORDER BY id FOR UPDATE`, []uuid.UUID{id, sameAs}); err != nil {
				return err
			}
		}
		t, bank, err := lockTransaction(ctx, tx, actor.CompanyID, id)
		if err != nil {
			return err
		}
		bankAccount = bank.ID
		if t.Status == "RECONCILED" {
			return ErrReconciled
		}
		if sameAs != uuid.Nil {
			return s.match(ctx, tx, actor, t, sameAs)
		}
		if t.Matched() {
			return ErrReconciled
		}
		if t.Waiting() { // by itself it would count next to the entry that recorded it; another row of a statement is other money
			var recorded bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_transactions t JOIN bank_transactions r ON `+sameMoney+` AND r.import_run_id IS NULL WHERE t.id=$1)`, id).Scan(&recorded); err != nil {
				return err
			}
			if recorded {
				return ErrRecorded
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE bank_transactions SET reconciled_from=status,status='RECONCILED',updated_at=NOW() WHERE id=$1`, id); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_transaction.reconciled", "bank_transaction", id.String(), map[string]any{"from": t.Status, "journal_id": t.JournalID})
	})
	return bankAccount, err
}

// match counts the money of a row of a statement with the entry that recorded it before.
func (s *Service) match(ctx context.Context, tx pgx.Tx, actor Actor, t Transaction, recorded uuid.UUID) error {
	if !t.Waiting() {
		return ErrBooked
	}
	done, err := tx.Exec(ctx, `UPDATE bank_transactions r SET reconciled_from=CASE WHEN r.status='RECONCILED' THEN r.reconciled_from ELSE r.status END,status='RECONCILED',updated_at=NOW() FROM bank_transactions t WHERE t.id=$1 AND r.id=$2 AND `+sameMoney, t.ID, recorded)
	if err != nil {
		return err
	}
	if done.RowsAffected() == 0 {
		return ErrNotTheSame
	}
	if _, err := tx.Exec(ctx, `UPDATE bank_transactions SET status=$2,same_as=$3,updated_at=NOW() WHERE id=$1`, t.ID, statusMatched, recorded); err != nil {
		return err
	}
	return s.record(ctx, tx, actor, "bank_transaction.matched", "bank_transaction", recorded.String(), map[string]any{"statement_row": t.ID.String(), "amount": t.Amount})
}

// before is the state of a reconciled transaction before that. One of an earlier release did not write it down: a row
// of a statement without a journal was waiting for one.
const before = `COALESCE(reconciled_from,CASE WHEN gl_journal_id IS NULL AND import_run_id IS NOT NULL THEN 'PENDING' ELSE 'CLEARED' END)`

// Unreconcile takes a reconciliation back. A row of a statement and the entry that it was counted with part again:
// the row waits, and the entry is as it was.
func (s *Service) Unreconcile(ctx context.Context, actor Actor, id uuid.UUID) (bankAccount int64, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bank_transactions WHERE id=$1 OR same_as=$1 OR id=(SELECT same_as FROM bank_transactions WHERE id=$1) ORDER BY id FOR UPDATE`, id); err != nil {
			return err
		}
		t, bank, err := lockTransaction(ctx, tx, actor.CompanyID, id)
		if err != nil {
			return err
		}
		bankAccount = bank.ID
		if t.Status != "RECONCILED" && !t.Matched() {
			return ErrNotReconciled
		}
		var row, entry *uuid.UUID
		if err := tx.QueryRow(ctx, `WITH pair AS (SELECT id,same_as FROM bank_transactions WHERE id=$1 OR same_as=$1),
				row AS (UPDATE bank_transactions SET status='PENDING',same_as=NULL,updated_at=NOW() WHERE id=(SELECT id FROM pair WHERE same_as IS NOT NULL) RETURNING id),
				entry AS (UPDATE bank_transactions SET status=`+before+`,reconciled_from=NULL,updated_at=NOW() WHERE id=COALESCE((SELECT same_as FROM pair WHERE same_as IS NOT NULL),$1) AND status='RECONCILED' RETURNING id)
			SELECT (SELECT id FROM row),(SELECT id FROM entry)`, id).Scan(&row, &entry); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_transaction.unreconciled", "bank_transaction", id.String(), map[string]any{"statement_row": row, "entry": entry})
	})
	return bankAccount, err
}
