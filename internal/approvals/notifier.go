package approvals

import (
	"context"
	"fmt"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type NotificationAdapter struct{ dispatcher *notifications.Dispatcher }

func NewNotificationAdapter(dispatcher *notifications.Dispatcher) *NotificationAdapter {
	return &NotificationAdapter{dispatcher: dispatcher}
}
func (n *NotificationAdapter) Assigned(ctx context.Context, userID int64, r Request) error {
	key := fmt.Sprintf("request:%d:step:%d:user:%d", r.ID, r.CurrentStep, userID)
	if !r.AskedAgain.IsZero() {
		key += ":" + r.AskedAgain.UTC().Format(time.RFC3339)
	}
	return n.dispatcher.Dispatch(ctx, notifications.Message{RecipientID: userID, DedupeKey: key, Type: notifications.TypeApprovalAssigned, Title: "Approval assigned", Body: notifications.Plain(fmt.Sprintf("%s #%d is waiting for your decision.", r.Module, r.DocumentID)), URL: "/approvals"})
}

// Escalated reminds once a day.
func (n *NotificationAdapter) Escalated(ctx context.Context, userID int64, r Request) error {
	return n.dispatcher.Dispatch(ctx, notifications.Message{RecipientID: userID, DedupeKey: fmt.Sprintf("request:%d:step:%d:user:%d:%s", r.ID, r.CurrentStep, userID, shared.BusinessToday().Format("2006-01-02")), Type: notifications.TypeApprovalEscalated, Title: "Approval overdue", Body: notifications.Plain(fmt.Sprintf("%s #%d approval is overdue.", r.Module, r.DocumentID)), URL: "/approvals"})
}
func (n *NotificationAdapter) Completed(ctx context.Context, userID int64, r Request, status string) error {
	typ, title := notifications.TypeApprovalApproved, "Approval approved"
	if status == StatusRejected {
		typ, title = notifications.TypeApprovalRejected, "Approval rejected"
	}
	return n.dispatcher.Dispatch(ctx, notifications.Message{RecipientID: userID, DedupeKey: fmt.Sprintf("request:%d:status:%s", r.ID, status), Type: typ, Title: title, Body: notifications.Plain(fmt.Sprintf("%s #%d was %s.", r.Module, r.DocumentID, status)), URL: pageOfRequester(r)})
}

// pageOfRequester is where whoever asked sees their request. Many of them may not open the inbox of approvals. A module
// without such a page gets no link.
func pageOfRequester(r Request) string {
	switch r.Module {
	case "PAYROLL":
		return fmt.Sprintf("/payroll/%d", r.DocumentID)
	case "OVERTIME":
		return shared.InCompany("/hr/overtime", companyOf(r))
	case "LEAVE":
		return shared.InCompany("/hr/leave", companyOf(r))
	}
	return ""
}

func companyOf(r Request) int64 {
	if r.CompanyID == nil {
		return 0
	}
	return *r.CompanyID
}
