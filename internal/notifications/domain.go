package notifications

import (
	"strings"
	"time"
)

const (
	TypeInvoiceIssued                  = "invoice_issued"
	TypeApprovalRequested              = "approval_requested"
	TypeReportDelivered                = "report_delivered"
	TypeReportStopped                  = "report_stopped"
	TypePasswordReset                  = "password_reset"
	TypeApprovalAssigned               = "approval_assigned"
	TypeApprovalEscalated              = "approval_escalated"
	TypeApprovalApproved               = "approval_approved"
	TypeApprovalRejected               = "approval_rejected"
	TypeCRMActivityReminder            = "crm_activity_reminder"
	TypeCRMActivityEscalated           = "crm_activity_escalated"
	TypeCRMOwnerReassigned             = "crm_owner_reassigned"
	TypePaymentReconciliationUnmatched = "payment_reconciliation_unmatched"
	TypeConnectorDeadLetter            = "connector_dead_letter"
	TypeConnectionFails                = "connection_fails"
	TypeEventsParked                   = "events_parked"
	TypeSignInException                = "sign_in_exception"
	TypeLedgerIntegrity                = "ledger_integrity"
	TypeLotsExpire                     = "lots_expire"
	TypeStockDiffers                   = "stock_differs"
	TypeShopOrders                     = "shop_orders"
	TypeContractEnds                   = "contract_ends"
	TypeCashForecastLow                = "cash_forecast_low"
	TypeChecklistTaskAssigned          = "hr_checklist_task_assigned"
	TypeChecklistTaskOverdue           = "hr_checklist_task_overdue"

	// What waits for somebody, see package duties. First what people hear of within minutes, then what is due.
	TypeWorkOrderAssigned    = "work_order_assigned"
	TypeSensorAlert          = "sensor_alert"
	TypeNonconformity        = "nonconformity"
	TypeCorrectiveAction     = "corrective_action"
	TypeInspectionAssigned   = "inspection_assigned"
	TypeQualityHold          = "quality_hold"
	TypeComplaint            = "complaint"
	TypeDocumentReview       = "document_review"
	TypeDocumentDecided      = "document_decided"
	TypeDocumentDisposal     = "document_disposal"
	TypeProductionDecision   = "production_decision"
	TypeSupplierWork         = "supplier_work"
	TypePlanningNews         = "planning_news"
	TypeWorkOrdersDue        = "work_orders_due"
	TypeMaintenanceDue       = "maintenance_due"
	TypeWarrantyEnds         = "warranty_ends"
	TypeSparePartsLow        = "spare_parts_low"
	TypeNonconformitiesDue   = "nonconformities_due"
	TypeCorrectiveActionsDue = "corrective_actions_due"
	TypeInspectionsDue       = "inspections_due"
	TypeDocumentReviewsDue   = "document_reviews_due"
	TypeProductionLate       = "production_late"
	TypeSupplierWorkLate     = "supplier_work_late"
	TypeBankFeedFailed       = "bank_feed_failed"
	TypeJournalsDue          = "journals_due"

	// TypeFinancePaymentRecovery is emitted by the v0.11 finance payment
	// recovery scan. It is intentionally separate from the legacy connector
	// reconciliation alert so operators can route the two workflows
	// independently without changing the existing paymentAlertSink contract.
	TypeFinancePaymentRecovery = "finance_payment_recovery"
)

type Notification struct {
	ID          int64      `json:"id"`
	RecipientID int64      `json:"recipientId"`
	DedupeKey   string     `json:"-"`
	Type        string     `json:"type"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	URL         string     `json:"url"`
	ReadAt      *time.Time `json:"readAt,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
}

// Text is what a notice says, line by line. A line is "Indonesian / English", of which a page shows one side, or it is the
// same in both languages. What people and providers have written goes through Plain. Only a text that is written out in both
// languages is converted, so that nobody takes a name for one by mistake.
type Text string

// Plain is a text that is the same in both languages: it cannot look like one that has two sides.
func Plain(text string) Text { return Text(strings.ReplaceAll(text, " / ", "/")) }

// Sides returns a line in Indonesian and in English.
func (t Text) Sides() (indonesian, english string) {
	if one, other, both := strings.Cut(string(t), " / "); both {
		return one, other
	}
	return string(t), string(t)
}

type Message struct {
	RecipientID int64
	DedupeKey   string
	Type        string
	Title       string
	Body        Text
	URL         string
	CompanyID   int64 // that it is about, if its address does not say so
}

type Channels struct {
	InApp    bool
	Email    bool
	WhatsApp bool
}
