package messaging

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

const (
	codeFor     = 10 * time.Minute
	codeTries   = 5
	codeEvery   = time.Minute
	codesAnHour = 3
	codesADay   = 6 // each costs money, and reaches somebody who may not have asked for it
)

// People keeps the numbers of those who work here. It implements notifications.Phones, whose page shows them.
type People struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	base    string
	hurry   func(context.Context) error
	logger  *slog.Logger
}

// NewPeople returns them. hurry has what waits sent at once, for somebody who waits for a code; otherwise it goes within a minute.
func NewPeople(pool *pgxpool.Pool, baseURL string, hurry func(context.Context) error, logger *slog.Logger) *People {
	return &People{pool: pool, queries: sqlc.New(pool), base: strings.TrimRight(baseURL, "/"), hurry: hurry, logger: logger}
}

var _ notifications.Phones = (*People)(nil)

// Show implements notifications.Phones.
func (p *People) Show(ctx context.Context, userID int64) (notifications.PhoneView, error) {
	var view notifications.PhoneView
	number, err := p.queries.UserNumber(ctx, userID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return view, fmt.Errorf("messaging: read the number: %w", err)
	default:
		view.Number, view.Proved, view.StoppedAt = masked(number.Number), number.ProvedAt.Valid, orNil(number.StoppedAt)
		view.Asked = !view.Proved && number.CodeUntil.Time.After(time.Now()) && number.CodeTries < codeTries
		last, err := p.queries.LatestMessageOfUser(ctx, sqlc.LatestMessageOfUserParams{UserID: who(userID), Codes: !view.Proved})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return view, fmt.Errorf("messaging: read the last message: %w", err)
		}
		if err == nil && last.State == "FAILED" && last.CreatedAt.Time.After(number.UpdatedAt.Time.Add(-time.Minute)) {
			view.Trouble = sentence(last.Reason)
		}
	}
	companies, err := p.companies(ctx, userID)
	if err != nil {
		return view, err
	}
	for _, company := range companies {
		found, err := ways(ctx, p.queries, userID, company)
		if err != nil {
			return view, err
		}
		for _, w := range found {
			if _, ok := w.template(Code, p.base); ok && !slices.Contains(view.Companies, w.name) {
				view.Companies = append(view.Companies, w.name)
			}
			for _, group := range notifications.Kinds {
				for _, kind := range group.Kinds {
					if _, ok := w.template(kind.Type, p.base); ok && notifications.ToPhones(kind.Type) {
						if view.Kinds == nil {
							view.Kinds = map[string]bool{}
						}
						view.Kinds[kind.Type] = true
					}
				}
			}
		}
	}
	return view, nil
}

func (p *People) companies(ctx context.Context, userID int64) ([]int64, error) {
	companies, err := p.queries.CompaniesOfUser(ctx, userID)
	if err != nil {
		return nil, fmt.Errorf("messaging: read the companies: %w", err)
	}
	return companies, nil
}

// Ask implements notifications.Phones: it sends a code to a number, which replaces the one that was there.
func (p *People) Ask(ctx context.Context, userID int64, typed string, agrees bool) error {
	number, ok := normal(typed)
	if !ok {
		return invalid("Tulis nomor dengan kode negara, misalnya +62 812 3456 7890 / Write the number with the code of its country, such as +62 812 3456 7890")
	}
	if !agrees {
		return invalid("Setujui dulu bahwa pesan boleh dikirim ke nomor ini / Agree first that messages may be sent to this number")
	}
	companies, err := p.companies(ctx, userID)
	if err != nil {
		return err
	}
	for _, company := range companies {
		found, err := ways(ctx, p.queries, userID, company)
		if err != nil {
			return err
		}
		for _, w := range found {
			t, ok := w.template(Code, p.base)
			if !ok {
				continue
			}
			if err := p.sendCode(ctx, w, t, userID, number); err != nil {
				return err
			}
			if p.hurry != nil {
				if err := p.hurry(ctx); err != nil { // it goes within a minute then
					p.logger.WarnContext(ctx, "send a code at once", slog.Any("error", err))
				}
			}
			return nil
		}
	}
	return invalid("Perusahaan Anda belum atau tidak dapat mengirim lewat WhatsApp sekarang / Your company does not send by WhatsApp, or cannot now")
}

func (p *People) sendCode(ctx context.Context, w way, t connectors.MessageTemplate, userID int64, number string) error {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return err
	}
	code := fmt.Sprintf("%06d", n)
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		// One at a time for each person, so that nobody gets more codes by asking at once.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR NO KEY UPDATE`, userID); err != nil {
			return err
		}
		q := sqlc.New(tx)
		sent, err := q.CodesSent(ctx, who(userID))
		if err != nil {
			return fmt.Errorf("messaging: count codes: %w", err)
		}
		if sent.Hour >= codesAnHour || sent.Day >= codesADay || time.Since(sent.Latest.Time) < codeEvery {
			return invalid("Terlalu banyak kode diminta; tunggu sebentar / Too many codes were asked for; wait a while")
		}
		was, err := q.UserNumber(ctx, userID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && was.ProvedAt.Valid && !was.StoppedAt.Valid && was.Number != number {
			if err := q.NoteUserConsent(ctx, sqlc.NoteUserConsentParams{UserID: who(userID), NumberShown: masked(was.Number), How: "another number"}); err != nil {
				return err
			}
		}
		until := time.Now().Add(codeFor)
		if err := q.AskUserNumber(ctx, sqlc.AskUserNumberParams{UserID: userID, Number: number, CodeHash: hashOf(userID, number, code), CodeUntil: at(until)}); err != nil {
			return fmt.Errorf("messaging: store the number: %w", err)
		}
		out := connectors.PhoneMessage{To: number, Template: t.Name, Language: t.Language}
		out.Values, out.Button = fillCode(t, code)
		return enqueue(ctx, q, w, userID, Code, fmt.Sprintf("code:%d", until.UnixNano()), out, nil)
	})
}

// Prove implements notifications.Phones.
func (p *People) Prove(ctx context.Context, userID int64, typed string) error {
	typed = strings.ReplaceAll(strings.TrimSpace(typed), " ", "")
	right := false
	err := pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		number, err := q.LockUserNumber(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if number.ProvedAt.Valid || !number.CodeUntil.Time.After(time.Now()) || number.CodeTries >= codeTries {
			return nil
		}
		if right = subtle.ConstantTimeCompare([]byte(hashOf(userID, number.Number, typed)), []byte(number.CodeHash)) == 1; !right {
			return q.WrongCode(ctx, userID)
		}
		if err := q.UserNumberProved(ctx, userID); err != nil {
			return err
		}
		return q.NoteUserConsent(ctx, sqlc.NoteUserConsentParams{UserID: who(userID), NumberShown: masked(number.Number), Given: true, How: "code entered on " + notifications.ChoicesPage})
	})
	if err != nil {
		return fmt.Errorf("messaging: prove the number: %w", err)
	}
	if !right {
		return invalid("Kode ini salah atau sudah tidak berlaku / This code is wrong, or not valid any more")
	}
	return nil
}

// Restart implements notifications.Phones: somebody who has written STOP wants messages again.
func (p *People) Restart(ctx context.Context, userID int64) error {
	return p.change(ctx, userID, true, "switched on again on "+notifications.ChoicesPage, func(q *sqlc.Queries) (bool, error) {
		changed, err := q.RestartUserNumber(ctx, userID)
		return changed > 0, err
	})
}

// Forget implements notifications.Phones.
func (p *People) Forget(ctx context.Context, userID int64) error {
	return p.change(ctx, userID, false, "removed on "+notifications.ChoicesPage, func(q *sqlc.Queries) (bool, error) { return true, q.ForgetUserNumber(ctx, userID) })
}

func (p *People) change(ctx context.Context, userID int64, given bool, how string, do func(q *sqlc.Queries) (bool, error)) error {
	return pgx.BeginFunc(ctx, p.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		number, err := q.LockUserNumber(ctx, userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if changed, err := do(q); err != nil || !changed || !number.ProvedAt.Valid {
			return err
		}
		return q.NoteUserConsent(ctx, sqlc.NoteUserConsentParams{UserID: who(userID), NumberShown: masked(number.Number), Given: given, How: how})
	})
}
