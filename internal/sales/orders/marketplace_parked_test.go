package orders

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

type fakeRegistrar struct {
	held       []string
	registered map[string][]outbox.Handler
}

func newFakeRegistrar() *fakeRegistrar {
	return &fakeRegistrar{registered: make(map[string][]outbox.Handler)}
}

func (f *fakeRegistrar) Register(eventType string, h outbox.Handler) {
	f.registered[eventType] = append(f.registered[eventType], h)
}

func (f *fakeRegistrar) Hold(eventTypes ...string) { f.held = append(f.held, eventTypes...) }

func TestParkMarketplaceImportHoldsCreatedAndAcknowledgesUpdated(t *testing.T) {
	reg := newFakeRegistrar()
	ParkMarketplaceImport(reg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if want := []string{"ecommerce.order.created"}; !reflect.DeepEqual(reg.held, want) {
		t.Fatalf("held=%v want %v", reg.held, want)
	}
	if len(reg.registered) != 1 || len(reg.registered["ecommerce.order.updated"]) != 1 {
		t.Fatalf("registered=%v, want exactly one ecommerce.order.updated handler", reg.registered)
	}
	if err := reg.registered["ecommerce.order.updated"][0](context.Background(), outbox.Event{ID: 1}); err != nil {
		t.Fatalf("updated handler must be a no-op returning nil, got %v", err)
	}
}

func TestRegisterOutboxHandlersStillRegistersBothEventTypes(t *testing.T) {
	reg := newFakeRegistrar()
	RegisterOutboxHandlers(reg, nil)
	if len(reg.registered[MarketplaceOrderCreatedEvent]) != 1 || len(reg.registered[MarketplaceOrderUpdatedEvent]) != 1 {
		t.Fatalf("registered=%v", reg.registered)
	}
	if len(reg.held) != 0 {
		t.Fatalf("RegisterOutboxHandlers must not hold anything, held=%v", reg.held)
	}
}
