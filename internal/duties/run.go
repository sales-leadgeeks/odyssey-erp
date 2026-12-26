package duties

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// oneByOne is how many new things of a kind somebody gets a notice for each. More of them, as after an import or on the
// day on which these notices begin, are one notice with the first few.
const oneByOne = 3

// Notifier sends a notice to somebody, once for each key. *notifications.Dispatcher does.
type Notifier interface {
	Dispatch(context.Context, notifications.Message) error
}

// Teller tells people about their duties.
type Teller struct {
	pool     *pgxpool.Pool
	notifier Notifier
	told     *notifications.Repository
	served   func(route string) bool
}

// NewTeller has notices sent about the pages that a release serves.
func NewTeller(pool *pgxpool.Pool, notifier Notifier, served func(route string) bool) *Teller {
	return &Teller{pool: pool, notifier: notifier, told: notifications.NewRepository(pool), served: served}
}

// TellSoon tells everybody what is new since the last time. It returns how many notices that were.
func (t *Teller) TellSoon(ctx context.Context) (int, error) {
	return t.each(Soon, func(duty Duty) (int, error) {
		type waiting struct {
			Company, Person   int64
			Count             int
			Keys              []string
			Names, Whys, URLs []string
		}
		people, err := rowsOf[waiting](ctx, t.pool, duty.Query, duty.Opens, duty.Manages, duty.Kind)
		if err != nil {
			return 0, err
		}
		sent := 0
		var failures []error
		for _, p := range people {
			msg := notifications.Message{RecipientID: p.Person, Type: duty.Kind, Title: duty.Title}
			if p.Count <= oneByOne {
				for i, key := range p.Keys {
					msg.DedupeKey, msg.Body, msg.URL = key, p.Names[i]+"\n"+p.Whys[i], p.URLs[i]
					if err := t.notifier.Dispatch(ctx, msg); err != nil {
						failures = append(failures, err)
						continue
					}
					sent++
				}
				continue
			}
			// The same ones again if somebody stops the worker before it has noted them.
			msg.DedupeKey = fmt.Sprintf("many:%x", sha256.Sum256([]byte(strings.Join(p.Keys, "\n"))))
			msg.Body, msg.URL = few(p.Names, p.Count), shared.InCompany(duty.List, p.Company)
			err := t.notifier.Dispatch(ctx, msg)
			if err == nil {
				sent++
				err = t.told.RememberAll(ctx, p.Person, duty.Kind, p.Keys)
			}
			failures = append(failures, err)
		}
		return sent, errors.Join(failures...)
	})
}

// TellDaily tells everybody what is due soon or late on the day of now, once on that day.
func (t *Teller) TellDaily(ctx context.Context, now time.Time) (int, error) {
	today := shared.BusinessDate(now)
	return t.each(Daily, func(duty Duty) (int, error) {
		type waiting struct {
			Company, Person int64
			Count           int
			Names           []string
			Days            []time.Time
		}
		people, err := rowsOf[waiting](ctx, t.pool, duty.Query, duty.Opens, duty.Manages, today)
		if err != nil {
			return 0, err
		}
		sent := 0
		var failures []error
		for _, p := range people {
			if !duty.Undated {
				for i, day := range p.Days {
					p.Names[i] += " (" + day.Format(time.DateOnly) + ")"
				}
			}
			key := fmt.Sprintf("%d:%s", p.Company, today.Format(time.DateOnly))
			done, err := t.told.Told(ctx, p.Person, duty.Kind, key)
			if done {
				continue
			}
			if err == nil {
				err = t.notifier.Dispatch(ctx, notifications.Message{RecipientID: p.Person, Type: duty.Kind, DedupeKey: key, Title: duty.Title, Body: few(p.Names, p.Count), URL: shared.InCompany(duty.List, p.Company)})
			}
			if err != nil {
				failures = append(failures, err)
				continue
			}
			sent++
		}
		return sent, errors.Join(failures...)
	})
}

// each goes through the duties of what the release serves. One that fails does not keep the others.
func (t *Teller) each(duties []Duty, tell func(Duty) (int, error)) (int, error) {
	sent := 0
	var failures []error
	for _, duty := range duties {
		if !t.served(duty.Route) {
			continue
		}
		n, err := tell(duty)
		sent += n
		if err != nil {
			failures = append(failures, fmt.Errorf("duties: %s: %w", duty.Kind, err))
		}
	}
	return sent, errors.Join(failures...)
}

// few writes the first names, and how many there are beyond them.
func few(names []string, count int) string {
	text := strings.Join(names, "\n")
	if more := count - len(names); more > 0 {
		text += fmt.Sprintf("\n(+%d)", more)
	}
	return text
}

func rowsOf[T any](ctx context.Context, pool *pgxpool.Pool, query string, args ...any) ([]T, error) {
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}
