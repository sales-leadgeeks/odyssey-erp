// Package banking keeps the bank accounts of a company: what goes in and out, transfers
// between them, and the statements of the bank.
package banking

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
	ErrNotFound    = errors.New("banking: not found")
	ErrInvalid     = errors.New("banking: entry is not valid")
	ErrAmount      = errors.New("banking: amount is not valid")
	ErrDate        = errors.New("banking: date is not valid")
	ErrLedger      = errors.New("banking: ledger account cannot be used")
	ErrSameAccount = errors.New("banking: transfer to the same account")
	ErrReceived    = errors.New("banking: received amount is required")
	ErrBooked      = errors.New("banking: transaction is not waiting to be booked")
	ErrReconciled  = errors.New("banking: transaction is reconciled")
	ErrNotTheSame  = errors.New("banking: transactions are not the same money")
	ErrTwice       = errors.New("banking: already recorded")
)

func init() {
	for err, text := range map[error]string{
		ErrNotFound:    "Rekening atau transaksi tidak ditemukan di perusahaan ini / The account or transaction was not found in this company",
		ErrInvalid:     "Isian belum lengkap atau tidak sah / The entry is incomplete or not valid",
		ErrAmount:      "Masukkan jumlah dengan paling banyak dua desimal, misalnya 1250.50 / Enter an amount with at most two decimals, such as 1250.50",
		ErrDate:        "Masukkan tanggal / Enter the date",
		ErrLedger:      "Pilih akun buku besar yang aktif dari perusahaan ini; rekening bank memerlukan akun aset / Choose an active ledger account of this company; a bank account needs an asset account",
		ErrSameAccount: "Pilih dua rekening yang berbeda / Choose two different accounts",
		ErrReceived:    "Mata uangnya berbeda; masukkan juga jumlah yang diterima / The currencies differ; enter the received amount as well",
		ErrBooked:      "Transaksi ini tidak menunggu pembukuan; muat ulang halaman / This transaction is not waiting to be booked; reload the page",
		ErrReconciled:  "Transaksi ini sudah dicocokkan / This transaction has been reconciled already",
		ErrNotTheSame:  "Pilih transaksi yang sudah dicatat di rekening ini dengan jumlah yang sama; muat ulang halaman / Choose a transaction that was recorded in this account with the same amount; reload the page",
		ErrTwice:       "Transaksi ini sudah dicatat / This transaction has been recorded already",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// Ledger posts journals in a transaction of the caller.
type Ledger interface {
	PostJournalInTx(ctx context.Context, tx pgx.Tx, input journals.PostingInput) (journals.JournalEntry, error)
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

const accountColumns = `b.id,b.company_id,b.name,b.account_number,b.currency,b.gl_account_id,a.code||' '||a.name,b.initial_balance::text,b.is_active`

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
		err := row.Scan(&a.ID, &a.CompanyID, &a.Name, &a.AccountNumber, &a.Currency, &a.GLAccountID, &a.GLAccount, &a.InitialBalance, &a.IsActive, &s.Balance, &s.Unbooked, &s.Waiting)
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

// sameMoney is the condition that r, which was recorded here, can be the row t of a
// statement: a bank reports a payment some days before or after it was entered. A
// transfer between accounts that share a ledger account has no journal.
const sameMoney = `r.bank_account_id=t.bank_account_id AND r.id<>t.id AND r.amount=t.amount AND r.import_run_id IS NULL
	AND (r.status='CLEARED' OR r.status='PENDING' AND r.gl_journal_id IS NOT NULL) AND r.date BETWEEN t.date-31 AND t.date+31`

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

// OpenPeriod returns the open ledger period of a date. All companies share one calendar,
// whose rows only one of them can own.
func OpenPeriod(ctx context.Context, db querier, company int64, date time.Time) (int64, error) {
	var period int64
	err := db.QueryRow(ctx, `SELECT period_id FROM accounting_periods WHERE start_date<=$2 AND end_date>=$2 AND status='OPEN' ORDER BY (company_id IS NOT DISTINCT FROM $1) DESC,id DESC LIMIT 1`, company, date).Scan(&period)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, accountingshared.ErrInvalidPeriod
	}
	return period, err
}

// inBase returns what an amount is worth in the currency of the company on a day.
func (s *Service) inBase(ctx context.Context, company int64, currency string, amount fx.Decimal, date time.Time) (fx.Decimal, error) {
	var base string
	if err := s.pool.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, company).Scan(&base); err != nil {
		return amount, err
	}
	if base == currency {
		return amount, nil
	}
	if s.rates == nil {
		return amount, fx.ErrRateNotFound
	}
	quote, err := s.rates.Resolve(ctx, base, currency, date)
	if err != nil {
		return amount, err
	}
	return amount.Mul(quote.Rate).Round(2), nil
}

// post moves base, which is positive, from one ledger account to another.
func (s *Service) post(ctx context.Context, tx pgx.Tx, actor Actor, module string, source uuid.UUID, date time.Time, memo string, debit, credit int64, base fx.Decimal) (*int64, error) {
	if s.ledger == nil {
		return nil, errors.New("banking: no ledger")
	}
	period, err := OpenPeriod(ctx, tx, actor.CompanyID, date)
	if err != nil {
		return nil, err
	}
	company := actor.CompanyID
	entry, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{PeriodID: period, Date: date, SourceModule: module, SourceID: source, Memo: memo, PostedBy: actor.UserID, OpenPeriodOnly: true,
		Lines: []journals.PostingLineInput{{AccountID: debit, DebitDecimal: base, CompanyID: &company}, {AccountID: credit, CreditDecimal: base, CompanyID: &company}}})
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
	received := sent
	if from.Currency != to.Currency {
		if strings.TrimSpace(in.Received) == "" {
			return ErrReceived
		}
		if received, err = amountOf(in.Received); err != nil || received.Cmp(fx.Decimal{}) <= 0 {
			return ErrAmount
		}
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

// Book posts the journal of a transaction that came with a statement.
func (s *Service) Book(ctx context.Context, actor Actor, id uuid.UUID, contra int64) error {
	// The rate is read before anything is locked.
	var currency, amount string
	var date time.Time
	err := s.pool.QueryRow(ctx, `SELECT b.currency,ABS(t.amount)::text,t.date::timestamptz FROM bank_transactions t JOIN bank_accounts b ON b.id=t.bank_account_id WHERE b.company_id=$1 AND t.id=$2`, actor.CompanyID, id).Scan(&currency, &amount, &date)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	value, err := amountOf(amount)
	if err != nil {
		return err
	}
	base, err := s.inBase(ctx, actor.CompanyID, currency, value, date)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		t, bank, err := lockTransaction(ctx, tx, actor.CompanyID, id)
		if err != nil {
			return err
		}
		if !t.Waiting() {
			return ErrBooked
		}
		if err := mayPost(ctx, tx, actor.CompanyID, contra, false); err != nil {
			return err
		}
		if contra == bank.GLAccountID {
			return ErrLedger
		}
		debit, credit := sides(bank.GLAccountID, contra, strings.HasPrefix(t.Amount, "-"))
		journal, err := s.post(ctx, tx, actor, moduleEntry, t.ID, t.Date, t.Description, debit, credit, base)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bank_transactions SET status='CLEARED',gl_journal_id=$2,updated_at=NOW() WHERE id=$1`, id, journal); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_transaction.booked", "bank_transaction", id.String(), map[string]any{"contra_account_id": contra, "journal_id": journal})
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
		if _, err := tx.Exec(ctx, `UPDATE bank_transactions SET status='RECONCILED',updated_at=NOW() WHERE id=$1`, id); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "bank_transaction.reconciled", "bank_transaction", id.String(), map[string]any{"from": t.Status, "journal_id": t.JournalID})
	})
	return bankAccount, err
}

// isKnown is the condition that an account has a row of a statement: $1 is the account, $2
// the date, $3 the amount, $5 the reference, $7 the number of the bank and $8 the
// fingerprint. Rows that an earlier release imported from a CSV file have its reference as
// the number of the bank, whether or not the bank keeps it unique, or, without a
// reference, the fingerprint $9 of the amount as the file writes it.
const isKnown = `EXISTS (SELECT 1 FROM bank_transactions t WHERE t.bank_account_id=$1 AND (t.external_reference=NULLIF($7::text,'') OR t.fingerprint IN (NULLIF($8::text,''),NULLIF($9::text,''))
	OR $5::text<>'' AND t.external_reference=$5 AND t.date=$2 AND t.amount=$3::numeric))`

// Known says for each row of a statement whether the account has it already.
func (s *Service) Known(ctx context.Context, account BankAccount, entries []NormalizedStatementEntry) ([]bool, error) {
	batch := &pgx.Batch{}
	for _, entry := range entries {
		batch.Queue(`SELECT `+isKnown+` AND $4::text IS NOT NULL AND $6::bigint IS NOT NULL`, account.ID, entry.Date, entry.Amount.Amount.Amount, entry.Description, entry.Reference, int64(0), entry.External, entry.Fingerprint, entry.earlier)
	}
	known := make([]bool, len(entries))
	results := s.pool.SendBatch(ctx, batch)
	for i := range known {
		if err := results.QueryRow().Scan(&known[i]); err != nil {
			_ = results.Close()
			return nil, err
		}
	}
	return known, results.Close()
}

// match counts the money of a row of a statement with the entry that recorded it before.
func (s *Service) match(ctx context.Context, tx pgx.Tx, actor Actor, t Transaction, recorded uuid.UUID) error {
	if !t.Waiting() {
		return ErrBooked
	}
	done, err := tx.Exec(ctx, `UPDATE bank_transactions r SET status='RECONCILED',updated_at=NOW() FROM bank_transactions t WHERE t.id=$1 AND r.id=$2 AND `+sameMoney, t.ID, recorded)
	if err != nil {
		return err
	}
	if done.RowsAffected() == 0 {
		return ErrNotTheSame
	}
	if _, err := tx.Exec(ctx, `UPDATE bank_transactions SET status=$2,skip_reason=$3,updated_at=NOW() WHERE id=$1`, t.ID, statusMatched, "same as "+recorded.String()); err != nil {
		return err
	}
	return s.record(ctx, tx, actor, "bank_transaction.matched", "bank_transaction", recorded.String(), map[string]any{"statement_row": t.ID.String(), "amount": t.Amount})
}

// ImportResult says how many rows of a statement were new.
type ImportResult struct {
	Imported int
	Skipped  int
}

// ImportStatement records the rows of a statement that are not known yet, all or none.
// They wait until somebody books or reconciles them. actor is nobody for a feed.
func (s *Service) ImportStatement(ctx context.Context, account BankAccount, entries []NormalizedStatementEntry, filename string, contentHash string) (ImportResult, error) {
	return s.importAs(ctx, nil, account, entries, filename, contentHash)
}

func (s *Service) importAs(ctx context.Context, user *int64, account BankAccount, entries []NormalizedStatementEntry, filename string, contentHash string) (ImportResult, error) {
	var result ImportResult
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One import of an account at a time, or two of the same file would meet.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM bank_accounts WHERE id=$1 FOR NO KEY UPDATE`, account.ID); err != nil {
			return err
		}
		var run, statement int64
		if err := tx.QueryRow(ctx, `INSERT INTO statement_import_runs(company_id,bank_account_id,filename,content_hash,imported_by) VALUES($1,$2,$3,$4,$5) RETURNING id`, account.CompanyID, account.ID, filename, contentHash, user).Scan(&run); err != nil {
			return err
		}
		last := time.Now()
		for i, entry := range entries {
			if i == 0 || entry.Date.After(last) {
				last = entry.Date
			}
		}
		for _, entry := range entries {
			amount := entry.Amount.Amount.Amount
			done, err := tx.Exec(ctx, `INSERT INTO bank_transactions(id,bank_account_id,date,amount,description,reference,status,import_run_id,external_reference,fingerprint)
				SELECT gen_random_uuid(),$1,$2,$3::numeric,$4,NULLIF($5,''),'PENDING',$6,NULLIF($7,''),NULLIF($8,'') WHERE NOT `+isKnown+` ON CONFLICT DO NOTHING`,
				account.ID, entry.Date, amount, entry.Description, entry.Reference, run, entry.External, entry.Fingerprint, entry.earlier)
			if err != nil {
				return err
			}
			if done.RowsAffected() == 0 {
				result.Skipped++
				continue
			}
			if statement == 0 {
				if err := tx.QueryRow(ctx, `INSERT INTO bank_statements(bank_account_id,statement_date,status) VALUES($1,$2,'DRAFT') RETURNING id`, account.ID, last).Scan(&statement); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO bank_statement_lines(statement_id,trx_date,description,amount,reference_number,status) VALUES($1,$2,$3,$4::numeric,NULLIF(LEFT($5,100),''),'UNMATCHED')`, statement, entry.Date, entry.Description, amount, entry.Reference); err != nil {
				return err
			}
			result.Imported++
		}
		if user == nil {
			return nil
		}
		return s.record(ctx, tx, Actor{UserID: *user, CompanyID: account.CompanyID}, "bank_statement.imported", "bank_account", strconv.FormatInt(account.ID, 10), map[string]any{"filename": filename, "imported": result.Imported, "skipped": result.Skipped})
	})
	if err != nil {
		return ImportResult{}, fmt.Errorf("import statement: %w", err)
	}
	return result, nil
}
