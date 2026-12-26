package banking

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Money that customers pay by card or transfer at the till reaches the bank later, for several sales at once and
// less what the bank charges. Until then it is on its way (pos_payments.settlement_id).

var (
	ErrMoneyChanged = errors.New("banking: money of the till has changed")
	ErrTooMuch      = errors.New("banking: more received than taken")
	ErrBaseOnly     = errors.New("banking: money of the till is in the base currency")
	ErrUndone       = errors.New("banking: settlement was taken back before")
	ErrWhy          = errors.New("banking: reason is required")
	ErrArrivalDay   = errors.New("banking: money arrives after it was taken and not in the future")
	ErrUndoDay      = errors.New("banking: an arrival is taken back after it was booked and not in the future")
)

func init() {
	for err, text := range map[error]string{
		ErrMoneyChanged: "Ada penjualan atau pengembalian baru, atau orang lain sudah mencatatnya; periksa lagi / There was another sale or refund, or somebody else has recorded this; look again",
		ErrTooMuch:      "Yang diterima lebih banyak daripada yang dipilih / More was received than what is chosen",
		ErrBaseOnly:     "Pilih rekening dalam mata uang perusahaan / Choose an account in the currency of the company",
		ErrUndone:       "Penerimaan ini sudah dibatalkan / This settlement was taken back before",
		ErrWhy:          "Tulis alasannya / Enter the reason",
		ErrArrivalDay:   "Tanggal masuk tidak boleh sebelum hari penjualan yang dipilih atau setelah hari ini / The day of arrival is not before a chosen day of sale, nor after today",
		ErrUndoDay:      "Pilih tanggal sejak uangnya dibukukan sampai hari ini / Choose a day from that on which it was booked until today",
	} {
		shared.RegisterUserSafeMessage(err, text)
	}
}

// OnTheWay is what one till took on a day by one method, less what it gave back.
type OnTheWay struct {
	TerminalID int64
	Terminal   string
	Method     string
	Day        time.Time
	AccountID  int64 // of the ledger; that of the till for what an earlier release took
	Account    string
	Count      int
	Amount     string
}

// Name says which money it is and how much of it somebody has seen.
func (m OnTheWay) Name() string {
	return fmt.Sprintf("%d|%s|%s|%d|%s", m.TerminalID, m.Method, m.Day.Format(time.DateOnly), m.AccountID, m.Amount)
}

func parseOnTheWay(name string) (OnTheWay, bool) {
	parts := strings.Split(name, "|")
	if len(parts) != 5 {
		return OnTheWay{}, false
	}
	terminal, err1 := strconv.ParseInt(parts[0], 10, 64)
	day, err2 := time.Parse(time.DateOnly, parts[2])
	account, err3 := strconv.ParseInt(parts[3], 10, 64)
	return OnTheWay{TerminalID: terminal, Method: parts[1], Day: day, AccountID: account, Amount: parts[4]}, errors.Join(err1, err2, err3) == nil
}

const (
	tillAccount = `(SELECT m.account_id FROM account_mappings m WHERE m.module='POS' AND m.key='pos.cash' AND (m.company_id=$1 OR m.company_id IS NULL) ORDER BY m.company_id NULLS LAST LIMIT 1)`
	// onTheWay follows the tables p, a payment or part of a refund, k, its ticket, s, the session of the sale. A
	// refund of an early release is written down nowhere but in the status of the ticket, so it leaves nothing.
	onTheWay = ` k.company_id=$1 AND p.method<>'CASH' AND p.settlement_id IS NULL AND (k.status='COMPLETED' OR k.status='REFUNDED' AND EXISTS (SELECT 1 FROM pos_refunds o WHERE o.ticket_id=k.id))`
	// waitingMoney is every payment, and every part of a refund, that is on its way.
	waitingMoney = ` waiting AS (SELECT p.id AS payment,NULL::bigint AS refund,s.terminal_id,p.method,COALESCE(k.completed_at,k.created_at)::date AS day,COALESCE(p.account_id,` + tillAccount + `,0) AS account_id,p.amount
			FROM pos_payments p JOIN pos_tickets k ON k.id=p.ticket_id JOIN pos_sessions s ON s.id=k.session_id WHERE` + onTheWay + `
		UNION ALL SELECT NULL,p.refund_id,s.terminal_id,p.method,r.created_at::date,COALESCE(p.account_id,` + tillAccount + `,0),-p.amount
			FROM pos_refund_payments p JOIN pos_refunds r ON r.id=p.refund_id JOIN pos_tickets k ON k.id=r.ticket_id JOIN pos_sessions s ON s.id=k.session_id WHERE` + onTheWay + `)`
	// settled marks what picked holds with settlement $2.
	settled = `,came AS (UPDATE pos_payments p SET settlement_id=$2 FROM picked x WHERE p.id=x.payment RETURNING x.place,x.amount),
		went AS (UPDATE pos_refund_payments p SET settlement_id=$2 FROM picked x WHERE p.refund_id=x.refund AND p.method=x.method RETURNING x.place,x.amount),
		moved AS (SELECT place,SUM(amount) AS amount FROM (SELECT * FROM came UNION ALL SELECT * FROM went) m GROUP BY place)`
	tillRows = 300
)

// TillMoney lists what is on its way to the bank between two days, the oldest first; from may be zero. more says that
// it is not all.
func (s *Service) TillMoney(ctx context.Context, company int64, from, until time.Time) (list []OnTheWay, more bool, err error) {
	rows, err := s.pool.Query(ctx, `WITH`+waitingMoney+` SELECT w.terminal_id,t.code||' '||t.name,w.method,w.day::timestamptz,w.account_id,COALESCE(a.code||' '||a.name,''),COUNT(*)::int,SUM(w.amount)::numeric(20,2)::text
		FROM waiting w JOIN pos_terminals t ON t.id=w.terminal_id LEFT JOIN accounts a ON a.id=w.account_id
		WHERE w.day BETWEEN $2 AND $3 GROUP BY 1,2,3,w.day,5,6 ORDER BY w.day,2,3,5 LIMIT $4`, company, from, until, tillRows+1)
	if err != nil {
		return nil, false, err
	}
	if list, err = pgx.CollectRows(rows, pgx.RowToStructByPos[OnTheWay]); len(list) > tillRows {
		return list[:tillRows], true, err
	}
	return list, false, err
}

// TillDay is what all tills of a company took on a day by one method and the bank has not paid out yet.
type TillDay struct {
	Day            time.Time
	Method, Amount string
}

// TillDays lists the money of the till that is on its way, for the cash forecast.
func TillDays(ctx context.Context, db querier, company int64) ([]TillDay, error) {
	rows, err := db.Query(ctx, `WITH`+waitingMoney+` SELECT day,method,SUM(amount)::numeric(20,2)::text FROM waiting GROUP BY day,method HAVING SUM(amount)<>0 ORDER BY day,method`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[TillDay])
}

// Arrival is money of the till that the bank has paid out.
type Arrival struct {
	Request  uuid.UUID
	Money    []string // names of OnTheWay
	BankID   int64
	Day      time.Time
	Received string
	Note     string
	Booked   bool // somebody has posted it before, so it only leaves the list
}

// Settlement is an arrival that was recorded.
type Settlement struct {
	ID                   int64
	Day                  time.Time
	Bank                 string // empty when it was booked before
	Gross, Received, Fee string
	Note, By             string
	Undone               bool
	Why                  string
}

const (
	moduleTill = "FINANCE.BANKING.TILL"
	tillPath   = "/finance/banking/till"
)

// oneSettlement lets one person at a time settle the money of a company, so that nobody waits for the rows of another
// in a different order.
func oneSettlement(ctx context.Context, tx pgx.Tx, company int64) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('till_money',$1))`, company)
	return err
}

func (s *Service) newSettlement(ctx context.Context, tx pgx.Tx, actor Actor, in Arrival, bank int64) (id int64, err error) {
	if err := oneSettlement(ctx, tx, actor.CompanyID); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx, `INSERT INTO pos_settlements(company_id,request,bank_account_id,day,gross,received,note,created_by) VALUES($1,$2,NULLIF($3::bigint,0),$4,0,0,$5,$6) RETURNING id`,
		actor.CompanyID, in.Request, bank, in.Day, in.Note, actor.UserID).Scan(&id)
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return 0, ErrTwice
	}
	return id, err
}

// MarkPosted takes everything until a day off the list, because somebody has posted it before: an earlier release did
// not follow this money.
func (s *Service) MarkPosted(ctx context.Context, actor Actor, request uuid.UUID, until time.Time, note string) error {
	if note = shared.CleanText(strings.TrimSpace(note), 200); note == "" {
		return ErrWhy
	}
	if until.IsZero() || until.After(shared.BusinessToday()) {
		return ErrDate
	}
	if request == uuid.Nil {
		request = uuid.New()
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		settlement, err := s.newSettlement(ctx, tx, actor, Arrival{Request: request, Day: until, Note: note}, 0)
		if err != nil {
			return err
		}
		var gross *string
		if err := tx.QueryRow(ctx, `WITH`+waitingMoney+`,picked AS (SELECT *,1::bigint AS place FROM waiting WHERE day<=$3)`+settled+` SELECT amount::numeric(20,2)::text FROM moved UNION ALL SELECT NULL WHERE NOT EXISTS (SELECT 1 FROM moved)`, actor.CompanyID, settlement, until).Scan(&gross); err != nil {
			return err
		}
		if gross == nil {
			return ErrNoRows
		}
		if _, err := tx.Exec(ctx, `UPDATE pos_settlements SET gross=$2::numeric WHERE id=$1`, settlement, *gross); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "till_money.marked", "pos_settlement", strconv.FormatInt(settlement, 10), map[string]any{"until": until.Format(time.DateOnly), "gross": *gross, "note": note, "booked_before": true})
	})
}

// place is an account of the ledger, and the warehouse and branch that a sale named.
type place struct{ account, warehouse, branch int64 }

// Settle records that chosen money of the till has reached a bank account. What is missing is the charge of the bank.
// When more was given back than taken, the bank takes money.
func (s *Service) Settle(ctx context.Context, actor Actor, in Arrival) error {
	in.Note = shared.CleanText(strings.TrimSpace(in.Note), 200)
	switch {
	case len(in.Money) == 0 || len(in.Money) > tillRows:
		return ErrNoRows
	case in.Day.IsZero():
		return ErrDate
	case in.Booked && in.Note == "":
		return ErrWhy
	}
	if in.Request == uuid.Nil {
		in.Request = uuid.New()
	}
	slices.Sort(in.Money)
	var terminals, accounts []int64
	var kinds, days, amounts []string
	for _, name := range slices.Compact(in.Money) {
		money, ok := parseOnTheWay(name)
		if !ok {
			return ErrInvalid
		}
		if !in.Booked && (money.Day.After(in.Day) || in.Day.After(shared.BusinessToday())) {
			return ErrArrivalDay
		}
		if _, err := fx.ParseDecimal(money.Amount); err != nil {
			return ErrInvalid
		}
		terminals, kinds, days, accounts, amounts = append(terminals, money.TerminalID), append(kinds, money.Method), append(days, money.Day.Format(time.DateOnly)), append(accounts, money.AccountID), append(amounts, money.Amount)
	}
	var bank BankAccount
	received := fx.Decimal{}
	if !in.Booked {
		var err error
		if received, err = amountOf(in.Received); err != nil {
			return ErrAmount
		}
		if bank, err = account(ctx, s.pool, actor.CompanyID, in.BankID); err != nil {
			return err
		}
		if err := bank.usable(); err != nil {
			return err
		}
		var base string
		if err := s.pool.QueryRow(ctx, `SELECT base_currency FROM companies WHERE id=$1`, actor.CompanyID).Scan(&base); err != nil {
			return err
		}
		if base != bank.Currency {
			return ErrBaseOnly
		}
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		settlement, err := s.newSettlement(ctx, tx, actor, in, bank.ID)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `WITH`+waitingMoney+`,chosen AS (SELECT * FROM UNNEST($3::bigint[],$4::text[],$5::text[]::date[],$6::bigint[],$7::text[]::numeric[]) WITH ORDINALITY AS c(terminal_id,method,day,account_id,amount,place)),
				picked AS (SELECT w.*,c.place FROM waiting w JOIN chosen c USING (terminal_id,method,day,account_id))`+settled+`
			SELECT c.account_id,COALESCE(w.id,0),COALESCE(w.branch_id,0),COALESCE(m.amount,0)::numeric(20,2)::text,COALESCE(m.amount=c.amount,FALSE)
			FROM chosen c LEFT JOIN moved m USING (place) LEFT JOIN pos_terminals t ON t.id=c.terminal_id LEFT JOIN warehouses w ON w.id=t.warehouse_id`, actor.CompanyID, settlement, terminals, kinds, days, accounts, amounts)
		if err != nil {
			return err
		}
		gross, moves, same := fx.Decimal{}, map[place]fx.Decimal{}, true
		var from place
		var amount string
		var seen bool
		if _, err := pgx.ForEachRow(rows, []any{&from.account, &from.warehouse, &from.branch, &amount, &seen}, func() error {
			value, err := fx.ParseDecimal(amount)
			gross, moves[from], same = gross.Add(value), moves[from].Sub(value), same && seen
			return err
		}); err != nil {
			return err
		}
		if !same {
			return ErrMoneyChanged
		}
		meta := map[string]any{"gross": gross.String(), "received": received.String(), "note": in.Note, "booked_before": in.Booked}
		if _, err := tx.Exec(ctx, `UPDATE pos_settlements SET gross=$2::numeric,received=$3::numeric WHERE id=$1`, settlement, gross.String(), received.String()); err != nil {
			return err
		}
		if in.Booked {
			return s.record(ctx, tx, actor, "till_money.marked", "pos_settlement", strconv.FormatInt(settlement, 10), meta)
		}
		nothing := fx.Decimal{}
		if received.Cmp(nothing) <= 0 && gross.Cmp(nothing) > 0 {
			return ErrAmount
		}
		fee := gross.Sub(received)
		if fee.Cmp(nothing) < 0 {
			return ErrTooMuch
		}
		if !fee.IsZero() {
			charges, err := mappings.NewRepository(tx).Get(ctx, actor.CompanyID, "POS", "pos.fee")
			if err != nil {
				return err
			}
			moves[place{account: charges.AccountID}] = fee
		}
		moves[place{account: bank.GLAccountID}] = moves[place{account: bank.GLAccountID}].Add(received)
		journal, err := s.postMoves(ctx, tx, actor, in, bank.GLAccountID, moves)
		if err != nil {
			return err
		}
		if !received.IsZero() {
			if err := insert(ctx, tx, in.Request, bank.ID, Entry{Date: in.Day, Reference: in.Note}, received, "Uang kartu dan transfer dari kasir / Card and transfer money of the till", journal); err != nil {
				return err
			}
		}
		meta["bank_account_id"], meta["journal_id"], meta["fee"] = bank.ID, journal, fee.String()
		return s.record(ctx, tx, actor, "till_money.settled", "pos_settlement", strconv.FormatInt(settlement, 10), meta)
	})
}

// postMoves posts what each account gains or loses, where the sales have named a warehouse and a branch. The till and
// the bank may share an account of the ledger, which then has nothing to move.
func (s *Service) postMoves(ctx context.Context, tx pgx.Tx, actor Actor, in Arrival, bank int64, moves map[place]fx.Decimal) (*int64, error) {
	period, err := OpenPeriod(ctx, tx, actor.CompanyID, in.Day)
	if err != nil {
		return nil, err
	}
	for at, amount := range moves {
		if at.account == bank && at != (place{account: bank}) {
			moves[place{account: bank}] = moves[place{account: bank}].Add(amount)
			delete(moves, at)
		}
	}
	places := slices.SortedFunc(maps.Keys(moves), func(a, b place) int {
		return cmp.Or(cmp.Compare(a.account, b.account), cmp.Compare(a.warehouse, b.warehouse), cmp.Compare(a.branch, b.branch))
	})
	var lines []journals.PostingLineInput
	for _, at := range places {
		line := journals.PostingLineInput{AccountID: at.account}
		if at.warehouse > 0 {
			line.Warehouse, line.BranchID = &at.warehouse, &at.branch
		}
		switch amount := moves[at]; amount.Cmp(fx.Decimal{}) {
		case 0:
			continue
		case 1:
			line.DebitDecimal = amount
		default:
			line.CreditDecimal = negative(amount)
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil, nil
	}
	if s.ledger == nil {
		return nil, errors.New("banking: no ledger")
	}
	entry, err := s.ledger.PostJournalInTx(ctx, tx, journals.PostingInput{CompanyID: actor.CompanyID, PeriodID: period, Date: in.Day, SourceModule: moduleTill, SourceID: in.Request, Memo: "Card and transfer money of the till", PostedBy: actor.UserID, OpenPeriodOnly: true, Lines: lines})
	return &entry.ID, err
}

// Settlements lists the last ones.
func (s *Service) Settlements(ctx context.Context, company int64) ([]Settlement, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.id,s.day::timestamptz,COALESCE(b.name,''),s.gross::text,s.received::text,(s.gross-s.received)::text,s.note,COALESCE(NULLIF(u.name,''),u.email),s.undone_at IS NOT NULL,COALESCE(s.undone_reason,'')
		FROM pos_settlements s LEFT JOIN bank_accounts b ON b.id=s.bank_account_id JOIN users u ON u.id=s.created_by WHERE s.company_id=$1 ORDER BY s.id DESC LIMIT 50`, company)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Settlement])
}

// Unsettle takes a settlement back on a day: the opposite journal and bank transaction, and the money is on its way
// again.
func (s *Service) Unsettle(ctx context.Context, actor Actor, id int64, day time.Time, why string) error {
	if why = shared.CleanText(strings.TrimSpace(why), 200); why == "" {
		return ErrWhy
	}
	if day.IsZero() {
		return ErrDate
	}
	if day.After(shared.BusinessToday()) {
		return ErrUndoDay
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var request uuid.UUID
		var bank *int64
		var amount string
		var undone bool
		var posted time.Time
		if err := oneSettlement(ctx, tx, actor.CompanyID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT request,bank_account_id,received::text,undone_at IS NOT NULL,day FROM pos_settlements WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, actor.CompanyID).Scan(&request, &bank, &amount, &undone, &posted)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if undone {
			return ErrUndone
		}
		if bank != nil {
			received, err := fx.ParseDecimal(amount)
			if err != nil {
				return err
			}
			if day.Before(posted) {
				return ErrUndoDay
			}
			period, err := OpenPeriod(ctx, tx, actor.CompanyID, day)
			if err != nil {
				return err
			}
			// Without a journal the till and the bank share an account.
			var journal *int64
			entry, err := s.ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: actor.CompanyID, SourceModule: moduleTill, SourceID: request, PeriodID: period, Date: day, Memo: "Taken back: card and transfer money of the till", PostedBy: actor.UserID})
			if err == nil {
				journal = &entry.ID
			} else if !errors.Is(err, accountingshared.ErrJournalNotFound) {
				return err
			}
			if !received.IsZero() {
				if err := insert(ctx, tx, uuid.NewSHA1(request, []byte("undone")), *bank, Entry{Date: day, Reference: why}, negative(received), "Dibatalkan: uang kartu dan transfer dari kasir / Taken back: card and transfer money of the till", journal); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, `WITH came AS (UPDATE pos_payments SET settlement_id=NULL WHERE settlement_id=$1),went AS (UPDATE pos_refund_payments SET settlement_id=NULL WHERE settlement_id=$1)
			UPDATE pos_settlements SET undone_by=$2,undone_at=NOW(),undone_reason=$3 WHERE id=$1`, id, actor.UserID, why); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "till_money.taken_back", "pos_settlement", strconv.FormatInt(id, 10), map[string]any{"why": why})
	})
}

func formDate(r *http.Request, field string) time.Time {
	day, _ := time.Parse(time.DateOnly, r.FormValue(field))
	return day
}

func (h *Handler) till(w http.ResponseWriter, r *http.Request) {
	company := actorOf(r).CompanyID
	until := formDate(r, "until")
	if until.IsZero() {
		until = shared.BusinessToday()
	}
	from := formDate(r, "from")
	money, more, err := h.service.TillMoney(r.Context(), company, from, until)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	accounts, err := h.service.Accounts(r.Context(), company, 0)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	settlements, err := h.service.Settlements(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	var base string
	if err := h.service.pool.QueryRow(r.Context(), `SELECT base_currency FROM companies WHERE id=$1`, company).Scan(&base); err != nil {
		h.fail(w, r, err)
		return
	}
	accounts = slices.DeleteFunc(accounts, func(a Summary) bool { return a.Account.Currency != base || a.Account.usable() != nil })
	h.render(w, r, "pages/finance/banking/till.html", "Uang kartu dari kasir / Card money of the till", http.StatusOK, map[string]any{"Money": money, "Accounts": accounts, "Settlements": settlements, "Currency": base, "From": from, "Until": until, "More": more, "Rows": tillRows, "Yesterday": shared.BusinessToday().AddDate(0, 0, -1)})
}

func (h *Handler) settle(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	request, _ := uuid.Parse(r.FormValue("request"))
	if r.FormValue("everything") == "1" {
		err := h.service.MarkPosted(r.Context(), actorOf(r), request, formDate(r, "date"), r.FormValue("note"))
		h.outcome(w, r, tillPath, "Dikeluarkan dari daftar / Taken off the list", err)
		return
	}
	err := h.service.Settle(r.Context(), actorOf(r), Arrival{Request: request, Money: r.PostForm["money"], BankID: formID(r, "bank_account_id"), Day: formDate(r, "date"), Received: r.FormValue("received"), Note: r.FormValue("note"), Booked: r.FormValue("booked") == "1"})
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, tillPath, "Penerimaan dicatat / The money was recorded at the bank", err)
}

func (h *Handler) unsettle(w http.ResponseWriter, r *http.Request) {
	err := h.service.Unsettle(r.Context(), actorOf(r), pathID(r), formDate(r, "date"), r.FormValue("reason"))
	if errors.Is(err, ErrNotFound) {
		h.fail(w, r, err)
		return
	}
	h.outcome(w, r, tillPath, "Penerimaan dibatalkan / The settlement was taken back", err)
}
