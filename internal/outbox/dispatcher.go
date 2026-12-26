package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ErrPermanent marks a handler failure that no retry can fix (for example an
// event that names a record of another company). Handlers wrap it with
// fmt.Errorf("...: %w", ErrPermanent); the dispatcher then records the error
// and stops retrying the event. Transient failures must be returned without
// it so the event is retried.
var ErrPermanent = errors.New("outbox: permanent handler failure")

// ErrNobodyHandles is recorded with an event that no module takes. It is parked rather than
// counted as delivered, so that it is there when something does.
var ErrNobodyHandles = fmt.Errorf("outbox: nothing handles this event: %w", ErrPermanent)

// maxPublishAttempts is the claim ceiling of ClaimNext: events at or above it are never
// claimed again. idx_outbox_events_due names it as well.
const maxPublishAttempts = 10

// Handler processes an outbox event.
type Handler func(ctx context.Context, event Event) error

type eventStore interface {
	// ClaimNext leases the next event that is due for ten minutes, or returns false.
	ClaimNext(ctx context.Context, held []string) (Event, bool, error)
	MarkPublished(ctx context.Context, companyID, id int64) error
	MarkFailed(ctx context.Context, companyID, id int64, errStr string) error
	// MarkPermanentlyFailed records errStr and sets publish_attempts to the
	// claim ceiling so the event is never claimed again.
	MarkPermanentlyFailed(ctx context.Context, companyID, id int64, errStr string) error
}

type postgresEventStore struct {
	pool *pgxpool.Pool
}

// Dispatcher polls and routes outbox events to registered handlers.
type Dispatcher struct {
	pool     *pgxpool.Pool
	repo     *Repository
	logger   *slog.Logger
	handlers map[string][]Handler
	store    eventStore
	held     []string
	ignored  map[string]bool
}

// NewDispatcher constructs a Dispatcher.
func NewDispatcher(pool *pgxpool.Pool, repo *Repository, logger *slog.Logger) *Dispatcher {
	return &Dispatcher{
		pool:     pool,
		repo:     repo,
		logger:   logger,
		handlers: make(map[string][]Handler),
		store:    &postgresEventStore{pool: pool},
	}
}

// Register adds a handler for a specific event type.
func (d *Dispatcher) Register(eventType string, handler Handler) {
	d.handlers[eventType] = append(d.handlers[eventType], handler)
}

// Ignore names event types that need no handling. They count as delivered.
func (d *Dispatcher) Ignore(eventTypes ...string) {
	if d.ignored == nil {
		d.ignored = make(map[string]bool, len(eventTypes))
	}
	for _, eventType := range eventTypes {
		d.ignored[eventType] = true
	}
}

// Hold parks event types: held events are never claimed, so their attempts,
// errors and published state stay untouched until the hold is removed.
func (d *Dispatcher) Hold(eventTypes ...string) {
	d.held = append(d.held, eventTypes...)
}

// ProcessPending dispatches up to limit events that are due, one after the other: an event
// is leased only while it is handled.
func (d *Dispatcher) ProcessPending(ctx context.Context, limit int) error {
	for range limit {
		// Never pass a nil slice: pgx encodes it as SQL NULL (see ClaimNext).
		event, found, err := d.store.ClaimNext(ctx, append([]string{}, d.held...))
		if err != nil || !found {
			return err
		}
		d.processEvent(ctx, event)
	}
	return nil
}

func (s *postgresEventStore) ClaimNext(ctx context.Context, held []string) (Event, bool, error) {
	var e Event
	err := s.pool.QueryRow(ctx, `
		UPDATE outbox_events
		SET publish_attempts = publish_attempts + 1, next_attempt_at = NOW() + INTERVAL '10 minutes'
		WHERE id = (
			SELECT id FROM outbox_events e
			WHERE published_at IS NULL AND publish_attempts < 10 AND next_attempt_at <= NOW()
			  -- News about one payment are handled one after the other: a refund, that it failed, and the next one.
			  AND NOT (aggregate_type = 'PaymentIntent' AND EXISTS (SELECT 1 FROM outbox_events b
				WHERE b.aggregate_type = 'PaymentIntent' AND b.aggregate_id = e.aggregate_id AND b.id < e.id AND b.published_at IS NULL))
			  -- pgx encodes a nil []string as NULL and event_type = ANY(NULL) is NULL,
			  -- so COALESCE keeps an absent hold list from blocking every claim.
			  AND NOT (event_type = ANY(COALESCE($1::text[], '{}')))
			ORDER BY next_attempt_at, id
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)
		RETURNING id, company_id, correlation_id, causation_id, event_type,
		          aggregate_type, aggregate_id, aggregate_version, payload, idempotency_key, created_at, publish_attempts
	`, held).Scan(
		&e.ID, &e.CompanyID, &e.CorrelationID, &e.CausationID, &e.EventType,
		&e.AggregateType, &e.AggregateID, &e.AggregateVersion, &e.Payload, &e.IdempotencyKey, &e.CreatedAt, &e.PublishAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return Event{}, false, nil
	}
	return e, err == nil, err
}

func (d *Dispatcher) processEvent(ctx context.Context, e Event) {
	handlers := d.handlers[e.EventType]
	var hasError error
	if len(handlers) == 0 && !d.ignored[e.EventType] {
		hasError = ErrNobodyHandles
	}
	for _, h := range handlers {
		if err := h(ctx, e); err != nil {
			hasError = err
			break
		}
	}

	if hasError != nil {
		permanent := errors.Is(hasError, ErrPermanent)
		if d.logger != nil {
			d.logger.Warn("outbox handler failed", slog.Int64("event_id", e.ID), slog.String("event_type", e.EventType), slog.Bool("permanent", permanent), slog.Any("error", hasError))
		}
		d.markFailed(ctx, e, hasError.Error(), permanent)
	} else {
		d.markPublished(ctx, e)
	}
}

func (d *Dispatcher) markPublished(ctx context.Context, e Event) {
	err := d.store.MarkPublished(ctx, e.CompanyID, e.ID)
	if err != nil {
		if d.logger != nil {
			d.logger.Error("failed to mark event published", slog.Int64("event_id", e.ID), slog.Any("error", err))
		}
	}
}

// markFailed records a handler failure. A permanent failure is never claimed
// again; any other failure is retried until publish_attempts reaches the
// claim ceiling.
func (d *Dispatcher) markFailed(ctx context.Context, e Event, errStr string, permanent bool) {
	errStr = shared.CleanText(errStr, 2000)
	var err error
	if permanent {
		err = d.store.MarkPermanentlyFailed(ctx, e.CompanyID, e.ID, errStr)
	} else {
		err = d.store.MarkFailed(ctx, e.CompanyID, e.ID, errStr)
	}
	if err != nil {
		if d.logger != nil {
			d.logger.Error("failed to mark event failed", slog.Int64("event_id", e.ID), slog.Any("error", err))
		}
	}
}

func (s *postgresEventStore) MarkPublished(ctx context.Context, companyID, id int64) error {
	return shared.ChangedBy(s.pool.Exec(ctx, "UPDATE outbox_events SET published_at = NOW(), last_error = NULL WHERE id = $1 AND company_id = $2", id, companyID))
}

func (s *postgresEventStore) MarkFailed(ctx context.Context, companyID, id int64, errStr string) error {
	// It was claimed for the nth time: 2, 4, 8 minutes and so on, an hour at most. After the last time people deal with it.
	return shared.ChangedBy(s.pool.Exec(ctx, "UPDATE outbox_events SET last_error = $2, next_attempt_at = NOW() + CASE WHEN publish_attempts < $4 THEN LEAST(INTERVAL '1 minute' * (2 ^ publish_attempts), INTERVAL '1 hour') ELSE INTERVAL '0' END WHERE id = $1 AND company_id = $3", id, errStr, companyID, maxPublishAttempts))
}

func (s *postgresEventStore) MarkPermanentlyFailed(ctx context.Context, companyID, id int64, errStr string) error {
	return shared.ChangedBy(s.pool.Exec(ctx, "UPDATE outbox_events SET last_error = $2, publish_attempts = $3, next_attempt_at = NOW() WHERE id = $1 AND company_id = $4", id, errStr, maxPublishAttempts, companyID))
}
