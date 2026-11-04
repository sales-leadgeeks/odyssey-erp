package orders

import (
	"context"
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

// Marketplace outbox event types published by the commerce connectors.
const (
	MarketplaceOrderCreatedEvent = "ecommerce.order.created"
	MarketplaceOrderUpdatedEvent = "ecommerce.order.updated"
)

// OutboxRegistrar is the part of *outbox.Dispatcher the marketplace wiring needs.
type OutboxRegistrar interface {
	Register(eventType string, handler outbox.Handler)
	Hold(eventTypes ...string)
}

// ParkMarketplaceImport stops the worker from importing marketplace orders.
// Created events are held in the outbox (never claimed, attempts untouched) so
// they can be replayed later; updated events are acknowledged with a Debug
// no-op so no unbounded backlog accumulates.
func ParkMarketplaceImport(reg OutboxRegistrar, logger *slog.Logger) {
	reg.Hold(MarketplaceOrderCreatedEvent)
	reg.Register(MarketplaceOrderUpdatedEvent, func(ctx context.Context, _ outbox.Event) error {
		if logger != nil {
			logger.DebugContext(ctx, "marketplace order update sync not supported")
		}
		return nil
	})
}
