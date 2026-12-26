package api

import (
	"context"
	"errors"
	"net/http"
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
	// What was sent or given up is of no use after a month, and names people. An address that has not answered for three
	// days is not going to.
	for _, tidy := range []string{
		`DELETE FROM webhook_deliveries WHERE delivered_at<NOW()-INTERVAL '30 days' OR dead_lettered_at<NOW()-INTERVAL '30 days'`,
		`UPDATE webhook_deliveries d SET dead_lettered_at=NOW(),last_error=COALESCE(d.last_error,'The address has not answered for three days') FROM webhook_subscriptions s
			WHERE s.id=d.subscription_id AND s.active AND s.failing_since<NOW()-INTERVAL '3 days' AND d.delivered_at IS NULL AND d.dead_lettered_at IS NULL AND d.created_at<NOW()-INTERVAL '1 hour'`,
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

// next returns the oldest delivery of an address that is not busy. If there are only others, it waits until one of them is
// not.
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
				WHERE a.active AND (a.quiet_until IS NULL OR a.quiet_until<=NOW()) AND NOT (a.company_id||' '||a.endpoint=ANY($1::text[]))
				ORDER BY w.next_attempt_at,w.id LIMIT 1)
			RETURNING d.id,d.subscription_id,s.company_id,d.event_id,d.payload,s.endpoint,s.secret_ciphertext,d.attempt_count`, busy).Scan(&d.id, &d.subscription, &d.companyID, &d.eventID, &d.payload, &d.endpoint, &d.secret, &d.attempts)
		switch {
		case err == nil:
			r.busy[d.address()]++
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

// done stores how a delivery went. After a failure its address is left alone, for longer every time.
func (r *deliveryRun) done(ctx context.Context, d delivery, status int, problem error) {
	ctx = context.WithoutCancel(ctx)
	var err error
	if problem == nil {
		_, err = r.pool.Exec(ctx, `UPDATE webhook_deliveries SET attempt_count=attempt_count+1,response_status=$1,delivered_at=NOW(),last_error=NULL WHERE id=$2`, status, d.id)
		if err == nil {
			_, err = r.pool.Exec(ctx, `UPDATE webhook_subscriptions SET failures=0,quiet_until=NULL,failing_since=NULL WHERE company_id=$1 AND endpoint=$2 AND failures>0`, d.companyID, d.endpoint)
		}
	} else {
		attempt := d.attempts + 1
		delay := time.Duration(1<<min(attempt, 6)) * time.Minute
		_, err = r.pool.Exec(ctx, `UPDATE webhook_deliveries SET attempt_count=$1,response_status=NULLIF($2,0),last_error=$3,next_attempt_at=$4,
			dead_lettered_at=CASE WHEN $1>=8 THEN NOW() END WHERE id=$5`, attempt, status, shared.CleanText(problem.Error(), 500), time.Now().Add(delay), d.id)
		if err == nil {
			_, err = r.pool.Exec(ctx, `UPDATE webhook_subscriptions SET failures=failures+1,quiet_until=NOW()+INTERVAL '1 minute'*LEAST(2^LEAST(failures,10),30),failing_since=COALESCE(failing_since,NOW())
				WHERE company_id=$1 AND endpoint=$2`, d.companyID, d.endpoint)
		}
	}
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
