package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	// senders is how many requests are on their way at once, and perAddress how many of them to one address: what does
	// not answer keeps nobody else waiting.
	senders    = 6
	perAddress = 2
	// runFor is how long a run takes new deliveries. The next one begins every minute, and does nothing while another
	// one is at it.
	runFor = 45 * time.Second
	// deliveryLock is held by the run that delivers.
	deliveryLock = 7001252
)

type delivery struct {
	id, subscription int64
	companyID        int64
	eventID          uuid.UUID
	payload          []byte
	endpoint, secret string
	attempts         int
}

func (d delivery) address() string { return strconv.FormatInt(d.companyID, 10) + " " + d.endpoint }

// deliveryRun hands out what is due to several senders.
type deliveryRun struct {
	pool     *pgxpool.Pool
	until    time.Time
	mu       sync.Mutex
	finished *sync.Cond
	left     int
	count    int
	busy     map[string]int // requests on their way, by address
	served   []string       // addresses that had their turn, the last one at the end
	err      error
}

// DeliverDue sends up to limit webhook deliveries that are due, and returns how many were tried. What goes wrong with one
// of them is stored with it. Only one run delivers at a time, for less than a minute.
func (h *Handler) DeliverDue(ctx context.Context, client *http.Client, limit int) (int, error) {
	lock, err := h.pool.Acquire(ctx)
	if err != nil {
		return 0, err
	}
	defer lock.Release()
	var alone bool
	if err := lock.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, deliveryLock).Scan(&alone); err != nil || !alone {
		return 0, err
	}
	defer func() {
		if _, err := lock.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, deliveryLock); err != nil {
			_ = lock.Conn().Close(context.WithoutCancel(ctx)) // which gives it back as well
		}
	}()
	// What was sent, was given up, or waits for a paused address or a closed account is of no use after a month, and names people.
	for _, tidy := range []string{
		`DELETE FROM webhook_deliveries WHERE delivered_at<NOW()-INTERVAL '30 days' OR dead_lettered_at<NOW()-INTERVAL '30 days'`,
		`DELETE FROM webhook_deliveries d USING webhook_subscriptions s WHERE s.id=d.subscription_id AND (NOT s.active OR NOT EXISTS (SELECT 1 FROM users u WHERE u.id=s.created_by AND u.is_active)) AND d.delivered_at IS NULL AND d.dead_lettered_at IS NULL AND d.created_at<NOW()-INTERVAL '30 days'`,
	} {
		if _, err := h.pool.Exec(ctx, tidy); err != nil {
			return 0, err
		}
	}
	run := &deliveryRun{pool: h.pool, until: time.Now().Add(runFor), left: limit, busy: map[string]int{}}
	run.finished = sync.NewCond(&run.mu)
	var wait sync.WaitGroup
	for range senders {
		wait.Go(func() {
			for {
				d, ok := run.next(ctx)
				if !ok {
					return
				}
				status, err := h.send(ctx, client, d)
				run.done(ctx, d, status, err)
			}
		})
	}
	wait.Wait()
	return run.count, run.err
}

// next returns the oldest delivery of the address that has waited longest for its turn: one with thousands of them does not
// keep others from theirs. If all are busy, it waits until one of them is not. While the account of whoever subscribed is closed,
// nothing goes out.
func (r *deliveryRun) next(ctx context.Context) (d delivery, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		if r.err != nil || r.left <= 0 || time.Now().After(r.until) || ctx.Err() != nil {
			return d, false
		}
		busy, onTheirWay := []string{}, 0
		for address, n := range r.busy {
			if onTheirWay += n; n >= perAddress {
				busy = append(busy, address)
			}
		}
		// Leased while it is sent: longer than an address may take to answer.
		err := r.pool.QueryRow(ctx, `UPDATE webhook_deliveries d SET next_attempt_at=NOW()+INTERVAL '5 minutes'
			FROM webhook_subscriptions s
			WHERE s.id=d.subscription_id AND d.id=(
				SELECT w.id FROM webhook_subscriptions a CROSS JOIN LATERAL (
					SELECT q.id,q.next_attempt_at FROM webhook_deliveries q
					WHERE q.subscription_id=a.id AND q.delivered_at IS NULL AND q.dead_lettered_at IS NULL AND q.next_attempt_at<=NOW()
					ORDER BY q.next_attempt_at,q.id LIMIT 1) w
				WHERE a.active AND EXISTS (SELECT 1 FROM users u WHERE u.id=a.created_by AND u.is_active) AND (a.quiet_until IS NULL OR a.quiet_until<=NOW()) AND NOT (a.company_id||' '||a.endpoint=ANY($1::text[]))
				ORDER BY COALESCE(ARRAY_POSITION($2::text[],a.company_id||' '||a.endpoint),0),w.next_attempt_at,w.id LIMIT 1)
			RETURNING d.id,d.subscription_id,s.company_id,d.event_id,d.payload,s.endpoint,s.secret_ciphertext,d.attempt_count`, busy, append([]string{}, r.served...)).Scan(&d.id, &d.subscription, &d.companyID, &d.eventID, &d.payload, &d.endpoint, &d.secret, &d.attempts)
		switch {
		case err == nil:
			r.busy[d.address()]++
			r.served = append(slices.DeleteFunc(r.served, func(address string) bool { return address == d.address() }), d.address())
			r.left--
			r.count++
			return d, true
		case !errors.Is(err, pgx.ErrNoRows):
			r.err = err
			return d, false
		case onTheirWay == 0:
			return d, false
		}
		r.finished.Wait()
	}
}

// done stores how a delivery went.
func (r *deliveryRun) done(ctx context.Context, d delivery, status int, problem error) {
	stopped := ctx.Err() != nil
	ctx = context.WithoutCancel(ctx)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// The address comes before its deliveries, as on the page: another failure of it may give up this one.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM webhook_subscriptions WHERE company_id=$1 AND endpoint=$2 ORDER BY id FOR NO KEY UPDATE`, d.companyID, d.endpoint); err != nil {
			return err
		}
		switch {
		case problem == nil:
			_, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET attempt_count=attempt_count+1,response_status=$1,delivered_at=NOW(),last_error=NULL WHERE id=$2`, status, d.id)
			if err != nil {
				return err
			}
		case stopped: // by us, and not by the address
			_, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET next_attempt_at=NOW() WHERE id=$1`, d.id)
			return err
		default:
			attempt := d.attempts + 1
			delay := time.Duration(1<<min(attempt, 6)) * time.Minute
			_, err := tx.Exec(ctx, `UPDATE webhook_deliveries SET attempt_count=$1,response_status=NULLIF($2,0),last_error=$3,next_attempt_at=$4,
				dead_lettered_at=CASE WHEN $1>=8 THEN NOW() END WHERE id=$5`, attempt, status, shared.CleanText(problem.Error(), 500), time.Now().Add(delay), d.id)
			if err != nil {
				return err
			}
		}
		if problem != nil && !errors.Is(problem, errOurs) && !refusesOnlyThis(status) {
			return leaveAlone(ctx, tx, d)
		}
		_, err := tx.Exec(ctx, `UPDATE webhook_subscriptions SET failures=0,quiet_until=NULL,failing_since=NULL WHERE company_id=$1 AND endpoint=$2 AND failures>0`, d.companyID, d.endpoint)
		return err
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.busy[d.address()]--; r.busy[d.address()] == 0 {
		delete(r.busy, d.address())
	}
	if err != nil && r.err == nil {
		r.err = err
	}
	r.finished.Broadcast()
}

// refusesOnlyThis reports whether an answer is about what was sent, such as 422, and not about the address: it still takes
// others.
func refusesOnlyThis(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests
}

// leaveAlone sends nothing to an address that does not answer for a minute, then two, four, and up to half an hour. What
// has waited for three days, during which the address has taken nothing, is given up. Days on which nobody has asked it, as
// the worker was off or the subscription paused, do not count.
func leaveAlone(ctx context.Context, tx pgx.Tx, d delivery) error {
	var hopeless bool
	err := tx.QueryRow(ctx, `WITH s AS (UPDATE webhook_subscriptions SET failures=failures+1,quiet_until=NOW()+INTERVAL '1 minute'*LEAST(2^LEAST(failures,10),30),
			failing_since=CASE WHEN quiet_until<NOW()-INTERVAL '1 day' THEN NOW() ELSE COALESCE(failing_since,NOW()) END
			WHERE company_id=$1 AND endpoint=$2 RETURNING failing_since)
		SELECT COALESCE(MIN(failing_since)<NOW()-INTERVAL '3 days',FALSE) FROM s`, d.companyID, d.endpoint).Scan(&hopeless)
	if err != nil || !hopeless {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE webhook_deliveries d SET dead_lettered_at=NOW(),last_error=COALESCE(d.last_error,'The address has not answered for three days') FROM webhook_subscriptions s
		WHERE s.id=d.subscription_id AND s.company_id=$1 AND s.endpoint=$2 AND d.delivered_at IS NULL AND d.dead_lettered_at IS NULL AND d.created_at<NOW()-INTERVAL '3 days'`, d.companyID, d.endpoint)
	return err
}
