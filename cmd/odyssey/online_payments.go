package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/portal"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// providerClient is replaced in tests, which have no providers to connect to.
var providerClient = connectors.HTTPClient

// onlinePayments lets the pages of receivables use the connections to payment providers.
type onlinePayments struct {
	svc    *connectors.Service
	issues *connectors.PGRepository
	pool   *pgxpool.Pool
}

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
			payments[i].Left = strconv.FormatFloat(p.Amount-p.Refunded, 'f', 2, 64)
			payments[i].RefundKey = uuid.NewString()
		}
	}
	return payments, err
}

func (o onlinePayments) Start(ctx context.Context, companyID, wayID int64, invoice *ar.ARInvoiceWithDetails) (string, error) {
	// Between the notice of the provider and the booking the invoice still looks unpaid.
	var paid bool
	if err := o.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intents i WHERE i.company_id=$1 AND i.source_type=$2 AND i.source_id=$3 AND i.status IN ('AUTHORIZED','CAPTURED','SETTLED','PARTIALLY_REFUNDED','DISPUTED')
		AND NOT EXISTS (SELECT 1 FROM ar_payments p WHERE p.company_id=$1 AND starts_with(p.number,'PAY-ONL-'||i.provider_reference)))`, companyID, ar.OnlineSource, invoice.ID).Scan(&paid); err != nil {
		return "", err
	}
	if paid {
		return "", shared.NewValidationError("", "Pembayaran untuk faktur ini sudah diterima dan sedang dicatat / A payment for this invoice has been received and is being recorded")
	}
	result, err := o.svc.CreateCheckoutIntent(ctx, connectors.CreateCheckoutIntentRequest{
		CompanyID: companyID, ConnectionID: wayID, SourceType: ar.OnlineSource, SourceID: invoice.ID,
		Amount: invoice.Balance, Currency: invoice.Currency, CustomerName: invoice.CustomerName, Description: invoice.Number,
		OrderID: fmt.Sprintf("inv-%d-%s", invoice.ID, uuid.NewString()[:13]),
	})
	return result.RedirectURL, err
}

func (o onlinePayments) Refund(ctx context.Context, companyID, invoiceID, paymentID, actorID int64, key, amount, reason string) error {
	started, err := o.svc.PaymentsOf(ctx, companyID, ar.OnlineSource, invoiceID)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(started, func(p connectors.PaymentIntent) bool { return p.ID == paymentID }) {
		return ar.ErrInvoiceNotFound
	}
	// The same form sent twice asks once.
	id, err := uuid.Parse(key)
	if err != nil {
		id = uuid.New()
	}
	_, err = o.svc.RequestPaymentRefund(ctx, connectors.PaymentRefundRequest{
		CompanyID: companyID, PaymentIntentID: paymentID, ActorID: actorID, Amount: amount, Reason: reason,
		RefundKey: fmt.Sprintf("refund-%d-%s", paymentID, id.String()[:13]),
	})
	return err
}

// Issues implements ar.OnlinePayments.
func (o onlinePayments) Issues(ctx context.Context, companyID int64) ([]ar.OnlineIssue, bool, error) {
	open, err := o.issues.PaymentIssues(ctx, companyID)
	issues := make([]ar.OnlineIssue, len(open))
	for i, x := range open {
		issues[i] = ar.OnlineIssue{ID: x.ID, Kind: x.Kind, Provider: x.Provider, Reference: x.Reference, Details: x.Details, Lines: strings.Split(x.Details, "\n"), Since: x.Since, Again: x.Kind == connectors.PaymentIssueNotBooked}
		if x.SourceType == ar.OnlineSource {
			issues[i].InvoiceID = x.SourceID
		}
	}
	return issues, len(open) == connectors.MaxPaymentIssues, err
}

// Settle implements ar.OnlinePayments.
func (o onlinePayments) Settle(ctx context.Context, companyID, issueID, actorID int64, seen, note string) error {
	return o.known(o.issues.SettlePaymentIssue(ctx, companyID, issueID, actorID, seen, note))
}

// Again implements ar.OnlinePayments.
func (o onlinePayments) Again(ctx context.Context, companyID, issueID, actorID int64, seen string) error {
	return o.known(o.issues.RetryPaymentIssue(ctx, companyID, issueID, actorID, seen))
}

func (onlinePayments) known(err error) error {
	if errors.Is(err, connectors.ErrIssueNotFound) {
		return ar.ErrNotFound
	}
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

// portalPayments lets customers pay from the portal what staff would send them a link for.
type portalPayments struct {
	online   onlinePayments
	invoices *ar.Service
}

func (p portalPayments) Ways(ctx context.Context, companyID int64) ([]portal.PaymentWay, error) {
	ways, err := p.online.Ways(ctx, companyID)
	out := make([]portal.PaymentWay, len(ways))
	for i, way := range ways {
		out[i] = portal.PaymentWay(way)
	}
	return out, err
}

func (p portalPayments) Start(ctx context.Context, companyID, customerID, wayID, invoiceID int64) (string, error) {
	invoice, err := p.invoices.GetARInvoiceWithDetails(ctx, companyID, invoiceID)
	if errors.Is(err, ar.ErrInvoiceNotFound) || err == nil && (invoice.CustomerID != customerID || invoice.Status != ar.ARStatusPosted) {
		return "", portal.ErrNotTheirs
	}
	if err != nil {
		return "", err
	}
	if invoice.Balance <= 0 {
		return "", shared.NewValidationError("", "Tidak ada yang harus dibayar untuk faktur ini / Nothing is owed on this invoice")
	}
	return p.online.Start(ctx, companyID, wayID, invoice)
}
