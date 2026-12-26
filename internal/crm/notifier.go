package crm

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
)

type NotificationAdapter struct{ dispatcher *notifications.Dispatcher }

func NewNotificationAdapter(dispatcher *notifications.Dispatcher) *NotificationAdapter {
	return &NotificationAdapter{dispatcher: dispatcher}
}
func (n *NotificationAdapter) Reminder(ctx context.Context, a Activity, escalated bool) error {
	if n == nil || n.dispatcher == nil {
		return nil
	}
	kind := notifications.TypeCRMActivityReminder
	title := "Pengingat aktivitas CRM / CRM activity reminder"
	key := fmt.Sprintf("activity:%d:reminder", a.ID)
	if escalated {
		kind = notifications.TypeCRMActivityEscalated
		title = "Aktivitas CRM terlambat / Overdue CRM activity"
		key = fmt.Sprintf("activity:%d:escalated", a.ID)
	}
	if a.DueAt != nil { // one that was moved to another day has its own
		key += ":" + strconv.FormatInt(a.DueAt.Unix(), 10)
	}
	recipientID := a.OwnerID
	if escalated && a.EscalationRecipientID > 0 {
		recipientID = a.EscalationRecipientID
	}
	return n.dispatcher.Dispatch(ctx, notifications.Message{RecipientID: recipientID, DedupeKey: key, Type: kind, Title: title, Body: notifications.Plain(a.Subject), URL: a.page()})
}
func (n *NotificationAdapter) Reassigned(ctx context.Context, userID int64, entity string, id int64) error {
	if n == nil || n.dispatcher == nil {
		return nil
	}
	return n.dispatcher.Dispatch(ctx, notifications.Message{RecipientID: userID, DedupeKey: fmt.Sprintf("%s:%d:owner:%d:%d", entity, id, userID, time.Now().Unix()), Type: notifications.TypeCRMOwnerReassigned, Title: "Tugas CRM untuk Anda / A CRM record is yours now", Body: owned[entity], URL: pageOf(entity, id)})
}

// owned says what somebody became the owner of.
var owned = map[string]notifications.Text{"LEAD": "Prospek / Lead", "OPPORTUNITY": "Peluang / Opportunity", "ACTIVITY": "Aktivitas / Activity"}

func pageOf(entity string, id int64) string {
	switch entity {
	case "LEAD":
		return fmt.Sprintf("/crm/leads/%d", id)
	case "OPPORTUNITY":
		return fmt.Sprintf("/crm/opportunities/%d", id)
	}
	return "/crm"
}

// page is where an activity is shown.
func (a Activity) page() string {
	switch {
	case a.OpportunityID != nil:
		return pageOf("OPPORTUNITY", *a.OpportunityID)
	case a.LeadID != nil:
		return pageOf("LEAD", *a.LeadID)
	}
	return "/crm"
}
