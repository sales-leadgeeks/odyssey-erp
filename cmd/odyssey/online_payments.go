package main

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
)

// providerClient is replaced in tests, which have no providers to connect to.
var providerClient = connectors.HTTPClient

// onlinePayments lets the pages of receivables use the connections to payment providers.
type onlinePayments struct{ svc *connectors.Service }

func (o onlinePayments) Ways(ctx context.Context, companyID int64) ([]ar.PaymentWay, error) {
	connections, err := o.svc.PaymentConnections(ctx, companyID)
	ways := make([]ar.PaymentWay, len(connections))
	for i, c := range connections {
		ways[i] = ar.PaymentWay{ID: c.ID, Name: c.Name}
	}
	return ways, err
}

func (o onlinePayments) Of(ctx context.Context, companyID, invoiceID int64) ([]ar.OnlinePayment, error) {
	started, err := o.svc.PaymentsOf(ctx, companyID, ar.OnlineSource, invoiceID)
	payments := make([]ar.OnlinePayment, len(started))
	for i, p := range started {
		payments[i] = ar.OnlinePayment{ID: p.ID, Reference: p.ProviderReference, Status: string(p.Status), Currency: p.Currency, Amount: p.Amount, Refunded: p.Refunded, StartedAt: p.CreatedAt}
		if p.PageOpen() {
			payments[i].URL = p.CheckoutURL
		}
		switch p.Status {
		case connectors.PaymentStatusCaptured, connectors.PaymentStatusSettled, connectors.PaymentStatusPartiallyRefunded:
			payments[i].Refundable = p.Refunded < p.Amount
		}
	}
	return payments, err
}

func (o onlinePayments) Start(ctx context.Context, companyID, wayID int64, invoice *ar.ARInvoiceWithDetails) (string, error) {
	result, err := o.svc.CreateCheckoutIntent(ctx, connectors.CreateCheckoutIntentRequest{
		CompanyID: companyID, ConnectionID: wayID, SourceType: ar.OnlineSource, SourceID: invoice.ID,
		Amount: invoice.Balance, Currency: invoice.Currency, CustomerName: invoice.CustomerName, Description: invoice.Number,
		OrderID: fmt.Sprintf("inv-%d-%s", invoice.ID, uuid.NewString()[:13]),
	})
	return result.RedirectURL, err
}

func (o onlinePayments) Refund(ctx context.Context, companyID, invoiceID, paymentID, actorID int64, amount, reason string) error {
	started, err := o.svc.PaymentsOf(ctx, companyID, ar.OnlineSource, invoiceID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(started, func(p connectors.PaymentIntent) bool { return p.ID == paymentID }) {
		return ar.ErrInvoiceNotFound
	}
	_, err = o.svc.RequestPaymentRefund(ctx, connectors.PaymentRefundRequest{
		CompanyID: companyID, PaymentIntentID: paymentID, ActorID: actorID, Amount: amount, Reason: reason,
		RefundKey: fmt.Sprintf("refund-%d-%s", paymentID, uuid.NewString()[:13]),
	})
	return err
}

// paymentDonePage is where a provider sends customers who have paid.
func paymentDonePage(baseURL string) string {
	if baseURL == "" {
		return ""
	}
	return strings.TrimRight(baseURL, "/") + "/pay/done"
}

var _ ar.OnlinePayments = onlinePayments{}
