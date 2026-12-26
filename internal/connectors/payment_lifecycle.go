package connectors

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// PaymentStatus is the provider-neutral state of a customer payment intent.
// The values intentionally match the payment_intents.status contract so the
// reducer can be used by both database repositories and sandbox certification.
type PaymentStatus string

const (
	PaymentStatusCreated           PaymentStatus = "CREATED"
	PaymentStatusPending           PaymentStatus = "PENDING"
	PaymentStatusAuthorized        PaymentStatus = "AUTHORIZED"
	PaymentStatusCaptured          PaymentStatus = "CAPTURED"
	PaymentStatusSettled           PaymentStatus = "SETTLED"
	PaymentStatusExpired           PaymentStatus = "EXPIRED"
	PaymentStatusFailed            PaymentStatus = "FAILED"
	PaymentStatusCancelled         PaymentStatus = "CANCELLED"
	PaymentStatusPartiallyRefunded PaymentStatus = "PARTIALLY_REFUNDED"
	PaymentStatusRefunded          PaymentStatus = "REFUNDED"
	PaymentStatusDisputed          PaymentStatus = "DISPUTED"
)

// PaymentEvent is the small canonical event shape needed to advance a
// payment. Provider-specific payloads stay in the inbox/transition record.
type PaymentEvent struct {
	EventType       string
	ProviderEventID string
	OccurredAt      time.Time
}

// PaymentStatusSnapshot is the provider-neutral result of an ambiguous
// request recovery lookup. The provider adapter owns the raw response; only
// these fields cross into the connector service.
type PaymentStatusSnapshot struct {
	ProviderReference string
	TransactionID     string
	Status            string
	EventType         string
	OccurredAt        time.Time
	Payment           PaymentFacts
	Refunds           []PaymentFacts // that have been made
	FailedRefunds     []PaymentFacts
}

// events returns what a status means, as if the provider had sent it. An event has the same
// id whenever the same is found again.
func (s PaymentStatusSnapshot) events(companyID, connectionID int64, reference string) []PaymentIntentEventInput {
	event := PaymentIntentEventInput{CompanyID: companyID, ConnectionID: connectionID, ProviderReference: reference, EventType: s.EventType,
		ProviderEventID: "status-" + reference + "-" + s.TransactionID + "-" + s.EventType, OccurredAt: s.OccurredAt, Payment: s.Payment}
	var events []PaymentIntentEventInput
	status, _ := PaymentStatusForEvent(s.EventType)
	if refunded := status == PaymentStatusRefunded || status == PaymentStatusPartiallyRefunded; !refunded || len(s.Refunds) == 0 {
		events = append(events, event)
	}
	for _, refund := range s.Refunds {
		event.EventType, event.Payment = "payment.partially_refunded", refund
		event.ProviderEventID = "status-" + reference + "-refund-" + refund.RefundID
		if !refund.At.IsZero() {
			event.OccurredAt = refund.At
		}
		events = append(events, event)
	}
	for _, refund := range s.FailedRefunds {
		event.EventType, event.Payment, event.OccurredAt = refundFailedEvent, refund, s.OccurredAt
		event.ProviderEventID = "status-" + reference + "-failed-" + refund.RefundID
		events = append(events, event)
	}
	return events
}

// Events that change a payment without naming its state.
const (
	refundFailedEvent  = "payment.refund_failed"  // the money did not reach the customer
	disputeClosedEvent = "payment.dispute_closed" // and the money stays
)

func isPaymentEvent(eventType string) bool {
	_, state := PaymentStatusForEvent(eventType)
	return state || eventType == refundFailedEvent || eventType == disputeClosedEvent
}

// PaymentReference names a payment to its provider: by the order number that we gave it,
// and by the name that the provider did.
type PaymentReference struct{ OrderID, ObjectID string }

// ErrPaymentUnknown is the answer of a lookup when the provider has never heard of the
// payment. It has not, as long as the customer has only been given the link.
var ErrPaymentUnknown = errors.New("connectors: the provider does not know the payment")

// PaymentStatusLookup is implemented by adapters that can query a provider
// after a timeout or worker crash before retrying a financial operation.
type PaymentStatusLookup interface {
	LookupPaymentStatus(context.Context, *Connection, PaymentReference) (PaymentStatusSnapshot, error)
}

// PaymentTransitionResult explains why an event did or did not change state.
// Applied=false is deliberately not an error for a duplicate or stale
// callback; callers should acknowledge those callbacks without regressing the
// intent.
type PaymentTransitionResult struct {
	Applied       bool
	Duplicate     bool
	OutOfOrder    bool
	FromStatus    PaymentStatus
	ToStatus      PaymentStatus
	IgnoredReason string
}

var ErrUnknownPaymentEvent = errors.New("connectors: unknown payment event")

// PaymentStatusForEvent maps canonical connector events to payment states.
func PaymentStatusForEvent(eventType string) (PaymentStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(eventType)) {
	case "payment.created":
		return PaymentStatusCreated, true
	case "payment.pending":
		return PaymentStatusPending, true
	case "payment.authorized":
		return PaymentStatusAuthorized, true
	case "payment.captured":
		return PaymentStatusCaptured, true
	case "payment.settled":
		return PaymentStatusSettled, true
	case "payment.expired":
		return PaymentStatusExpired, true
	case "payment.failed":
		return PaymentStatusFailed, true
	case "payment.cancelled", "payment.canceled":
		return PaymentStatusCancelled, true
	case "payment.partially_refunded":
		return PaymentStatusPartiallyRefunded, true
	case "payment.refunded":
		return PaymentStatusRefunded, true
	case "payment.disputed":
		return PaymentStatusDisputed, true
	default:
		return "", false
	}
}

// ApplyPaymentTransition applies one canonical event to the current state.
// It is intentionally side-effect free; the database implementation locks an
// intent row, calls this function, and persists the decision in one
// transaction.
func ApplyPaymentTransition(current PaymentStatus, lastEventAt time.Time, event PaymentEvent) (PaymentTransitionResult, error) {
	target, ok := PaymentStatusForEvent(event.EventType)
	if !ok {
		return PaymentTransitionResult{}, fmt.Errorf("%w: %s", ErrUnknownPaymentEvent, event.EventType)
	}
	if current == "" {
		current = PaymentStatusCreated
	}
	result := PaymentTransitionResult{FromStatus: current, ToStatus: target}

	if !movesMoney(target) && !event.OccurredAt.IsZero() && !lastEventAt.IsZero() && event.OccurredAt.Before(lastEventAt) {
		result.OutOfOrder = true
		result.IgnoredReason = "event occurred before the latest accepted provider event"
		return result, nil
	}
	if current == target && target != PaymentStatusPartiallyRefunded { // there may be several
		result.Duplicate = true
		result.IgnoredReason = "payment is already in the requested state"
		return result, nil
	}
	if !paymentTransitionAllowed(current, target) {
		result.IgnoredReason = "state transition would regress or reopen the payment"
		return result, nil
	}

	result.Applied = true
	return result, nil
}

// movesMoney reports whether a state says that money has come, gone or is contested. That is
// true whenever the news of it arrives; news of the other states grow old.
func movesMoney(status PaymentStatus) bool {
	switch status {
	case PaymentStatusCaptured, PaymentStatusSettled, PaymentStatusPartiallyRefunded, PaymentStatusRefunded, PaymentStatusDisputed:
		return true
	}
	return false
}

func paymentTransitionAllowed(from, to PaymentStatus) bool {
	switch to {
	case PaymentStatusCreated:
		return false
	case PaymentStatusPending: // also when another card may be tried on the same page
		return from == PaymentStatusCreated || from == PaymentStatusFailed
	case PaymentStatusAuthorized:
		return from == PaymentStatusCreated || from == PaymentStatusPending
	// Another card may work after one has failed, and the news of the payment may arrive
	// after that of the expiry. The money is there in either case.
	case PaymentStatusCaptured:
		return from == PaymentStatusCreated || from == PaymentStatusPending || from == PaymentStatusAuthorized || from == PaymentStatusFailed || from == PaymentStatusExpired
	case PaymentStatusSettled:
		return from == PaymentStatusCreated || from == PaymentStatusPending || from == PaymentStatusAuthorized || from == PaymentStatusCaptured || from == PaymentStatusFailed || from == PaymentStatusExpired
	case PaymentStatusExpired: // also what could not be started, and what a card had only reserved
		return from == PaymentStatusCreated || from == PaymentStatusPending || from == PaymentStatusAuthorized || from == PaymentStatusFailed
	case PaymentStatusFailed:
		return from == PaymentStatusCreated || from == PaymentStatusPending || from == PaymentStatusAuthorized
	case PaymentStatusCancelled:
		return from == PaymentStatusCreated || from == PaymentStatusPending || from == PaymentStatusAuthorized || from == PaymentStatusFailed || from == PaymentStatusCaptured || from == PaymentStatusSettled
	case PaymentStatusPartiallyRefunded, PaymentStatusRefunded:
		return from == PaymentStatusCaptured || from == PaymentStatusSettled || from == PaymentStatusPartiallyRefunded || from == PaymentStatusDisputed
	case PaymentStatusDisputed:
		return from == PaymentStatusCaptured || from == PaymentStatusSettled || from == PaymentStatusPartiallyRefunded
	default:
		return false
	}
}

const (
	ReconciliationMatched   = "MATCHED"
	ReconciliationUnmatched = "UNMATCHED"
)

// PaymentSettlement contains exact minor-unit amounts from a gateway payout
// statement. Keeping amounts as integers prevents a reconciliation decision
// from changing because of float rounding.
type PaymentSettlement struct {
	ProviderReference string
	PayoutReference   string
	Currency          string
	PayoutCurrency    string
	GrossMinor        int64
	FeeMinor          int64
	TaxMinor          int64
	NetMinor          int64
	PayoutMinor       int64
}

type ReconciliationResult struct {
	Status           string
	ExpectedNetMinor int64
	DifferenceMinor  int64
	Reason           string
}

// ReconcileSettlement checks the accounting equation gross - fee - tax = net
// and then checks that the payout equals the expected net amount. A mismatch
// is a visible result, not an error, so operators can investigate provider
// fees, tax withholding, FX, or an unmatched payout.
func ReconcileSettlement(input PaymentSettlement) (ReconciliationResult, error) {
	if strings.TrimSpace(input.ProviderReference) == "" {
		return ReconciliationResult{}, errors.New("connectors: provider reference is required")
	}
	if len(strings.TrimSpace(input.Currency)) != 3 {
		return ReconciliationResult{}, errors.New("connectors: settlement currency must be ISO-4217")
	}
	if input.PayoutCurrency == "" {
		input.PayoutCurrency = input.Currency
	}
	if len(strings.TrimSpace(input.PayoutCurrency)) != 3 {
		return ReconciliationResult{}, errors.New("connectors: payout currency must be ISO-4217")
	}
	if input.GrossMinor < 0 || input.FeeMinor < 0 || input.TaxMinor < 0 || input.NetMinor < 0 || input.PayoutMinor < 0 {
		return ReconciliationResult{}, errors.New("connectors: settlement amounts cannot be negative")
	}

	expected := input.GrossMinor - input.FeeMinor - input.TaxMinor
	result := ReconciliationResult{
		Status:           ReconciliationMatched,
		ExpectedNetMinor: expected,
		DifferenceMinor:  input.PayoutMinor - expected,
	}
	if expected < 0 {
		result.Status = ReconciliationUnmatched
		result.Reason = "fees and tax exceed gross amount"
		return result, nil
	}
	if input.NetMinor != expected {
		result.Status = ReconciliationUnmatched
		result.Reason = "reported net does not equal gross less fee and tax"
		return result, nil
	}
	if !strings.EqualFold(input.Currency, input.PayoutCurrency) {
		result.Status = ReconciliationUnmatched
		result.Reason = "payout currency differs from transaction currency without an FX valuation"
		return result, nil
	}
	if input.PayoutMinor != expected {
		result.Status = ReconciliationUnmatched
		result.Reason = "payout amount does not equal expected net"
		return result, nil
	}
	result.Reason = "gross, fee, tax, net, and payout reconcile"
	return result, nil
}
