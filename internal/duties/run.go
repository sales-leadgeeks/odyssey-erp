package duties

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// oneByOne is how many new things of a kind somebody gets a notice for each. More of them, as after an import or on the
// day on which these notices begin, are one notice with the first few.
const oneByOne = 3

// Notifier sends notices to somebody, once for each key, also several with one email for an occasion.
// *notifications.Dispatcher does.
type Notifier interface {
	Dispatch(context.Context, notifications.Message) error
	DispatchTogether(ctx context.Context, subject, occasion string, msgs []notifications.Message) error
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
	off, err := modules.NewStore(t.pool).OffEverywhere(ctx)
	if err != nil {
		return 0, err
	}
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
			if off[p.Company].Hides(duty.List) {
				continue
			}
			msg := notifications.Message{RecipientID: p.Person, Type: duty.Kind, Title: duty.Title, CompanyID: p.Company}
			for i, name := range p.Names {
				p.Names[i] = duty.plain(name)
			}
			if p.Count <= oneByOne {
				for i, key := range p.Keys {
					msg.DedupeKey, msg.Body, msg.URL = key, notifications.Text(p.Names[i]+"\n"+p.Whys[i]), p.URLs[i]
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

// TellDaily tells everybody what is due soon or late on the day of now, once on that day: one notice for each kind and
// company, and one email with all of them. What a later run on that day finds stands in the app, and in the email of the
// next morning if it is still so.
func (t *Teller) TellDaily(ctx context.Context, now time.Time) (int, error) {
	today := shared.BusinessDate(now)
	off, err := modules.NewStore(t.pool).OffEverywhere(ctx)
	if err != nil {
		return 0, err
	}
	var people []int64 // in the order in which they came up
	news := map[int64][]notifications.Message{}
	_, err = t.each(Daily, func(duty Duty) (int, error) {
		type waiting struct {
			Company, Person int64
			Count           int
			Names           []string
			Days            []time.Time
		}
		found, err := rowsOf[waiting](ctx, t.pool, duty.Query, duty.Opens, duty.Manages, today)
		if err != nil {
			return 0, err
		}
		for _, p := range found {
			if off[p.Company].Hides(duty.List) {
				continue
			}
			for i, day := range p.Days {
				if p.Names[i] = duty.plain(p.Names[i]); !duty.Undated {
					p.Names[i] = notifications.AddToBoth(p.Names[i], " ("+day.Format(time.DateOnly)+")")
				}
			}
			key := fmt.Sprintf("%d:%s", p.Company, today.Format(time.DateOnly))
			if done, err := t.told.Told(ctx, p.Person, duty.Kind, key); err != nil {
				return 0, err
			} else if done {
				continue
			}
			if news[p.Person] == nil {
				people = append(people, p.Person)
			}
			news[p.Person] = append(news[p.Person], notifications.Message{RecipientID: p.Person, Type: duty.Kind, DedupeKey: key, Title: duty.Title, Body: few(p.Names, p.Count), URL: shared.InCompany(duty.List, p.Company), CompanyID: p.Company})
		}
		return 0, nil
	})
	sent, failures := 0, []error{err}
	for _, person := range people {
		if err := t.notifier.DispatchTogether(ctx, "Jatuh tempo dan terlambat hari ini / Due and late today", today.Format(time.DateOnly), news[person]); err != nil {
			failures = append(failures, err)
			continue
		}
		sent += len(news[person])
	}
	return sent, errors.Join(failures...)
}

// InOneBranch counts the people whose right to manage something is for one branch only. They do not hear of what nobody
// has, because the records do not say of which branch they are.
func (t *Teller) InOneBranch(ctx context.Context) (people int, err error) {
	var manage []string
	for _, duty := range slices.Concat(Soon, Daily) {
		if t.served(duty.Route) {
			manage = append(manage, duty.Manages...)
		}
	}
	err = t.pool.QueryRow(ctx, `SELECT COUNT(DISTINCT user_id)::int FROM (
			SELECT a.user_id,a.company_id,p.name FROM rbac_user_role_assignments a JOIN users u ON u.id=a.user_id AND u.is_active JOIN role_permissions g ON g.role_id=a.role_id JOIN permissions p ON p.id=g.permission_id
			WHERE p.name=ANY($1) AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) GROUP BY 1,2,3 HAVING BOOL_AND(a.branch_id IS NOT NULL)) x`, manage).Scan(&people)
	return people, err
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
func few(names []string, count int) notifications.Text {
	text := strings.Join(names, "\n")
	if more := count - len(names); more > 0 {
		text += fmt.Sprintf("\n(+%d)", more)
	}
	return notifications.Text(text)
}

func rowsOf[T any](ctx context.Context, pool *pgxpool.Pool, query string, args ...any) ([]T, error) {
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[T])
}
