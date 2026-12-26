package stripe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	stripego "github.com/stripe/stripe-go/v79"
	"github.com/stripe/stripe-go/v79/checkout/session"
	"github.com/stripe/stripe-go/v79/paymentintent"
	"github.com/stripe/stripe-go/v79/refund"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
)

// Names of the notes that travel with a payment and come back with its events.
const (
	orderNote  = "odyssey_order_id"
	refundNote = "odyssey_refund_key"
)

// eventTypeRefundFailed is newer than the library.
const eventTypeRefundFailed stripego.EventType = "refund.failed"

// decimals returns how many decimals the smallest unit of a currency stands for. The rupiah
// has two here, and so do ISK and UGX, although they are only taken in whole amounts:
// https://docs.stripe.com/currencies
func decimals(currency string) int {
	switch strings.ToUpper(currency) {
	case "BIF", "CLP", "DJF", "GNF", "JPY", "KMF", "KRW", "MGA", "PYG", "RWF", "VND", "VUV", "XAF", "XOF", "XPF":
		return 0
	case "BHD", "JOD", "KWD", "OMR", "TND":
		return 3
	}
	return 2
}

func scale(currency string) *big.Rat {
	return new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals(currency))), nil))
}

// toUnits turns an amount such as "1250.50" into the smallest unit of its currency.
func toUnits(value, currency string) (int64, error) {
	amount, ok := new(big.Rat).SetString(value)
	if !ok || amount.Sign() <= 0 {
		return 0, fmt.Errorf("stripe: invalid amount %q", value)
	}
	if amount.Mul(amount, scale(currency)); !amount.IsInt() || !amount.Num().IsInt64() {
		return 0, fmt.Errorf("stripe: %s %s is not a whole number of the smallest unit", currency, value)
	}
	units := amount.Num().Int64()
	if c := strings.ToUpper(currency); (c == "ISK" || c == "UGX") && units%100 != 0 {
		return 0, fmt.Errorf("stripe: %s is only taken in whole amounts, not %s", currency, value)
	}
	return units, nil
}

// fromUnits is the opposite of toUnits.
func fromUnits(units int64, currency stripego.Currency) string {
	amount := new(big.Rat).Quo(new(big.Rat).SetInt64(units), scale(string(currency)))
	return amount.FloatString(max(decimals(string(currency)), 2))
}

func (a *Adapter) backend() stripego.Backend {
	backends := stripego.NewBackends(a.options.HTTPClientOrDefault())
	configureBackend(backends.API, a.options.BaseURL)
	backends.API.SetMaxNetworkRetries(2)
	return backends.API
}

// createCheckout opens a page of Stripe on which the customer pays one amount.
func (a *Adapter) createCheckout(ctx context.Context, cmd *connectors.OutboxCommand, creds Credentials) error {
	var order connectors.CheckoutOrder
	if err := json.Unmarshal(cmd.Payload, &order); err != nil {
		return fmt.Errorf("stripe: failed to parse checkout payload: %w", err)
	}
	units, err := toUnits(order.Value, order.Currency)
	if err != nil {
		return err
	}
	if order.OrderID == "" || order.ReturnURL == "" {
		return errors.New("stripe: order_id and return_url are required")
	}
	notes := map[string]string{orderNote: order.OrderID}
	name := order.Description
	if name == "" {
		name = order.OrderID
	}
	params := &stripego.CheckoutSessionParams{
		Mode:              stripego.String(string(stripego.CheckoutSessionModePayment)),
		ClientReferenceID: stripego.String(order.OrderID),
		SuccessURL:        stripego.String(order.ReturnURL),
		Metadata:          notes,
		PaymentIntentData: &stripego.CheckoutSessionPaymentIntentDataParams{Metadata: notes, Description: stripego.String(name)},
		LineItems: []*stripego.CheckoutSessionLineItemParams{{
			Quantity: stripego.Int64(1),
			PriceData: &stripego.CheckoutSessionLineItemPriceDataParams{
				Currency:    stripego.String(strings.ToLower(order.Currency)),
				UnitAmount:  stripego.Int64(units),
				ProductData: &stripego.CheckoutSessionLineItemPriceDataProductDataParams{Name: stripego.String(name)},
			},
		}},
	}
	if order.CustomerEmail != "" {
		params.CustomerEmail = stripego.String(order.CustomerEmail)
	}
	params.Context = ctx
	params.IdempotencyKey = stripego.String("odyssey-checkout-" + order.OrderID)
	page, err := (session.Client{B: a.backend(), Key: creds.APIKey}).New(params)
	if err != nil {
		return fmt.Errorf("stripe: checkout failed: %w", err)
	}
	cmd.Payload, err = json.Marshal(map[string]string{"token": page.ID, "object_id": page.ID, "redirect_url": page.URL})
	return err
}

// refundPayment gives money back. Its confirmation comes as an event.
func (a *Adapter) refundPayment(ctx context.Context, cmd *connectors.OutboxCommand, creds Credentials) error {
	var order connectors.RefundOrder
	if err := json.Unmarshal(cmd.Payload, &order); err != nil {
		return fmt.Errorf("stripe: failed to parse refund payload: %w", err)
	}
	if !strings.HasPrefix(order.ObjectID, "pi_") {
		return fmt.Errorf("stripe: the payment %q has no payment intent to refund", order.OrderID)
	}
	units, err := toUnits(order.Value, order.Currency)
	if err != nil {
		return err
	}
	once := a.backend()
	once.SetMaxNetworkRetries(0) // whoever calls has to know of each attempt whether it had an answer
	refunds := refund.Client{B: once, Key: creds.APIKey}
	if cmd.Uncertain { // Stripe forgets the key of a request after a day
		list := &stripego.RefundListParams{PaymentIntent: stripego.String(order.ObjectID)}
		list.Context = ctx
		made := refunds.List(list)
		for made.Next() {
			if r := made.Refund(); r.Metadata[refundNote] == order.RefundKey {
				cmd.Payload, err = json.Marshal(map[string]string{"id": r.ID, "status": string(r.Status)})
				return err
			}
		}
		if err := made.Err(); err != nil {
			return fmt.Errorf("stripe: look for the refund: %w", err)
		}
	}
	params := &stripego.RefundParams{
		PaymentIntent: stripego.String(order.ObjectID),
		Amount:        stripego.Int64(units),
		Metadata:      map[string]string{orderNote: order.OrderID, refundNote: order.RefundKey},
	}
	params.Context = ctx
	params.IdempotencyKey = stripego.String("odyssey-refund-" + order.RefundKey)
	made, err := refunds.New(params)
	if err != nil {
		status := 0
		if answer := (*stripego.Error)(nil); errors.As(err, &answer) {
			status = answer.HTTPStatusCode
		}
		return connectors.Refused(status, fmt.Errorf("stripe: refund failed: %w", err))
	}
	cmd.Payload, err = json.Marshal(map[string]string{"id": made.ID, "status": string(made.Status)})
	return err
}

func refundFacts(r *stripego.Refund) connectors.PaymentFacts {
	id := r.Metadata[refundNote]
	if id == "" {
		id = r.ID
	}
	reason := string(r.Reason)
	if r.FailureReason != "" {
		reason = string(r.FailureReason)
	}
	return connectors.PaymentFacts{Amount: fromUnits(r.Amount, r.Currency), Currency: strings.ToUpper(string(r.Currency)), RefundID: id, Reason: reason, At: time.Unix(r.Created, 0).UTC()}
}

// paidAt is the time of a payment that was found by asking for it, or now if it is not said.
func paidAt(intent *stripego.PaymentIntent) time.Time {
	if intent == nil || intent.LatestCharge == nil || intent.LatestCharge.Created == 0 {
		return time.Now()
	}
	return time.Unix(intent.LatestCharge.Created, 0).UTC()
}

func sessionFacts(s *stripego.CheckoutSession) connectors.PaymentFacts {
	facts := connectors.PaymentFacts{Amount: fromUnits(s.AmountTotal, s.Currency), Currency: strings.ToUpper(string(s.Currency)), ObjectID: s.ID}
	if s.PaymentIntent != nil {
		facts.ObjectID = s.PaymentIntent.ID
	}
	return facts
}

func paidSession(s *stripego.CheckoutSession) bool {
	return s.PaymentStatus == stripego.CheckoutSessionPaymentStatusPaid
}

// LookupPaymentStatus asks Stripe what became of a payment. A page that was opened is known
// by its own id until it is paid, and then by that of the payment.
func (a *Adapter) LookupPaymentStatus(ctx context.Context, conn *connectors.Connection, payment connectors.PaymentReference) (connectors.PaymentStatusSnapshot, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return connectors.PaymentStatusSnapshot{}, err
	}
	snapshot := connectors.PaymentStatusSnapshot{ProviderReference: payment.OrderID, TransactionID: payment.ObjectID, OccurredAt: time.Now()}
	switch {
	case strings.HasPrefix(payment.ObjectID, "cs_"):
		params := &stripego.CheckoutSessionParams{}
		params.Context = ctx
		params.AddExpand("payment_intent.latest_charge")
		page, err := (session.Client{B: a.backend(), Key: creds.APIKey}).Get(payment.ObjectID, params)
		if err != nil {
			return snapshot, fmt.Errorf("stripe: look up checkout: %w", err)
		}
		snapshot.Status, snapshot.EventType, snapshot.Payment = string(page.Status)+"/"+string(page.PaymentStatus), "payment.pending", sessionFacts(page)
		if paidSession(page) {
			snapshot.EventType, snapshot.OccurredAt = "payment.captured", paidAt(page.PaymentIntent)
		} else if page.Status == stripego.CheckoutSessionStatusExpired {
			snapshot.EventType = "payment.expired"
		}
		return snapshot, nil
	case strings.HasPrefix(payment.ObjectID, "pi_"):
		params := &stripego.PaymentIntentParams{}
		params.Context = ctx
		params.AddExpand("latest_charge")
		intent, err := (paymentintent.Client{B: a.backend(), Key: creds.APIKey}).Get(payment.ObjectID, params)
		if err != nil {
			return snapshot, fmt.Errorf("stripe: look up payment: %w", err)
		}
		snapshot.Status, snapshot.EventType = string(intent.Status), "payment.pending"
		snapshot.Payment = connectors.PaymentFacts{Amount: fromUnits(intent.AmountReceived, intent.Currency), Currency: strings.ToUpper(string(intent.Currency)), ObjectID: intent.ID}
		if intent.Status == stripego.PaymentIntentStatusCanceled {
			snapshot.EventType = "payment.cancelled"
		}
		if intent.Status != stripego.PaymentIntentStatusSucceeded {
			return snapshot, nil
		}
		snapshot.EventType, snapshot.OccurredAt = "payment.captured", paidAt(intent)
		list := &stripego.RefundListParams{PaymentIntent: stripego.String(intent.ID)}
		list.Context = ctx
		refunds := (refund.Client{B: a.backend(), Key: creds.APIKey}).List(list)
		for refunds.Next() {
			switch r := refunds.Refund(); r.Status {
			case stripego.RefundStatusSucceeded:
				snapshot.Refunds = append(snapshot.Refunds, refundFacts(r))
			case stripego.RefundStatusFailed, stripego.RefundStatusCanceled:
				snapshot.FailedRefunds = append(snapshot.FailedRefunds, refundFacts(r))
			}
		}
		if err := refunds.Err(); err != nil {
			return snapshot, fmt.Errorf("stripe: look up refunds: %w", err)
		}
		slices.Reverse(snapshot.Refunds) // the oldest first
		return snapshot, nil
	}
	return snapshot, fmt.Errorf("stripe: %q was never opened: %w", payment.OrderID, connectors.ErrPaymentUnknown)
}

// TranslateWebhook parses a Stripe event. What is not about a payment of ours gives none:
// the same account may sell elsewhere.
func (a *Adapter) TranslateWebhook(ctx context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	var event stripego.Event
	if err := json.Unmarshal(payload, &event); err != nil {
		return nil, fmt.Errorf("stripe: failed to unmarshal webhook event: %w", err)
	}
	if event.ID == "" || event.Created == 0 || event.Data == nil {
		return nil, errors.New("stripe: webhook event id, created timestamp and data are required")
	}
	eventType, reference, facts, err := payment(event)
	if err != nil {
		return nil, fmt.Errorf("stripe: failed to parse %s: %w", event.Type, err)
	}
	if eventType == "" || reference == "" {
		return nil, nil
	}
	return []*connectors.CanonicalEvent{{
		CompanyID:     conn.CompanyID,
		ConnectionID:  conn.ID,
		EventType:     eventType,
		EventTime:     time.Unix(event.Created, 0).UTC(),
		CorrelationID: reference,
		CausationID:   event.ID,
		Payload:       event.Data.Raw,
		Payment:       facts,
	}}, nil
}

// payment returns what an event says, and the payment it is about: our order number, or the
// name that Stripe gave it.
func payment(event stripego.Event) (eventType, reference string, facts connectors.PaymentFacts, err error) {
	switch event.Type {
	case stripego.EventTypeCheckoutSessionCompleted, stripego.EventTypeCheckoutSessionAsyncPaymentSucceeded, stripego.EventTypeCheckoutSessionAsyncPaymentFailed, stripego.EventTypeCheckoutSessionExpired:
		var page stripego.CheckoutSession
		if err = json.Unmarshal(event.Data.Raw, &page); err != nil {
			return "", "", facts, err
		}
		switch {
		case paidSession(&page):
			eventType = "payment.captured"
		case event.Type == stripego.EventTypeCheckoutSessionAsyncPaymentFailed:
			eventType = "payment.failed"
			facts = sessionFacts(&page)
			facts.PageClosed = true // it was filled in, and the bank refused afterwards
			return eventType, page.Metadata[orderNote], facts, nil
		case event.Type == stripego.EventTypeCheckoutSessionExpired:
			eventType = "payment.expired"
		default:
			eventType = "payment.pending" // a bank transfer that is on its way
		}
		return eventType, page.Metadata[orderNote], sessionFacts(&page), nil
	// A charge that failed is one card that was refused. The page stays open for another.
	case stripego.EventTypeChargeSucceeded:
		var charge stripego.Charge
		if err = json.Unmarshal(event.Data.Raw, &charge); err != nil {
			return "", "", facts, err
		}
		if !charge.Captured {
			return "", "", facts, nil // only authorised
		}
		facts = connectors.PaymentFacts{Amount: fromUnits(charge.AmountCaptured, charge.Currency), Currency: strings.ToUpper(string(charge.Currency))}
		if charge.PaymentIntent != nil {
			facts.ObjectID = charge.PaymentIntent.ID
		}
		return "payment.captured", charge.Metadata[orderNote], facts, nil
	case stripego.EventTypeRefundCreated, stripego.EventTypeRefundUpdated, stripego.EventTypeChargeRefundUpdated, eventTypeRefundFailed:
		var r stripego.Refund
		if err = json.Unmarshal(event.Data.Raw, &r); err != nil {
			return "", "", facts, err
		}
		switch r.Status {
		case stripego.RefundStatusSucceeded:
			eventType = "payment.partially_refunded"
		case stripego.RefundStatusFailed, stripego.RefundStatusCanceled: // it may have succeeded before
			eventType = "payment.refund_failed"
		default:
			return "", "", facts, nil
		}
		if reference = r.Metadata[orderNote]; reference == "" && r.PaymentIntent != nil {
			reference = r.PaymentIntent.ID // made on the pages of Stripe
		}
		return eventType, reference, refundFacts(&r), nil
	case stripego.EventTypeChargeDisputeCreated, stripego.EventTypeChargeDisputeClosed:
		var dispute stripego.Dispute
		if err = json.Unmarshal(event.Data.Raw, &dispute); err != nil {
			return "", "", facts, err
		}
		if dispute.PaymentIntent != nil {
			reference = dispute.PaymentIntent.ID
		}
		facts = connectors.PaymentFacts{Amount: fromUnits(dispute.Amount, dispute.Currency), Currency: strings.ToUpper(string(dispute.Currency)), Reason: string(dispute.Reason), DisputeID: dispute.ID}
		if event.Type == stripego.EventTypeChargeDisputeCreated {
			return "payment.disputed", reference, facts, nil
		}
		facts.DisputeOver = true
		if dispute.Status != stripego.DisputeStatusLost {
			return "payment.dispute_closed", reference, facts, nil
		}
		facts.RefundID = dispute.ID // the bank has given the money back
		return "payment.partially_refunded", reference, facts, nil
	}
	return "", "", facts, nil
}

var _ connectors.PaymentStatusLookup = (*Adapter)(nil)

// simulatedCheckout is the page of the explicit development mode: the return page itself.
func simulatedCheckout(cmd *connectors.OutboxCommand) error {
	var order connectors.CheckoutOrder
	if err := json.Unmarshal(cmd.Payload, &order); err != nil {
		return err
	}
	var err error
	cmd.Payload, err = json.Marshal(map[string]string{"token": "cs_simulated", "object_id": "cs_simulated_" + strconv.FormatInt(time.Now().UnixNano(), 36), "redirect_url": order.ReturnURL})
	return err
}
