package forecasting

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// shownPayment is a payment of the last month, with what the program thinks of it.
type shownPayment struct {
	Key, Label, Currency string
	Day                  time.Time
	Link                 *Link
	Amount, Missing      string
	State                string // SEEN, ASSUMED, PARTLY, UNSEEN, or what somebody said: YES or NO
	Rows                 int
	FirstRow             time.Time
	SaidBy               string
	SaidAt               *time.Time
}

func (p *payment) state() string {
	switch {
	case p.Said != nil && *p.Said:
		return "YES"
	case p.Said != nil:
		return "NO"
	case p.Missing == 0 && p.Assumed:
		return "ASSUMED"
	case p.Missing == 0:
		return "SEEN"
	case p.Missing == p.Cents:
		return "UNSEEN"
	}
	return "PARTLY"
}

// recordedPayments are those that the opening balance may have to be corrected for, the latest first.
func recordedPayments(ctx context.Context, tx pgx.Tx, company int64) ([]*payment, error) {
	if _, err := tx.Exec(ctx, withoutCompiling); err != nil {
		return nil, err
	}
	today := dateOnlyUTC(time.Now())
	bank, err := readStatement(ctx, tx, company, today, today.AddDate(1, 0, 0))
	if err != nil {
		return nil, err
	}
	list := slices.DeleteFunc(bank.payments, func(p *payment) bool { return p.Cents > 0 || !p.reported(today) })
	slices.Reverse(list)
	return list, nil
}

func (p *Pages) payments(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	var list []*payment
	err := pgx.BeginTxFunc(r.Context(), p.pool, booksAtOnce, func(tx pgx.Tx) (err error) {
		list, err = recordedPayments(r.Context(), tx, identity.CompanyID)
		return err
	})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	granted := p.granted(r)
	// What the program could not tell comes first.
	slices.SortStableFunc(list, func(a, b *payment) int { return urgency[a.state()] - urgency[b.state()] })
	page := pageOf(r.URL.Query().Get("page"))
	first := min((page-1)*linesPerPage, len(list))
	last := min(first+linesPerPage, len(list))
	shown := make([]shownPayment, 0, linesPerPage)
	for _, one := range list[first:last] {
		s := shownPayment{Key: one.Key, Label: one.Label, Currency: one.Currency, Day: one.Day, Link: linkTo(one.Ref, granted), Amount: amountOf(one.Cents), Missing: amountOf(one.Missing), State: one.state(), Rows: len(one.rows), SaidBy: one.SaidBy, SaidAt: one.SaidAt}
		if len(one.rows) > 0 {
			s.FirstRow = one.rows[0].Day
		}
		shown = append(shown, s)
	}
	p.render(w, r, http.StatusOK, "payments", "Pembayaran dan mutasi bank / Payments and the statement", map[string]any{"Payments": shown, "Manage": anyOf(shared.PermFinanceForecastManage, granted),
		"Page": page, "First": first + 1, "Until": last, "Count": len(list), "Earlier": page > 1, "Later": last < len(list)})
}

var urgency = map[string]int{"UNSEEN": 0, "PARTLY": 0, "ASSUMED": 1, "NO": 2, "YES": 2, "SEEN": 3}

// answer keeps what somebody says about a payment, or forgets it.
func (p *Pages) answer(w http.ResponseWriter, r *http.Request) {
	identity, _ := shared.IdentityFromContext(r.Context())
	err := p.Answer(r.Context(), identity, r.PostFormValue("payment"), r.PostFormValue("answer"))
	p.done(w, r, PaymentsPath, "Tercatat; perbarui prakiraan untuk melihatnya di sana / Recorded; refresh the forecast to see it there", err)
}

// Answer keeps whether a payment is on the statement: "yes" or "no", or "undo" for what was said before.
func (s *Scenarios) Answer(ctx context.Context, by shared.RequestIdentity, key, answer string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		list, err := recordedPayments(ctx, tx, by.CompanyID)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(list, func(p *payment) bool { return p.Key == key })
		if at < 0 {
			return ErrNotFound
		}
		q, action, rows := sqlc.New(tx), "create", int64(0)
		switch answer {
		case "yes", "no":
			rows, err = q.AnswerForecastPayment(ctx, sqlc.AnswerForecastPaymentParams{CompanyID: by.CompanyID, Payment: key, OnStatement: answer == "yes", SaidBy: pgtype.Int8{Int64: by.UserID, Valid: true}})
		case "undo":
			action = "delete"
			rows, err = q.ForgetForecastPaymentAnswer(ctx, sqlc.ForgetForecastPaymentAnswerParams{CompanyID: by.CompanyID, Payment: key})
		default:
			return invalid("Pilih jawabannya / Choose the answer")
		}
		if err != nil {
			return err
		}
		if rows == 0 {
			return shared.ErrChangedMeanwhile // somebody else was first
		}
		if err := q.TouchForecastScenarios(ctx, by.CompanyID); err != nil {
			return err
		}
		id, _ := strconv.ParseInt(key[strings.IndexByte(key, ':')+1:], 10, 64)
		return record(ctx, tx, by, action, "forecast_payment_answer", id, map[string]any{"payment": key, "document": list[at].Label, "amount": amountOf(list[at].Cents), "currency": list[at].Currency, "answer": answer, "before": list[at].state()})
	})
}
