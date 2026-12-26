package outbox

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

type memoryEventStore struct {
	events    []Event
	claimErr  error
	published []int64
	failed    map[int64]string
	// permanent records the events marked permanently failed (attempts set
	// to the claim ceiling).
	permanent map[int64]string
	// claimed records the ids returned by ClaimNext, and heldArgs the
	// held argument of each call, so tests can assert the contract.
	claimed  []int64
	heldArgs [][]string
}

// ClaimNext mimics the SQL claim: held types are never returned and never have their
// attempts touched, and what has been claimed is leased.
func (s *memoryEventStore) ClaimNext(_ context.Context, held []string) (Event, bool, error) {
	s.heldArgs = append(s.heldArgs, held)
	if s.claimErr != nil {
		return Event{}, false, s.claimErr
	}
	for _, e := range s.events {
		if !slices.Contains(held, e.EventType) && !slices.Contains(s.claimed, e.ID) {
			s.claimed = append(s.claimed, e.ID)
			return e, true, nil
		}
	}
	return Event{}, false, nil
}

func (s *memoryEventStore) MarkPublished(_ context.Context, _, id int64) error {
	s.published = append(s.published, id)
	return nil
}

func (s *memoryEventStore) MarkFailed(_ context.Context, _, id int64, errStr string) error {
	if s.failed == nil {
		s.failed = make(map[int64]string)
	}
	s.failed[id] = errStr
	return nil
}

func (s *memoryEventStore) MarkPermanentlyFailed(_ context.Context, _, id int64, errStr string) error {
	if s.permanent == nil {
		s.permanent = make(map[int64]string)
	}
	s.permanent[id] = errStr
	return nil
}

// TestDispatcherParksWhatNobodyHandles: it used to count as delivered, so nothing ever said
// that it was lost.
func TestDispatcherParksWhatNobodyHandles(t *testing.T) {
	store := &memoryEventStore{events: []Event{{ID: 1, EventType: "sales.order.created"}, {ID: 2, EventType: "nobody"}, {ID: 3, EventType: "no need"}}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}
	dispatcher.Ignore("no need")
	var handled int
	dispatcher.Register("sales.order.created", func(_ context.Context, event Event) error {
		handled += int(event.ID)
		return nil
	})

	if err := dispatcher.ProcessPending(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if handled != 1 || !slices.Equal(store.published, []int64{1, 3}) || !strings.Contains(store.permanent[2], "nothing handles") {
		t.Fatalf("handled=%d published=%v parked=%v", handled, store.published, store.permanent)
	}
}

// TestDispatcherStopsAtItsLimit: the next sweep goes on.
func TestDispatcherStopsAtItsLimit(t *testing.T) {
	store := &memoryEventStore{events: []Event{{ID: 1, EventType: "a"}, {ID: 2, EventType: "a"}, {ID: 3, EventType: "a"}}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}
	dispatcher.Ignore("a")
	if err := dispatcher.ProcessPending(context.Background(), 2); err != nil || len(store.published) != 2 {
		t.Fatalf("published=%v error=%v", store.published, err)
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
	dispatcher.Ignore("anything")

	if err := dispatcher.ProcessPending(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if len(store.heldArgs) != 1 || store.heldArgs[0] == nil || len(store.heldArgs[0]) != 0 {
		t.Fatalf("held argument = %#v, want a non-nil empty slice", store.heldArgs)
	}
	if len(store.published) != 1 || store.published[0] != 1 {
		t.Fatalf("published=%v", store.published)
	}
}

// TestDispatcherMarksPermanentFailuresWithoutRetry: a handler error wrapping
// ErrPermanent is recorded through MarkPermanentlyFailed (attempts set to the
// claim ceiling, so the event is never claimed again), while a plain error
// is recorded through MarkFailed and stays retryable.
func TestDispatcherMarksPermanentFailuresWithoutRetry(t *testing.T) {
	store := &memoryEventStore{events: []Event{{ID: 1, EventType: "permanent"}, {ID: 2, EventType: "transient"}}}
	dispatcher := &Dispatcher{store: store, handlers: make(map[string][]Handler)}
	dispatcher.Register("permanent", func(context.Context, Event) error {
		return fmt.Errorf("invoice 9 belongs to another company: %w", ErrPermanent)
	})
	dispatcher.Register("transient", func(context.Context, Event) error {
		return errors.New("connection reset")
	})

	if err := dispatcher.ProcessPending(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	if got := store.permanent[1]; !strings.Contains(got, "another company") {
		t.Fatalf("permanent marks=%v, want event 1 marked permanently failed with its error", store.permanent)
	}
	if _, ok := store.failed[1]; ok {
		t.Fatalf("event 1 was marked retryable: failed=%v", store.failed)
	}
	if _, ok := store.permanent[2]; ok {
		t.Fatalf("event 2 (transient) was marked permanent: %v", store.permanent)
	}
	if store.failed[2] != "connection reset" {
		t.Fatalf("failed=%v, want event 2 marked retryable", store.failed)
	}
	if len(store.published) != 0 {
		t.Fatalf("published=%v, want none", store.published)
	}
}
