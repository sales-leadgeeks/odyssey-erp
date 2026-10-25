package outbox

import (
	"context"
	"errors"
	"strings"
	"testing"
)

type memoryEventStore struct {
	events    []Event
	claimErr  error
	published []int64
	failed    map[int64]string
	// claimed records the ids returned by ClaimPending, and heldArgs the
	// held argument of each call, so tests can assert the contract.
	claimed  []int64
	heldArgs [][]string
}

// ClaimPending mimics the SQL claim: held types are never returned and never
// have their attempts touched.
func (s *memoryEventStore) ClaimPending(_ context.Context, _ int, held []string) ([]Event, error) {
	s.heldArgs = append(s.heldArgs, held)
	if s.claimErr != nil {
		return nil, s.claimErr
	}
	var out []Event
	for _, e := range s.events {
		skip := false
		for _, h := range held {
			if e.EventType == h {
				skip = true
			}
		}
		if skip {
			continue
		}
		out = append(out, e)
		s.claimed = append(s.claimed, e.ID)
	}
	return out, nil
}

func (s *memoryEventStore) MarkPublished(_ context.Context, id int64) error {
	s.published = append(s.published, id)
	return nil
}

func (s *memoryEventStore) MarkFailed(_ context.Context, id int64, errStr string) error {
	if s.failed == nil {
		s.failed = make(map[int64]string)
	}
	s.failed[id] = errStr
	return nil
}

func TestDispatcherPublishesHandledAndUnhandledEvents(t *testing.T) {
	store := &memoryEventStore{events: []Event{{ID: 1, EventType: "sales.order.created"}, {ID: 2, EventType: "ignored"}}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}
	var handled int
	dispatcher.Register("sales.order.created", func(_ context.Context, event Event) error {
		handled += int(event.ID)
		return nil
	})

	if err := dispatcher.ProcessPending(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if handled != 1 || len(store.published) != 2 || store.published[0] != 1 || store.published[1] != 2 {
		t.Fatalf("handled=%d published=%v", handled, store.published)
	}
}

func TestDispatcherRecordsHandlerFailureWithBoundedError(t *testing.T) {
	store := &memoryEventStore{events: []Event{{ID: 3, EventType: "failing"}}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}
	dispatcher.Register("failing", func(context.Context, Event) error {
		return errors.New(strings.Repeat("x", 2001))
	})

	if err := dispatcher.ProcessPending(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if len(store.published) != 0 || len(store.failed[3]) != 2000 {
		t.Fatalf("published=%v failedLength=%d", store.published, len(store.failed[3]))
	}
}

func TestDispatcherReturnsClaimErrors(t *testing.T) {
	dispatcher := &Dispatcher{store: &memoryEventStore{claimErr: errors.New("database unavailable")}, handlers: make(map[string][]Handler)}
	if err := dispatcher.ProcessPending(context.Background(), 10); err == nil || err.Error() != "database unavailable" {
		t.Fatalf("error=%v", err)
	}
}

func TestDispatcherHoldSkipsHeldEventTypes(t *testing.T) {
	store := &memoryEventStore{events: []Event{
		{ID: 1, EventType: "ecommerce.order.created"},
		{ID: 2, EventType: "sales.order.created"},
	}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}
	dispatcher.Hold("ecommerce.order.created")
	var handled []int64
	dispatcher.Register("ecommerce.order.created", func(_ context.Context, e Event) error {
		handled = append(handled, e.ID)
		return nil
	})
	dispatcher.Register("sales.order.created", func(_ context.Context, e Event) error {
		handled = append(handled, e.ID)
		return nil
	})

	if err := dispatcher.ProcessPending(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if len(store.claimed) != 1 || store.claimed[0] != 2 {
		t.Fatalf("claimed=%v, want [2]", store.claimed)
	}
	if len(handled) != 1 || handled[0] != 2 {
		t.Fatalf("handled=%v, want [2]", handled)
	}
	if len(store.published) != 1 || store.published[0] != 2 || len(store.failed) != 0 {
		t.Fatalf("published=%v failed=%v", store.published, store.failed)
	}
}

func TestDispatcherPassesNonNilHeldSliceWithoutHolds(t *testing.T) {
	store := &memoryEventStore{events: []Event{{ID: 1, EventType: "anything"}}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}

	if err := dispatcher.ProcessPending(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if len(store.heldArgs) != 1 || store.heldArgs[0] == nil || len(store.heldArgs[0]) != 0 {
		t.Fatalf("held argument = %#v, want a non-nil empty slice", store.heldArgs)
	}
	if len(store.published) != 1 || store.published[0] != 1 {
		t.Fatalf("published=%v", store.published)
	}
}
