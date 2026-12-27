package marketplace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// The news of shops.
const (
	OrderCreated   = "ecommerce.order.created"
	OrderUpdated   = "ecommerce.order.updated"
	OrderCancelled = "ecommerce.order.cancelled"
)

// Registrar is the part of *outbox.Dispatcher that takes news.
type Registrar interface {
	Register(eventType string, handler outbox.Handler)
	Hold(eventTypes ...string)
}

// Park is what the release profiles do that have no pages for shops: new and cancelled orders are held, untouched, until
// a profile takes them that has. Updates are thrown away: the shop is asked for the order before anything is made of it.
func Park(news Registrar, logger *slog.Logger) {
	news.Hold(OrderCreated, OrderCancelled)
	news.Register(OrderUpdated, func(ctx context.Context, _ outbox.Event) error {
		if logger != nil {
			logger.DebugContext(ctx, "marketplace order update is not taken by this release profile")
		}
		return nil
	})
}

// Reader reads the order of a notice. *connectors.Service is one.
type Reader interface {
	ReadShopOrder(ctx context.Context, companyID, connectionID int64, payload []byte) (connectors.ShopOrder, error)
}

// Receiver stores what the shops say about their orders.
type Receiver struct {
	pool   *pgxpool.Pool
	reader Reader
}

// NewReceiver returns a receiver.
func NewReceiver(pool *pgxpool.Pool, reader Reader) *Receiver {
	return &Receiver{pool: pool, reader: reader}
}

// Register takes the news of shops, also those that an earlier release has held.
func (r *Receiver) Register(news Registrar) {
	for _, eventType := range []string{OrderCreated, OrderUpdated, OrderCancelled} {
		news.Register(eventType, r.receive)
	}
}

func (r *Receiver) receive(ctx context.Context, event outbox.Event) error {
	order, err := r.reader.ReadShopOrder(ctx, event.CompanyID, event.AggregateID, event.Payload)
	switch {
	case errors.Is(err, pgx.ErrNoRows), errors.Is(err, connectors.ErrUnreadableWebhook):
		return fmt.Errorf("marketplace: %w: %w", err, outbox.ErrPermanent)
	case err != nil:
		return fmt.Errorf("marketplace: read order: %w", err)
	}
	return store(ctx, r.pool, event.CompanyID, event.AggregateID, order)
}

// store keeps an order of a shop as the shop has it, unless something newer is known already. That an order was cancelled
// is kept in any case, as nothing takes it back.
func store(ctx context.Context, pool *pgxpool.Pool, companyID, connectionID int64, order connectors.ShopOrder) error {
	if order.Lines == nil {
		order.Lines = []connectors.ShopLine{}
	}
	state, problem := Waiting, ""
	switch {
	case order.CancelledAt != nil:
		state = Cancelled
	case order.Test:
		state, problem = Skipped, say("Pesanan uji", "A test order")
	}
	snapshot, contact := written(order), written(order.Contact)
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		if err := q.OpenShopSettings(ctx, sqlc.OpenShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
			return fmt.Errorf("marketplace: open settings: %w", err)
		}
		_, err := q.InsertShopOrder(ctx, sqlc.InsertShopOrderParams{RemoteID: order.ID, Name: order.Name, OrderedAt: at(order.OrderedAt), RemoteUpdatedAt: at(order.UpdatedAt), CancelledAt: atOrNever(order.CancelledAt),
			Currency: order.Currency, Total: order.Total, Snapshot: snapshot, Contact: contact, State: state, Problem: problem, ConnectionID: connectionID, CompanyID: companyID})
		if err == nil || !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		known, err := q.LockShopOrder(ctx, sqlc.LockShopOrderParams{ConnectionID: connectionID, CompanyID: companyID, RemoteID: order.ID})
		if err != nil {
			return fmt.Errorf("marketplace: lock order: %w", err)
		}
		change, changed := merge(known, order, snapshot, contact)
		if !changed {
			return nil
		}
		return q.UpdateShopOrder(ctx, change)
	})
}

// merge says what becomes of an order that is known when another notice of it arrives. Two of the same second are put in
// an order that does not depend on which of them came first.
func merge(known sqlc.MarketplaceOrder, order connectors.ShopOrder, snapshot, contact []byte) (sqlc.UpdateShopOrderParams, bool) {
	var before connectors.ShopOrder
	_ = json.Unmarshal(known.Snapshot, &before)
	newer := order.UpdatedAt.After(known.RemoteUpdatedAt.Time)
	if order.UpdatedAt.Equal(known.RemoteUpdatedAt.Time) {
		same := bytes.Compare(snapshot, written(before))
		if newer = same > 0; same == 0 && known.Contact != nil {
			var who *connectors.ShopContact
			_ = json.Unmarshal(known.Contact, &who)
			newer = bytes.Compare(contact, written(who)) > 0
		}
	}
	to := sqlc.UpdateShopOrderParams{Name: known.Name, OrderedAt: known.OrderedAt, RemoteUpdatedAt: known.RemoteUpdatedAt, CancelledAt: known.CancelledAt, Currency: known.Currency, Total: before.Total,
		Snapshot: known.Snapshot, Contact: known.Contact, State: known.State, Problem: known.Problem, ReviewedAt: known.ReviewedAt, ID: known.ID, CompanyID: known.CompanyID}
	if newer {
		to.Name, to.OrderedAt, to.RemoteUpdatedAt, to.Currency, to.Total, to.Snapshot, to.Contact = order.Name, at(order.OrderedAt), at(order.UpdatedAt), order.Currency, order.Total, snapshot, contact
	}
	ended := order.CancelledAt != nil && !known.CancelledAt.Valid
	if ended {
		to.CancelledAt, to.ReviewedAt = at(*order.CancelledAt), atOrNever(nil)
	}
	switch {
	case known.SalesOrderID.Valid: // the worker compares it with the sales order
	case known.State == Skipped && known.Problem == errNothingLeft.Text && newer && !to.CancelledAt.Valid: // something may be on it again
		to.State, to.Problem = Waiting, ""
	case known.State != Waiting && known.State != Problem:
	case to.CancelledAt.Valid:
		to.State, to.Problem = Cancelled, ""
	default: // it may be possible now
		to.State, to.Problem = Waiting, ""
	}
	return to, newer || ended
}
