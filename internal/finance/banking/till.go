package banking

import (
	"context"
	"errors"
	"fmt"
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
)

func init() {
	for err, text := range map[error]string{
		ErrMoneyChanged: "Ada penjualan atau pengembalian baru, atau orang lain sudah mencatatnya; periksa lagi / There was another sale or refund, or somebody else has recorded this; look again",
		ErrTooMuch:      "Yang diterima lebih banyak daripada yang dipilih / More was received than what is chosen",
		ErrBaseOnly:     "Pilih rekening dalam mata uang perusahaan / Choose an account in the currency of the company",
		ErrUndone:       "Penerimaan ini sudah dibatalkan / This settlement was taken back before",
		ErrWhy:          "Tulis alasannya / Enter the reason",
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
	tillAccount = `(SELECT m.account_id FROM account_mappings m WHERE m.module='POS' AND m.key='pos.cash' LIMIT 1)`
	// onTheWay follows the tables p, a payment or part of a refund, k, its ticket, s, the session of the sale. A
	// refund of an early release is written down nowhere but in the status of the ticket, so it leaves nothing.
	onTheWay  = ` k.company_id=$1 AND p.method<>'CASH' AND p.settlement_id IS NULL AND (k.status='COMPLETED' OR k.status='REFUNDED' AND EXISTS (SELECT 1 FROM pos_refunds o WHERE o.ticket_id=k.id))`
	taken     = ` FROM pos_payments p JOIN pos_tickets k ON k.id=p.ticket_id JOIN pos_sessions s ON s.id=k.session_id WHERE` + onTheWay
	givenBack = ` FROM pos_refund_payments p JOIN pos_refunds r ON r.id=p.refund_id JOIN pos_tickets k ON k.id=r.ticket_id JOIN pos_sessions s ON s.id=k.session_id WHERE` + onTheWay
	soldOn    = `COALESCE(k.completed_at,k.created_at)::date`
	ofGroup   = ` AND s.terminal_id=$2 AND p.method=$3 AND COALESCE(p.account_id,` + tillAccount + `,0)=$4 AND `
)

// TillMoney lists what is on its way to the bank until a day, the oldest first.
func (s *Service) TillMoney(ctx context.Context, company int64, until time.Time) ([]OnTheWay, error) {
	rows, err := s.pool.Query(ctx, `SELECT m.terminal_id,t.code||' '||t.name,m.method,m.day::timestamptz,COALESCE(m.account_id,`+tillAccount+`,0) AS account_id,'',COUNT(*)::int,SUM(m.amount)::numeric(20,2)::text
		FROM (SELECT s.terminal_id,p.method,`+soldOn+` AS day,p.account_id,p.amount`+taken+`
			UNION ALL SELECT s.terminal_id,p.method,r.created_at::date,p.account_id,-p.amount`+givenBack+`) m JOIN pos_terminals t ON t.id=m.terminal_id
		WHERE m.day<=$2 GROUP BY 1,2,3,m.day,5 ORDER BY m.day,2,3,5 LIMIT 300`, company, until)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[OnTheWay])
	if err != nil {
		return nil, err
	}
	names := map[int64]string{}
	if rows, err = s.pool.Query(ctx, `SELECT id,code||' '||name FROM accounts WHERE id=ANY($1)`, accountsOf(list)); err != nil {
		return nil, err
	}
	var id int64
	var name string
	if _, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error { names[id] = name; return nil }); err != nil {
		return nil, err
	}
	for i := range list {
		list[i].Account = names[list[i].AccountID]
	}
	return list, nil
}

func accountsOf(list []OnTheWay) []int64 {
	out := make([]int64, len(list))
	for i, m := range list {
		out[i] = m.AccountID
	}
	return out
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

// Settle records that chosen money of the till has reached a bank account. What is missing is the charge of the bank.
func (s *Service) Settle(ctx context.Context, actor Actor, in Arrival) error {
	in.Note = shared.CleanText(strings.TrimSpace(in.Note), 500)
	switch {
	case len(in.Money) == 0 || len(in.Money) > 300:
		return ErrNoRows
	case in.Day.IsZero():
		return ErrDate
	case in.Booked && in.Note == "":
		return ErrWhy
	}
	if in.Request == uuid.Nil {
		in.Request = uuid.New()
	}
	var bank BankAccount
	received := fx.Decimal{}
	if !in.Booked {
		var err error
		if received, err = amountOf(in.Received); err != nil || received.Cmp(fx.Decimal{}) <= 0 {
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
		var settlement int64
		err := tx.QueryRow(ctx, `INSERT INTO pos_settlements(company_id,request,bank_account_id,day,gross,received,note,created_by) VALUES($1,$2,NULLIF($3::bigint,0),$4,0,$5::numeric,$6,$7) RETURNING id`,
			actor.CompanyID, in.Request, bank.ID, in.Day, received.String(), in.Note, actor.UserID).Scan(&settlement)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return ErrTwice
		}
		if err != nil {
			return err
		}
		gross, moves := fx.Decimal{}, map[int64]fx.Decimal{}
		slices.Sort(in.Money) // everybody locks in one order
		for _, name := range slices.Compact(in.Money) {
			money, ok := parseOnTheWay(name)
			if !ok {
				return ErrInvalid
			}
			var amount string
			if err := tx.QueryRow(ctx, `WITH came AS (UPDATE pos_payments SET settlement_id=$6 WHERE id IN (SELECT p.id`+taken+ofGroup+soldOn+`=$5 FOR UPDATE OF p) RETURNING amount),
					went AS (UPDATE pos_refund_payments b SET settlement_id=$6 WHERE (b.refund_id,b.method) IN (SELECT p.refund_id,p.method`+givenBack+ofGroup+`r.created_at::date=$5 FOR UPDATE OF p) RETURNING amount)
				SELECT (COALESCE((SELECT SUM(amount) FROM came),0)-COALESCE((SELECT SUM(amount) FROM went),0))::numeric(20,2)::text`,
				actor.CompanyID, money.TerminalID, money.Method, money.AccountID, money.Day, settlement).Scan(&amount); err != nil {
				return err
			}
			if amount != money.Amount {
				return ErrMoneyChanged
			}
			value, err := fx.ParseDecimal(amount)
			if err != nil {
				return err
			}
			gross, moves[money.AccountID] = gross.Add(value), moves[money.AccountID].Sub(value)
		}
		if _, err := tx.Exec(ctx, `UPDATE pos_settlements SET gross=$2::numeric WHERE id=$1`, settlement, gross.String()); err != nil {
			return err
		}
		meta := map[string]any{"gross": gross.String(), "received": received.String(), "note": in.Note, "booked_before": in.Booked}
		if in.Booked {
			return s.record(ctx, tx, actor, "till_money.marked", "pos_settlement", strconv.FormatInt(settlement, 10), meta)
		}
		fee := gross.Sub(received)
		if fee.Cmp(fx.Decimal{}) < 0 {
			return ErrTooMuch
		}
		if !fee.IsZero() {
			charges, err := mappings.NewRepository(tx).Get(ctx, "POS", "pos.fee")
			if err != nil {
				return err
			}
			moves[charges.AccountID] = moves[charges.AccountID].Add(fee)
		}
		moves[bank.GLAccountID] = moves[bank.GLAccountID].Add(received)
		journal, err := s.postMoves(ctx, tx, actor, in, moves)
		if err != nil {
			return err
		}
		if err := insert(ctx, tx, in.Request, bank.ID, Entry{Date: in.Day, Reference: in.Note}, received, "Uang kartu dan transfer dari kasir / Card and transfer money of the till", journal); err != nil {
			return err
		}
		meta["bank_account_id"], meta["journal_id"], meta["fee"] = bank.ID, journal, fee.String()
		return s.record(ctx, tx, actor, "till_money.settled", "pos_settlement", strconv.FormatInt(settlement, 10), meta)
	})
}

// postMoves posts what each account gains or loses. The till and the bank may share an account of the ledger, which
// then has nothing to move.
func (s *Service) postMoves(ctx context.Context, tx pgx.Tx, actor Actor, in Arrival, moves map[int64]fx.Decimal) (*int64, error) {
	period, err := OpenPeriod(ctx, tx, actor.CompanyID, in.Day)
	if err != nil {
		return nil, err
	}
	var lines []journals.PostingLineInput
	for _, id := range sortedKeys(moves) {
		switch amount := moves[id]; amount.Cmp(fx.Decimal{}) {
		case 1:
			lines = append(lines, journals.PostingLineInput{AccountID: id, DebitDecimal: amount})
		case -1:
			lines = append(lines, journals.PostingLineInput{AccountID: id, CreditDecimal: negative(amount)})
		}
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

func sortedKeys(moves map[int64]fx.Decimal) []int64 {
	keys := make([]int64, 0, len(moves))
	for id := range moves {
		keys = append(keys, id)
	}
	slices.Sort(keys)
	return keys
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
	if why = shared.CleanText(strings.TrimSpace(why), 500); why == "" {
		return ErrWhy
	}
	if day.IsZero() {
		return ErrDate
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var request uuid.UUID
		var bank *int64
		var amount string
		var undone bool
		err := tx.QueryRow(ctx, `SELECT request,bank_account_id,received::text,undone_at IS NOT NULL FROM pos_settlements WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, actor.CompanyID).Scan(&request, &bank, &amount, &undone)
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
			var journal *int64
			var posted time.Time
			if err := tx.QueryRow(ctx, `SELECT gl_journal_id,date FROM bank_transactions WHERE id=$1`, request).Scan(&journal, &posted); err != nil {
				return err
			}
			if day.Before(posted) {
				return ErrDate
			}
			period, err := OpenPeriod(ctx, tx, actor.CompanyID, day)
			if err != nil {
				return err
			}
			if journal != nil {
				entry, err := s.ledger.ReverseSourceInTx(ctx, tx, journals.SourceReversal{CompanyID: actor.CompanyID, SourceModule: moduleTill, SourceID: request, PeriodID: period, Date: day, Memo: "Taken back: card and transfer money of the till", PostedBy: actor.UserID})
				if err != nil {
					return err
				}
				journal = &entry.ID
			}
			if err := insert(ctx, tx, uuid.NewSHA1(request, []byte("undone")), *bank, Entry{Date: day, Reference: why}, negative(received), "Dibatalkan: uang kartu dan transfer dari kasir / Taken back: card and transfer money of the till", journal); err != nil {
				return err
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
	money, err := h.service.TillMoney(r.Context(), company, until)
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
	h.render(w, r, "pages/finance/banking/till.html", "Uang kartu dari kasir / Card money of the till", http.StatusOK, map[string]any{"Money": money, "Accounts": accounts, "Settlements": settlements, "Currency": base, "Until": until})
}

func (h *Handler) settle(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	request, _ := uuid.Parse(r.FormValue("request"))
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
