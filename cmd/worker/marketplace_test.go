package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/jobs"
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

// TestOrdersOfShopsAreHeldWhereTheyHaveNoPages: created and cancelled orders stay in the outbox under the bounded
// profiles, updates are acknowledged; under full all of them are taken and none is held.
func TestOrdersOfShopsAreHeldWhereTheyHaveNoPages(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, profile := range []app.ReleaseProfile{app.ReleaseProfileV010Core, app.ReleaseProfileV011Finance} {
		reg := &recordingRegistrar{}
		wireMarketplace(reg, profile, nil, nil, logger)
		require.Equal(t, []string{"ecommerce.order.created", "ecommerce.order.cancelled"}, reg.held, profile)
		require.Len(t, reg.registered, 1, profile)
		require.NoError(t, reg.registered["ecommerce.order.updated"](context.Background(), outbox.Event{}), profile)
	}
	reg := &recordingRegistrar{}
	wireMarketplace(reg, app.ReleaseProfileFull, nil, nil, logger)
	require.Empty(t, reg.held)
	for _, event := range []string{"ecommerce.order.created", "ecommerce.order.updated", "ecommerce.order.cancelled"} {
		require.Contains(t, reg.registered, event)
	}
	require.Len(t, reg.registered, 3)
}

func TestTheTaskForShopsRunsOnceAtATime(t *testing.T) {
	handler, schedule := marketplaceTask(nil, nil, 1, nil, slog.New(slog.DiscardHandler))
	require.Equal(t, jobs.TaskMarketplace, handler.Type)
	require.Equal(t, jobs.TaskMarketplace, schedule.Task.Type())
	var options []string
	for _, option := range schedule.Options {
		options = append(options, option.String())
	}
	require.Equal(t, []string{"MaxRetry(0)", "Timeout(5m0s)", "Unique(5m0s)"}, options)
}
