package forecasting

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// shownPayment is a payment of the last month, with what the statement shows of it.
type shownPayment struct {
	Key, Label, Currency string
	Day                  time.Time
	Link                 *Link
	Amount, Missing      string
	State                string // SEEN by the program; LINKED or PARTLY by somebody; NONE of the rows, said somebody; UNSEEN, or OFF with its account
	Rows                 []shownRow
	Said                 bool // something was, which can be undone
	SaidBy               string
	SaidAt               time.Time
	Same                 []shownRow // which somebody may link to it, of the same amount: the first few
	Others               int        // and any others
}

// shownRow is a row of a statement, and why the program does not take it for the payment.
type shownRow struct {
	ID, Account, Description string
	Day                      time.Time
	Currency, Amount         string
	Elsewhere                bool   // it was booked to an account to which no payments go
	OtherAccount             bool   // it is on another bank account than the payment names
	Entry                    bool   // it is the same money as an entry that was recorded before
	ByHand                   bool   // it is an entry that somebody has made
	For                      string // the payment that it is
	Linked, Refused          bool   // somebody said that it is this payment, or that it is not
}

func (p *payment) state() string {
	switch {
	case p.linked && p.missing == 0:
		return "LINKED"
	case p.missing == 0:
		return "SEEN"
	case p.Off:
		return "OFF"
	case p.linked:
		return "PARTLY"
	case len(p.refused) > 0:
		return "NONE"
	}
	return "UNSEEN"
}

func (p *payment) takenOff() bool { return p.missing != 0 && !p.Off }

// asSeen changes whenever somebody says something about the payment.
func (p *payment) asSeen() string {
	var last int64
	for _, l := range p.said {
		last = max(last, l.SaidAt.UnixMicro())
	}
	return fmt.Sprintf("%d.%d", len(p.said), last)
}

func (p *payment) shown(row *bankRow) shownRow {
	s := shownRow{ID: row.ID, Account: row.Name, Description: row.Description, Day: row.Day, Currency: row.Currency, Amount: amountOf(row.Cents), Elsewhere: row.Elsewhere, OtherAccount: p.Account != 0 && p.Account != row.Account, Entry: row.entry, ByHand: row.State == "RECORDED", Refused: p.refused[row.ID]}
	for _, other := range row.payments {
		if other == p {
			s.Linked = p.linked
		} else {
			s.For = other.Label
		}
	}
	return s
}

// recordedPayments are those that the opening balance may have to be corrected for, the latest first.
func recordedPayments(ctx context.Context, tx pgx.Tx, company int64) (*statement, []*payment, error) {
	if _, err := tx.Exec(ctx, withoutCompiling); err != nil {
		return nil, nil, err
	}
	today := dateOnlyUTC(time.Now())
	bank, err := readStatement(ctx, tx, company, today, today.AddDate(1, 0, 0))
	if err != nil {
		return nil, nil, err
	}
	list := slices.DeleteFunc(slices.Clone(bank.payments), func(p *payment) bool { return p.Cents > 0 || !p.reported(today) })
	slices.Reverse(list)
	return bank, list, nil
}

// payments lists the payments of the last month, or lets somebody choose the rows of one.
func (p *Pages) payments(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	granted := p.granted(r)
	manage := anyOf(shared.PermFinanceForecastManage, granted)
	choose := manage && anyOf(shared.PermFinanceGLView, granted) // whoever may not see the statement does not see its rows here
	var bank *statement
	var list []*payment
	err := pgx.BeginTxFunc(r.Context(), p.pool, booksAtOnce, func(tx pgx.Tx) (err error) {
		bank, list, err = recordedPayments(r.Context(), tx, identity.CompanyID)
		return err
	})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	data := map[string]any{"Manage": manage, "Choose": choose}
	page := pageOf(r.URL.Query().Get("page"))
	part := func(count int) (first, last int) {
		first = min((page-1)*linesPerPage, count)
		last = min(first+linesPerPage, count)
		data["Page"], data["First"], data["Until"], data["Count"], data["Earlier"], data["Later"] = page, first+1, last, count, page > 1, last < count
		return first, last
	}
	show := func(one *payment) shownPayment {
		s := shownPayment{Key: one.Key, Label: one.Label, Currency: one.Currency, Day: one.Day, Link: linkTo(one.Ref, granted), Amount: amountOf(one.Cents), Missing: amountOf(one.missing), State: one.state(), Said: len(one.said) > 0}
		for _, row := range one.rows {
			s.Rows = append(s.Rows, one.shown(row))
		}
		slices.SortStableFunc(s.Rows, func(a, b shownRow) int { return a.Day.Compare(b.Day) })
		for _, l := range one.said {
			if l.Ended == "" && l.SaidAt.After(s.SaidAt) {
				s.SaidBy, s.SaidAt = l.SaidBy, l.SaidAt
			}
		}
		return s
	}
	if key := r.URL.Query().Get("payment"); key != "" && choose {
		at := slices.IndexFunc(list, func(p *payment) bool { return p.Key == key })
		if at < 0 {
			p.failed(w, r, ErrNotFound)
			return
		}
		rows := bank.candidates(list[at])
		first, last := part(len(rows))
		shown := make([]shownRow, 0, last-first)
		for _, row := range rows[first:last] {
			shown = append(shown, list[at].shown(row))
		}
		data["Payment"], data["Rows"], data["AsSeen"] = show(list[at]), shown, list[at].asSeen()
		p.render(w, r, http.StatusOK, "payment", "Baris mutasi dari pembayaran / Rows of a payment", data)
		return
	}
	// What somebody has to look at comes first.
	slices.SortStableFunc(list, func(a, b *payment) int { return attention[b.state()] - attention[a.state()] })
	first, last := part(len(list))
	shown := make([]shownPayment, 0, last-first)
	for _, one := range list[first:last] {
		s := show(one)
		if one.takenOff() {
			var same []*bankRow
			bank.offered(one, func(row *bankRow) {
				if row.Cents == one.Cents && row.Currency == one.Currency && !one.refused[row.ID] {
					same = append(same, row)
				} else {
					s.Others++
				}
			})
			slices.SortStableFunc(same, func(a, b *bankRow) int {
				return max(daysApart(one.Day, a.Day), daysApart(a.Day, one.Day)) - max(daysApart(one.Day, b.Day), daysApart(b.Day, one.Day))
			})
			for _, row := range same[:min(3, len(same))] {
				s.Same = append(s.Same, one.shown(row))
			}
			s.Others += len(same) - len(s.Same)
		}
		shown = append(shown, s)
	}
	month := time.Now().AddDate(0, 0, -unseenDays)
	data["Payments"], data["Ended"] = shown, slices.DeleteFunc(bank.ended, func(l link) bool { return l.SaidAt.Before(month) })
	p.render(w, r, http.StatusOK, "payments", "Pembayaran dan mutasi bank / Payments and the statement", data)
}

var attention = map[string]int{"UNSEEN": 2, "PARTLY": 2, "NONE": 1}

// Amount is that of the row of a link.
func (l link) Amount() string { return amountOf(l.Cents) }

// linkRows keeps what somebody says about a payment and rows of the statement.
func (p *Pages) linkRows(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	key, back := r.PostFormValue("payment"), PaymentsPath
	err := p.LinkRows(r.Context(), identity, key, RowsForm{AsSeen: r.PostFormValue("as_seen"), Answer: r.PostFormValue("answer"), Shown: r.PostForm["shown"], Chosen: r.PostForm["row"]})
	if err != nil && r.PostFormValue("answer") != "undo" {
		back += "?" + url.Values{"payment": {key}}.Encode()
	}
	p.done(w, r, back, "Tercatat; perbarui prakiraan untuk melihatnya di sana / Recorded; refresh the forecast to see it there", err)
}

// RowsForm is what somebody says: that the chosen ones of the rows on the page are the payment ("link"), that none of
// them is ("none"), or nothing any more ("undo"). AsSeen is what was said before, as the page showed it.
type RowsForm struct {
	AsSeen, Answer string
	Shown, Chosen  []string
}

// LinkRows keeps it. A row that comes later is not meant by "none".
func (s *Scenarios) LinkRows(ctx context.Context, by shared.RequestIdentity, key string, form RowsForm) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, by.CompanyID); err != nil {
			return err
		}
		bank, list, err := recordedPayments(ctx, tx, by.CompanyID)
		if err != nil {
			return err
		}
		meta := map[string]any{"payment": key, "answer": form.Answer}
		var forget []string // rows of which nothing is said any more
		at := slices.IndexFunc(list, func(p *payment) bool { return p.Key == key })
		if at < 0 { // it was undone, and what is left of it can only go
			for _, l := range bank.ended {
				if l.Payment == key && form.Answer == "undo" {
					forget, meta["document"] = append(forget, l.Row), l.Label
				}
			}
			if len(forget) == 0 {
				return ErrNotFound
			}
			return say(ctx, tx, by, sqlc.SayForecastPaymentRowsParams{Payment: key}, nil, forget, meta)
		}
		p := list[at]
		if p.asSeen() != form.AsSeen {
			return shared.ErrChangedMeanwhile
		}
		offered, rows := map[string]*bankRow{}, form.Shown
		for _, row := range bank.candidates(p) {
			offered[row.ID] = row
		}
		switch form.Answer {
		case "link":
			if rows = form.Chosen; len(rows) == 0 {
				return invalid("Pilih baris yang merupakan pembayaran ini, atau katakan bahwa tidak ada / Choose the rows that are this payment, or say that there is none")
			}
		case "none":
			if len(rows) == 0 {
				return invalid("Tidak ada baris di halaman ini / There are no rows on this page")
			}
		case "undo":
			rows = nil
		default:
			return invalid("Pilih jawabannya / Choose the answer")
		}
		var named []map[string]any
		said := map[string][]string{} // by what each of them is now
		for _, id := range rows {
			row := offered[id]
			if row == nil {
				return shared.ErrChangedMeanwhile // it is gone, or it was linked to another payment
			}
			named = append(named, map[string]any{"id": id, "day": row.Day.Format(time.DateOnly), "currency": row.Currency, "amount": amountOf(row.Cents)})
			said[row.was()] = append(said[row.was()], id)
		}
		for _, l := range p.said {
			// A box that is empty now, and links that have ended.
			if form.Answer == "undo" || l.Ended != "" || form.Answer == "link" && l.Is && slices.Contains(form.Shown, l.Row) && !slices.Contains(rows, l.Row) {
				forget = append(forget, l.Row)
			}
		}
		meta["document"], meta["amount"], meta["currency"], meta["rows"], meta["before"] = p.Label, amountOf(p.Cents), p.Currency, named, p.state()
		return say(ctx, tx, by, sqlc.SayForecastPaymentRowsParams{Payment: key, IsPayment: form.Answer == "link", Label: shared.CleanText(p.Label, 200)}, said, forget, meta)
	})
}

// say writes it down, for all scenarios. Said has rows by what they are now.
func say(ctx context.Context, tx pgx.Tx, by shared.RequestIdentity, about sqlc.SayForecastPaymentRowsParams, said map[string][]string, forget []string, meta map[string]any) error {
	gone, err := uuids(forget)
	if err != nil {
		return err
	}
	q := sqlc.New(tx)
	if err := q.ForgetForecastPaymentRows(ctx, sqlc.ForgetForecastPaymentRowsParams{CompanyID: by.CompanyID, Payment: about.Payment, BankTransactions: gone}); err != nil {
		return err
	}
	action := "delete"
	for was, rows := range said {
		action, about.CompanyID, about.SaidBy, about.Was = "update", by.CompanyID, by.UserID, was
		if about.BankTransactions, err = uuids(rows); err != nil {
			return err
		}
		if err := q.SayForecastPaymentRows(ctx, about); err != nil {
			return err
		}
	}
	if err := q.TouchForecastScenarios(ctx, by.CompanyID); err != nil {
		return err
	}
	id, _ := strconv.ParseInt(about.Payment[strings.IndexByte(about.Payment, ':')+1:], 10, 64)
	return record(ctx, tx, by, action, "forecast_payment_rows", id, meta)
}

func uuids(texts []string) ([]pgtype.UUID, error) {
	list := make([]pgtype.UUID, len(texts))
	for i, text := range texts {
		if err := list[i].Scan(text); err != nil {
			return nil, err
		}
	}
	return list, nil
}
