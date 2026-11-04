package outbox

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrPermanent marks a handler failure that no retry can fix (for example an
// event that names a record of another company). Handlers wrap it with
// fmt.Errorf("...: %w", ErrPermanent); the dispatcher then records the error
// and stops retrying the event. Transient failures must be returned without
// it so the event is retried.
var ErrPermanent = errors.New("outbox: permanent handler failure")

// maxPublishAttempts is the claim ceiling of ClaimPending: events at or above
// it are never claimed again.
const maxPublishAttempts = 10

// Handler processes an outbox event.
type Handler func(ctx context.Context, event Event) error

type eventStore interface {
	ClaimPending(ctx context.Context, limit int, held []string) ([]Event, error)
	MarkPublished(ctx context.Context, id int64) error
	MarkFailed(ctx context.Context, id int64, errStr string) error
	// MarkPermanentlyFailed records errStr and sets publish_attempts to the
	// claim ceiling so the event is never claimed again.
	MarkPermanentlyFailed(ctx context.Context, id int64, errStr string) error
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

// Hold parks event types: held events are never claimed, so their attempts,
// errors and published state stay untouched until the hold is removed.
func (d *Dispatcher) Hold(eventTypes ...string) {
	d.held = append(d.held, eventTypes...)
}

// ProcessPending claims up to limit events and dispatches them.
func (d *Dispatcher) ProcessPending(ctx context.Context, limit int) error {
	// Never pass a nil slice: pgx encodes it as SQL NULL (see ClaimPending).
	events, err := d.store.ClaimPending(ctx, limit, append([]string{}, d.held...))
	if err != nil {
		return err
	}
	for _, e := range events {
		d.processEvent(ctx, e)
	}
	return nil
}

func (s *postgresEventStore) ClaimPending(ctx context.Context, limit int, held []string) ([]Event, error) {
	// A simple approach: we find all companies, then process events per company.
	// In a real multi-tenant system we'd iterate over active companies.
	// For now, let's just use a direct SQL update to claim the oldest unpublished events.
	rows, err := s.pool.Query(ctx, `
		WITH claimed AS (
			SELECT id
			FROM outbox_events
			WHERE published_at IS NULL AND publish_attempts < $3
			  -- pgx encodes a nil []string as NULL and event_type = ANY(NULL) is NULL,
			  -- so COALESCE keeps an absent hold list from blocking every claim.
			  AND NOT (event_type = ANY(COALESCE($2::text[], '{}')))
			ORDER BY created_at ASC
			FOR UPDATE SKIP LOCKED
			LIMIT $1
		)
		UPDATE outbox_events o
		SET publish_attempts = publish_attempts + 1
		FROM claimed
		WHERE o.id = claimed.id
		RETURNING o.id, o.company_id, o.correlation_id, o.causation_id, o.event_type,
		          o.aggregate_type, o.aggregate_id, o.aggregate_version, o.payload, o.idempotency_key, o.created_at, o.publish_attempts
	`, limit, held, maxPublishAttempts)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(
			&e.ID, &e.CompanyID, &e.CorrelationID, &e.CausationID, &e.EventType,
			&e.AggregateType, &e.AggregateID, &e.AggregateVersion, &e.Payload, &e.IdempotencyKey, &e.CreatedAt, &e.PublishAttempts,
		); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close() // Close early so we can do further queries
	return events, nil
}

func (d *Dispatcher) processEvent(ctx context.Context, e Event) {
	handlers := d.handlers[e.EventType]
	if len(handlers) == 0 {
		// No handlers registered, just mark as published (or keep it pending?)
		// Usually we mark as published to avoid blocking the queue if it's an event no one cares about anymore.
		d.markPublished(ctx, e.ID)
		return
	}

	var hasError error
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
		d.markFailed(ctx, e.ID, hasError.Error(), permanent)
	} else {
		d.markPublished(ctx, e.ID)
	}
}

func (d *Dispatcher) markPublished(ctx context.Context, id int64) {
	err := d.store.MarkPublished(ctx, id)
	if err != nil {
		if d.logger != nil {
			d.logger.Error("failed to mark event published", slog.Int64("event_id", id), slog.Any("error", err))
		}
	}
}

// markFailed records a handler failure. A permanent failure is never claimed
// again; any other failure is retried until publish_attempts reaches the
// claim ceiling.
func (d *Dispatcher) markFailed(ctx context.Context, id int64, errStr string, permanent bool) {
	// Let's cap the error string length
	if len(errStr) > 2000 {
		errStr = errStr[:2000]
	}
	var err error
	if permanent {
		err = d.store.MarkPermanentlyFailed(ctx, id, errStr)
	} else {
		err = d.store.MarkFailed(ctx, id, errStr)
	}
	if err != nil {
		if d.logger != nil {
			d.logger.Error("failed to mark event failed", slog.Int64("event_id", id), slog.Any("error", err))
		}
	}
}

func (s *postgresEventStore) MarkPublished(ctx context.Context, id int64) error {
	_, err := s.pool.Exec(ctx, "UPDATE outbox_events SET published_at = NOW() WHERE id = $1", id)
	return err
}

func (s *postgresEventStore) MarkFailed(ctx context.Context, id int64, errStr string) error {
	_, err := s.pool.Exec(ctx, "UPDATE outbox_events SET last_error = $2 WHERE id = $1", id, errStr)
	return err
}

func (s *postgresEventStore) MarkPermanentlyFailed(ctx context.Context, id int64, errStr string) error {
	_, err := s.pool.Exec(ctx, "UPDATE outbox_events SET last_error = $2, publish_attempts = $3 WHERE id = $1", id, errStr, maxPublishAttempts)
	return err
}
