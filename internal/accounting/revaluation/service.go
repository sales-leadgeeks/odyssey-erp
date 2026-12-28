// Package revaluation values what is open in foreign currencies at the end of a month: invoices of customers and
// suppliers, money of payments that settles none, and what is on bank accounts. The difference to what the ledger
// carries is posted on the last day of the month. For documents it is taken back on the next, so that payments go on from
// the original rates. Money in the bank has no original rate: it goes on from its value of that day.
package revaluation

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Errors of the service.
var (
	ErrNotFound = errors.New("revaluation: month or run not found")
	ErrPosted   = errors.New("revaluation: month has been revalued")
	ErrNothing  = errors.New("revaluation: nothing is open in a foreign currency")
	ErrUndone   = errors.New("revaluation: run was undone")
	ErrReason   = errors.New("revaluation: reason required")
	ErrMonths   = errors.New("revaluation: month or the next one is closed")
	ErrChanged  = errors.New("revaluation: what is open has changed meanwhile")
)

func init() {
	for err, message := range map[error]string{
		ErrNotFound: "Bulan atau revaluasi ini tidak ada, atau bulannya belum berakhir / There is no such month or revaluation, or the month is not over",
		ErrPosted:   "Bulan ini sudah direvaluasi; batalkan dahulu untuk mengulanginya / This month has been revalued; undo that first to repeat it",
		ErrNothing:  "Tidak ada yang terbuka dalam valuta asing pada akhir bulan itu / Nothing was open in a foreign currency at the end of that month",
		ErrUndone:   "Revaluasi ini sudah dibatalkan / This revaluation has been undone",
		ErrChanged:  "Sementara itu ada dokumen baru dalam mata uang lain; coba lagi / Meanwhile there is a document in another currency; try again",
		ErrReason:   "Tulis alasannya / Give a reason",
		ErrMonths:   "Bulan itu dan bulan berikutnya harus ada dan terbuka: jurnalnya dibuat pada hari terakhir dan dibalik pada hari berikutnya / That month and the next one have to exist and be open: the journal is of the last day, and is reversed on the next",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Kind is what is valued.
type Kind string

// Invoices, unused money of payments, advances if the company revalues them, and bank accounts that share an account of the
// ledger.
const (
	ARInvoice Kind = "AR_INVOICE"
	APInvoice Kind = "AP_INVOICE"
	ARCredit  Kind = "AR_CREDIT"
	APCredit  Kind = "AP_CREDIT"
	Bank      Kind = "BANK"
	ARAdvance Kind = "AR_ADVANCE"
	APAdvance Kind = "AP_ADVANCE"
)

// Owed reports what the company owes, and loses on when its currency goes up.
func (k Kind) Owed() bool { return k == APInvoice || k == ARCredit || k == ARAdvance }

// Line is a document that was open at the end of the month.
type Line struct {
	Kind       Kind
	DocumentID int64
	Number     string
	Party      string
	Currency   string
	Amount     fx.Decimal // open, in its currency
	Carried    fx.Decimal // what the ledger has for it
	Rate       fx.Decimal
	RateDate   time.Time
	RateSource string
	Value      fx.Decimal // at that rate
	Unrated    bool       // nobody knows what it was worth, see Reason
	Reason     string     // RATE: an earlier release did not record its rate. SHARED, BY_HAND, OPENING: of a bank account, see Open
	Account    int64      // of the ledger, for a bank account or an advance
}

// Difference is what the company gains, or loses below zero.
func (l Line) Difference() fx.Decimal {
	if l.Kind.Owed() {
		return l.Carried.Sub(l.Value)
	}
	return l.Value.Sub(l.Carried)
}

// Valuation is what was open, and what it means for the company.
type Valuation struct {
	Lines      []Line
	Unrated    []Line     // left out
	Gain, Loss fx.Decimal // both above zero
}

func (v *Valuation) add(line Line) {
	v.Lines = append(v.Lines, line)
	if difference := line.Difference(); difference.Cmp(fx.Decimal{}) > 0 {
		v.Gain = v.Gain.Add(difference)
	} else {
		v.Loss = v.Loss.Sub(difference)
	}
}

// Same reports whether both have the same documents at the same values.
func (v Valuation) Same(other Valuation) bool {
	if len(v.Lines) != len(other.Lines) {
		return false
	}
	type key struct {
		kind Kind
		id   int64
	}
	values := make(map[key][2]string, len(v.Lines))
	for _, l := range v.Lines {
		values[key{l.Kind, l.DocumentID}] = [2]string{l.Carried.Round(2).String(), l.Value.Round(2).String()}
	}
	for _, l := range other.Lines {
		if values[key{l.Kind, l.DocumentID}] != [2]string{l.Carried.Round(2).String(), l.Value.Round(2).String()} {
			return false
		}
	}
	return true
}

// Posting is what a run changes in the ledger. The accounts are debited, or credited below zero.
type Posting struct {
	CompanyID, RunID, ActorID                           int64
	Day                                                 time.Time // the last of the month
	Receivables, CustomerMoney, Payables, SupplierMoney fx.Decimal
	Gain, Loss                                          fx.Decimal
	Banks                                               []AccountDifference // which stay, and have their own gain and loss
	Advances                                            []AccountDifference // each on the account that has it
}

// AccountDifference is what an account of the ledger with money in the bank or advances gains, or loses below zero.
type AccountDifference struct {
	Account    int64
	Difference fx.Decimal
}

func (v Valuation) posting() Posting {
	var p Posting
	for _, l := range v.Lines {
		if l.Kind == Bank {
			p.Banks = append(p.Banks, AccountDifference{l.Account, l.Difference()})
			continue
		}
		if l.Difference().Cmp(fx.Decimal{}) > 0 {
			p.Gain = p.Gain.Add(l.Difference())
		} else {
			p.Loss = p.Loss.Sub(l.Difference())
		}
		if l.Kind == ARAdvance || l.Kind == APAdvance {
			p.Advances = append(p.Advances, AccountDifference{l.Account, l.Difference()})
			continue
		}
		account := map[Kind]*fx.Decimal{ARInvoice: &p.Receivables, ARCredit: &p.CustomerMoney, APInvoice: &p.Payables, APCredit: &p.SupplierMoney}[l.Kind]
		*account = account.Add(l.Difference())
	}
	return p
}

// Ledger posts a run on the last day of its month, for documents with its reversal on the next, and takes all of it back.
type Ledger interface {
	PostRevaluationTx(ctx context.Context, tx pgx.Tx, p Posting) error
	UndoRevaluationTx(ctx context.Context, tx pgx.Tx, p Posting) error
}

// Service revalues.
type Service struct {
	pool   *pgxpool.Pool
	rates  fx.FXRateResolver
	ledger Ledger
}

// NewService returns a service.
func NewService(pool *pgxpool.Pool, rates fx.FXRateResolver, ledger Ledger) *Service {
	return &Service{pool: pool, rates: rates, ledger: ledger}
}

// DBTX is a pool or a transaction.
type DBTX interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// BankJournal is the source of the journal that a run posts for bank accounts.
func BankJournal(run int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "FX_REVALUATION:%d", run))
}

// Open returns what a company had open in foreign currencies at the end of a day, whatever has happened since, without a
// rate. An amount is below zero where a later day has put in order what was recorded before it; the ledger has it as well.
// What the ledger carries for an invoice is what it was booked at, less every payment and note as it was booked: each is
// rounded by itself, so that it can differ by cents from what is open at the rate of the invoice.
// As in the ageing (sql/queries/aging.sql), PAID counts as settled: invoices of earlier releases may be paid
// without a row that says with what.
//
// Advances keep the rate at which they came unless the company has chosen to revalue them.
func Open(ctx context.Context, db DBTX, companyID int64, day time.Time) ([]Line, error) {
	return open(ctx, db, companyID, day, nil)
}

// open is Open with advances or without them, or with nil as the company has chosen.
func open(ctx context.Context, db DBTX, companyID int64, day time.Time, advances *bool) ([]Line, error) {
	var run int64
	if err := db.QueryRow(ctx, `SELECT COALESCE(MAX(id),0) FROM fx_revaluation_runs WHERE company_id=$1 AND as_of=$2::date AND undone_at IS NULL`, companyID, day).Scan(&run); err != nil {
		return nil, err
	}
	rows, err := db.Query(ctx, `
SELECT 'AR_INVOICE' AS kind,i.id,i.number,c.name AS party,i.currency,o.open::text,ROUND(o.carried,2)::text,CASE WHEN COALESCE(i.fx_rate,0)=0 OR i.fx_rate=1 AND i.fx_rate_source='INTERNAL' THEN 'RATE' ELSE '' END,0::bigint
FROM ar_invoices i JOIN customers c ON c.id=i.customer_id JOIN companies co ON co.id=c.company_id
CROSS JOIN LATERAL (SELECT CASE WHEN i.status='PAID' THEN 0 ELSE i.total-COALESCE(SUM(x.amount),0) END+COALESCE(SUM(x.amount) FILTER (WHERE x.day>$2::date),0) AS open,
		CASE WHEN i.status='PAID' THEN 0 ELSE COALESCE(i.base_amount,ROUND(i.total*COALESCE(NULLIF(i.fx_rate,0),1),2))-COALESCE(SUM(x.booked),0) END+COALESCE(SUM(x.booked) FILTER (WHERE x.day>$2::date),0) AS carried FROM (
	SELECT a.amount,ROUND(a.amount*COALESCE(NULLIF(i.fx_rate,0),1),2)+a.rounding AS booked,COALESCE(a.applied_on,p.paid_at::date) AS day FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id WHERE a.ar_invoice_id=i.id
	UNION ALL SELECT a.amount,ROUND(a.amount*COALESCE(i.base_amount,ROUND(i.total*COALESCE(NULLIF(i.fx_rate,0),1),2))/NULLIF(i.total,0),2)+a.rounding,COALESCE(n.posted_at,a.created_at)::date FROM ar_credit_note_allocations a JOIN ar_credit_notes n ON n.id=a.ar_credit_note_id WHERE a.ar_invoice_id=i.id) x) o
WHERE co.id=$1 AND (i.status IN ('POSTED','PAID') OR (i.status='VOID' AND i.voided_at::date>$2::date)) AND i.posted_at::date<=$2::date AND i.currency<>COALESCE(co.base_currency,'IDR') AND (o.open<>0 OR ROUND(o.carried,2)<>0)
UNION ALL
SELECT 'AP_INVOICE',i.id,i.number,s.name,i.currency,o.open::text,ROUND(o.carried,2)::text,CASE WHEN COALESCE(i.fx_rate,0)=0 OR i.fx_rate=1 AND i.fx_rate_source='INTERNAL' THEN 'RATE' ELSE '' END,0
FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id JOIN companies co ON co.id=COALESCE(i.company_id,s.company_id)
CROSS JOIN LATERAL (SELECT CASE WHEN i.status='PAID' THEN 0 ELSE i.total-COALESCE(SUM(x.amount),0) END+COALESCE(SUM(x.amount) FILTER (WHERE x.day>$2::date),0) AS open,
		CASE WHEN i.status='PAID' THEN 0 ELSE COALESCE(i.base_amount,ROUND(i.total*COALESCE(NULLIF(i.fx_rate,0),1),2))-COALESCE(SUM(x.booked),0) END+COALESCE(SUM(x.booked) FILTER (WHERE x.day>$2::date),0) AS carried FROM (
	SELECT a.amount,ROUND(a.amount*COALESCE(NULLIF(i.fx_rate,0),1),2)+a.rounding AS booked,COALESCE(a.applied_on,p.paid_at) AS day FROM ap_payment_allocations a JOIN ap_payments p ON p.id=a.ap_payment_id WHERE a.ap_invoice_id=i.id
	UNION ALL SELECT a.amount,ROUND(a.amount*COALESCE(i.base_amount,ROUND(i.total*COALESCE(NULLIF(i.fx_rate,0),1),2))/NULLIF(i.total,0),2)+a.rounding,COALESCE(n.posted_at,a.created_at)::date FROM ap_debit_note_allocations a JOIN ap_debit_notes n ON n.id=a.ap_debit_note_id WHERE a.ap_invoice_id=i.id) x) o
WHERE co.id=$1 AND (i.status IN ('POSTED','PAID') OR (i.status='VOID' AND i.voided_at::date>$2::date)) AND i.posted_at::date<=$2::date AND i.currency<>COALESCE(co.base_currency,'IDR') AND (o.open<>0 OR ROUND(o.carried,2)<>0)
UNION ALL
SELECT UPPER(u.side)||CASE WHEN u.advance_account_id IS NULL THEN '_CREDIT' ELSE '_ADVANCE' END,u.payment_id,
	COALESCE(CASE u.side WHEN 'ar' THEN (SELECT p.number FROM ar_payments p WHERE p.id=u.payment_id) ELSE (SELECT p.number FROM ap_payments p WHERE p.id=u.payment_id) END,''),
	COALESCE(CASE u.side WHEN 'ar' THEN (SELECT c.name FROM customers c WHERE c.id=u.party_id) ELSE (SELECT s.name FROM suppliers s WHERE s.id=u.party_id) END,''),
	u.currency,(u.amount-u.vat)::text,(ROUND(u.amount*u.rate,2)-u.vat_base)::text,
	CASE WHEN EXISTS (SELECT 1 FROM ar_payments p WHERE u.side='ar' AND p.id=u.payment_id AND (COALESCE(p.fx_rate,0)=0 OR p.fx_rate=1 AND p.fx_rate_source='INTERNAL')) OR EXISTS (SELECT 1 FROM ap_payments p WHERE u.side='ap' AND p.id=u.payment_id AND (COALESCE(p.fx_rate,0)=0 OR p.fx_rate=1 AND p.fx_rate_source='INTERNAL')) THEN 'RATE' ELSE '' END,COALESCE(u.advance_account_id,0)
FROM unused_money($2::date) u JOIN companies co ON co.id=u.company_id WHERE co.id=$1 AND u.currency<>COALESCE(co.base_currency,'IDR') AND u.amount-u.vat<>0
	AND (u.advance_account_id IS NULL OR COALESCE($4::boolean,(SELECT s.revalued FROM company_advance_settings s WHERE s.company_id=$1),FALSE))
UNION ALL
-- Bank accounts by their account in the ledger: what is on them, without rows of statements that nobody has booked yet,
-- against what the ledger has. Nobody can tell them apart if money in another currency goes through that account as well;
-- if a row of a statement was reconciled by hand, so that nothing says where the ledger has it; or if the ledger does not
-- have the opening balance yet, or the account was added after the month but used before, as that balance has no day.
SELECT 'BANK',b.id,b.number,b.name,b.currency,m.amount::text,g.carried::text,
	CASE WHEN b.currencies>1 OR EXISTS (SELECT 1 FROM account_mappings x WHERE x.account_id=b.ledger AND x.key IN ('ar.payment.cash','ap.payment.cash') AND (x.company_id=$1 OR x.company_id IS NULL)) THEN 'SHARED' WHEN m.by_hand THEN 'BY_HAND' WHEN b.later OR g.carried=0 AND m.amount<>0 THEN 'OPENING' ELSE '' END,b.ledger
FROM (SELECT k.gl_account_id AS ledger,MIN(k.id) AS id,STRING_AGG(k.account_number,', ' ORDER BY k.id) AS number,STRING_AGG(k.name,', ' ORDER BY k.id) AS name,MIN(k.currency) FILTER (WHERE k.currency<>COALESCE(co.base_currency,'IDR')) AS currency,COUNT(DISTINCT k.currency) AS currencies,COALESCE(SUM(k.initial_balance) FILTER (WHERE COALESCE(k.initial_on,(k.created_at AT TIME ZONE 'Asia/Jakarta')::date)<=$2::date),0) AS initial,BOOL_OR(COALESCE(k.initial_on,(k.created_at AT TIME ZONE 'Asia/Jakarta')::date)>$2::date AND k.initial_balance<>0) AS later,ARRAY_AGG(k.id) AS accounts
	FROM bank_accounts k JOIN companies co ON co.id=k.company_id WHERE k.company_id=$1 GROUP BY k.gl_account_id) b
CROSS JOIN LATERAL (SELECT b.initial+COALESCE(SUM(t.amount),0) AS amount,COALESCE(BOOL_OR(t.status='RECONCILED' AND t.gl_journal_id IS NULL AND t.import_run_id IS NOT NULL),FALSE) AS by_hand FROM bank_transactions t WHERE t.bank_account_id=ANY(b.accounts) AND t.date<=$2::date AND t.status<>'MATCHED' AND (t.status<>'PENDING' OR t.gl_journal_id IS NOT NULL)) m
CROSS JOIN LATERAL (SELECT COALESCE(SUM(l.debit-l.credit),0) AS carried FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=b.ledger AND l.dim_company_id=$1 AND e.status='POSTED' AND e.date<=$2::date
	AND NOT (e.source_module='FX.REVALUATION.BANK' AND e.source_id=$3)) g -- what the run of this month has posted is its result
WHERE b.currency IS NOT NULL AND (m.amount<>0 OR g.carried<>0)
ORDER BY kind,currency,party,number`, companyID, day, BankJournal(run), advances)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (l Line, err error) {
		var amount, carried string
		if err = row.Scan(&l.Kind, &l.DocumentID, &l.Number, &l.Party, &l.Currency, &amount, &carried, &l.Reason, &l.Account); err != nil {
			return l, err
		}
		if l.Amount, err = fx.ParseDecimal(amount); err != nil {
			return l, err
		}
		l.Unrated = l.Reason != ""
		l.Carried, err = fx.ParseDecimal(carried)
		return l, err
	})
}

// ratesOf returns the rate of each currency in which a company had something open. It is asked for before a transaction:
// it reads on a connection of its own.
func (s *Service) ratesOf(ctx context.Context, companyID int64, day time.Time, advances *bool) (map[string]fx.FXQuote, error) {
	lines, err := open(ctx, s.pool, companyID, day, advances)
	if err != nil {
		return nil, err
	}
	var base string
	if err := s.pool.QueryRow(ctx, `SELECT COALESCE(base_currency,'IDR') FROM companies WHERE id=$1`, companyID).Scan(&base); err != nil {
		return nil, err
	}
	quotes := map[string]fx.FXQuote{}
	for _, line := range lines {
		if _, known := quotes[line.Currency]; known || line.Unrated {
			continue
		}
		if quotes[line.Currency], err = s.rates.Resolve(ctx, base, line.Currency, day); err != nil {
			return nil, err
		}
	}
	return quotes, nil
}

// value gives what is open its rate of the day.
func value(ctx context.Context, db DBTX, companyID int64, day time.Time, quotes map[string]fx.FXQuote, advances *bool) (Valuation, error) {
	lines, err := open(ctx, db, companyID, day, advances)
	if err != nil {
		return Valuation{}, err
	}
	var valuation Valuation
	for _, line := range lines {
		if line.Unrated {
			valuation.Unrated = append(valuation.Unrated, line)
			continue
		}
		quote, known := quotes[line.Currency]
		if !known {
			return Valuation{}, ErrChanged
		}
		line.Rate, line.RateDate, line.RateSource = quote.Rate, quote.RateDate, quote.Source
		line.Value = line.Amount.Mul(quote.Rate).Round(2)
		valuation.add(line)
	}
	return valuation, nil
}

// today values a month as Post would, or with the choice about advances that a run was made with.
func (s *Service) today(ctx context.Context, companyID int64, day time.Time, advances *bool) (Valuation, error) {
	quotes, err := s.ratesOf(ctx, companyID, day, advances)
	if err != nil {
		return Valuation{}, err
	}
	return value(ctx, s.pool, companyID, day, quotes, advances)
}

// Month is one that is over.
type Month struct {
	ID         int64
	Code       string
	Start, End time.Time
	Open       bool
	RunID      int64 // of its revaluation, or zero
	Gain, Loss string
	Base       string
}

const months = `SELECT p.id,p.code,p.start_date,p.end_date,ledger_period_status(p.id,ARRAY[$1::bigint])='OPEN',COALESCE(r.id,0),COALESCE(r.gain,0)::text,COALESCE(r.loss,0)::text,COALESCE(c.base_currency,'IDR')
	FROM periods p JOIN companies c ON c.id=$1 LEFT JOIN fx_revaluation_runs r ON r.company_id=c.id AND r.period_id=p.id AND r.undone_at IS NULL
	WHERE p.end_date<CURRENT_DATE AND p.id=ledger_period_of($1,p.end_date)`

// Months returns the last two years of a company, the latest month first.
func (s *Service) Months(ctx context.Context, companyID int64) ([]Month, error) {
	rows, err := s.pool.Query(ctx, months+` ORDER BY p.end_date DESC LIMIT 24`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Month])
}

func month(ctx context.Context, db DBTX, companyID, periodID int64) (Month, error) {
	rows, err := db.Query(ctx, months+` AND p.id=$2`, companyID, periodID)
	if err != nil {
		return Month{}, err
	}
	m, err := pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[Month])
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return m, err
}

// Preview shows what a run for a month would say today.
func (s *Service) Preview(ctx context.Context, companyID, periodID int64) (Month, Valuation, error) {
	m, err := month(ctx, s.pool, companyID, periodID)
	if err != nil {
		return m, Valuation{}, err
	}
	valuation, err := s.today(ctx, companyID, m.End, nil)
	return m, valuation, err
}

// Post values a month and posts the difference. It returns the run.
func (s *Service) Post(ctx context.Context, companyID, actorID, periodID int64) (id int64, err error) {
	over, err := month(ctx, s.pool, companyID, periodID)
	if err != nil {
		return 0, err
	}
	quotes, err := s.ratesOf(ctx, companyID, over.End, nil)
	if err != nil {
		return 0, err
	}
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Both months first, the earlier one before the later, as every journal does. All companies share them, and the run
		// would only take a weaker lock that two of them could hold. Nothing is recorded in them meanwhile.
		if err := periods.Hold(ctx, tx, companyID, over.End, over.End.AddDate(0, 0, 1)); err != nil {
			return err
		}
		m, err := month(ctx, tx, companyID, periodID)
		if err != nil {
			return err
		}
		if m.RunID != 0 {
			return ErrPosted
		}
		if !m.Open {
			return ErrMonths
		}
		valuation, err := value(ctx, tx, companyID, m.End, quotes, nil)
		if err != nil {
			return err
		}
		if len(valuation.Lines) == 0 {
			return ErrNothing
		}
		err = tx.QueryRow(ctx, `INSERT INTO fx_revaluation_runs(company_id,period_id,as_of,gain,loss,posted_by,advances) VALUES($1,$2,$3,$4,$5,$6,COALESCE((SELECT s.revalued FROM company_advance_settings s WHERE s.company_id=$1),FALSE)) RETURNING id`,
			companyID, periodID, m.End, valuation.Gain.String(), valuation.Loss.String(), actorID).Scan(&id)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrPosted // by somebody else, at the same time
		}
		if err != nil {
			return err
		}
		batch := &pgx.Batch{}
		for _, l := range valuation.Lines {
			batch.Queue(`INSERT INTO fx_revaluation_lines(run_id,kind,document_id,number,party,currency,amount,carried,rate,rate_date,rate_source,value) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`,
				id, l.Kind, l.DocumentID, l.Number, l.Party, l.Currency, l.Amount.String(), l.Carried.String(), l.Rate.String(), l.RateDate, l.RateSource, l.Value.String())
		}
		if err := tx.SendBatch(ctx, batch).Close(); err != nil {
			return err
		}
		posting := valuation.posting()
		posting.CompanyID, posting.RunID, posting.ActorID, posting.Day = companyID, id, actorID, m.End
		if err := s.ledger.PostRevaluationTx(ctx, tx, posting); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, id, "post", map[string]any{"month": m.Code, "gain": valuation.Gain.String(), "loss": valuation.Loss.String(), "documents": len(valuation.Lines)})
	})
	return id, err
}

// Run is a revaluation that was posted.
type Run struct {
	ID         int64
	Month      string
	AsOf       time.Time
	Gain, Loss string
	Base       string
	PostedBy   string
	PostedAt   time.Time
	UndoneBy   string
	UndoneAt   *time.Time
	Reason     string
	Valuation  Valuation `db:"-"`
	Changed    bool      `db:"-"` // what was open then is another than today, or has another rate
	advances   bool      // were revalued as well
}

// Run returns a revaluation of a company.
func (s *Service) Run(ctx context.Context, companyID, id int64) (Run, error) {
	rows, err := s.pool.Query(ctx, `SELECT r.id,p.code,r.as_of,r.gain::text,r.loss::text,COALESCE(c.base_currency,'IDR'),COALESCE(NULLIF(u.name,''),u.email),r.posted_at,COALESCE(NULLIF(x.name,''),x.email,''),r.undone_at,r.undone_reason,r.advances
		FROM fx_revaluation_runs r JOIN periods p ON p.id=r.period_id JOIN companies c ON c.id=r.company_id JOIN users u ON u.id=r.posted_by LEFT JOIN users x ON x.id=r.undone_by WHERE r.id=$1 AND r.company_id=$2`, id, companyID)
	if err != nil {
		return Run{}, err
	}
	run, err := pgx.CollectExactlyOneRow(rows, func(row pgx.CollectableRow) (r Run, err error) {
		err = row.Scan(&r.ID, &r.Month, &r.AsOf, &r.Gain, &r.Loss, &r.Base, &r.PostedBy, &r.PostedAt, &r.UndoneBy, &r.UndoneAt, &r.Reason, &r.advances)
		return r, err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return run, ErrNotFound
	}
	if err != nil {
		return run, err
	}
	if rows, err = s.pool.Query(ctx, `SELECT kind,document_id,number,party,currency,amount::text,carried::text,rate::text,rate_date,rate_source,value::text FROM fx_revaluation_lines WHERE run_id=$1 ORDER BY kind,currency,party,number`, id); err != nil {
		return run, err
	}
	lines, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (l Line, err error) {
		texts := make([]string, 4)
		if err = row.Scan(&l.Kind, &l.DocumentID, &l.Number, &l.Party, &l.Currency, &texts[0], &texts[1], &texts[2], &l.RateDate, &l.RateSource, &texts[3]); err != nil {
			return l, err
		}
		for i, value := range []*fx.Decimal{&l.Amount, &l.Carried, &l.Rate, &l.Value} {
			if *value, err = fx.ParseDecimal(texts[i]); err != nil {
				return l, err
			}
		}
		return l, nil
	})
	if err != nil {
		return run, err
	}
	for _, line := range lines {
		run.Valuation.add(line)
	}
	if run.UndoneAt == nil {
		today, err := s.today(ctx, companyID, run.AsOf, &run.advances)
		run.Changed = err == nil && !today.Same(run.Valuation) // without a rate nobody can say
	}
	return run, nil
}

// Undo takes a revaluation back on the days of its journals, so that the month can be valued again.
func (s *Service) Undo(ctx context.Context, companyID, actorID, id int64, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" {
		return ErrReason
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		posting := Posting{CompanyID: companyID, RunID: id, ActorID: actorID}
		var undone bool
		err := tx.QueryRow(ctx, `SELECT as_of,undone_at IS NOT NULL FROM fx_revaluation_runs WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, companyID).Scan(&posting.Day, &undone)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if undone {
			return ErrUndone
		}
		if _, err := tx.Exec(ctx, `UPDATE fx_revaluation_runs SET undone_by=$2,undone_at=NOW(),undone_reason=$3 WHERE id=$1`, id, actorID, reason); err != nil {
			return err
		}
		if err := s.ledger.UndoRevaluationTx(ctx, tx, posting); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, id, "undo", map[string]any{"reason": reason})
	})
}

func audit(ctx context.Context, tx pgx.Tx, companyID, actorID, id int64, action string, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: "fx_revaluation", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}
