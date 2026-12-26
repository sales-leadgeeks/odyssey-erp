package crm

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

// heard is a store that keeps notices, and somebody who gets them in the app only.
type heard struct {
	notifications.Store
	notices []notifications.Notification
}

func (h *heard) Create(_ context.Context, n notifications.Notification) (notifications.Notification, error) {
	h.notices = append(h.notices, n)
	return n, nil
}

func (*heard) Channels(context.Context, int64, string) (notifications.Channels, error) {
	return notifications.Channels{InApp: true}, nil
}
func (*heard) UserEmail(context.Context, int64) (string, error) { return "", nil }
func (*heard) UserPhone(context.Context, int64) (string, error) { return "", nil }

// TestASubjectIsNotCutInHalf: a page shows one side of a text in two languages, and a subject is none.
func TestASubjectIsNotCutInHalf(t *testing.T) {
	people := &heard{}
	adapter := NewNotificationAdapter(notifications.NewDispatcher(notifications.NewService(people), people, nil, nil))
	for _, late := range []bool{false, true} {
		require.NoError(t, adapter.Reminder(t.Context(), Activity{ID: 1, OwnerID: 7, Subject: "Telepon Budi / Ani"}, late))
	}
	require.NoError(t, adapter.Reassigned(t.Context(), 7, "LEAD", 3))
	require.Len(t, people.notices, 3)
	require.Equal(t, []string{"Telepon Budi/Ani", "Telepon Budi/Ani", "Prospek / Lead"}, []string{people.notices[0].Body, people.notices[1].Body, people.notices[2].Body})
}
