package main

import (
	"context"
	"io"
	"log/slog"
	"reflect"
	"testing"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

type recordingRegistrar struct {
	held       []string
	registered map[string]outbox.Handler
}

func (r *recordingRegistrar) Register(eventType string, h outbox.Handler) {
	if r.registered == nil {
		r.registered = make(map[string]outbox.Handler)
	}
	r.registered[eventType] = h
}

func (r *recordingRegistrar) Hold(eventTypes ...string) { r.held = append(r.held, eventTypes...) }

func TestWireMarketplaceParksOrderCreated(t *testing.T) {
	reg := &recordingRegistrar{}
	wireMarketplace(reg, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if want := []string{"ecommerce.order.created"}; !reflect.DeepEqual(reg.held, want) {
		t.Fatalf("held=%v want %v", reg.held, want)
	}
	if len(reg.registered) != 1 {
		t.Fatalf("registered=%v, want only ecommerce.order.updated", reg.registered)
	}
	h := reg.registered["ecommerce.order.updated"]
	if h == nil {
		t.Fatal("ecommerce.order.updated handler missing")
	}
	if err := h(context.Background(), outbox.Event{}); err != nil {
		t.Fatalf("handler err=%v", err)
	}
}
