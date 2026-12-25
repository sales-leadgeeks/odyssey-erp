package main

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/reversals"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// newWorkerAPStack builds the AP service and orchestrator behind the
// ap:invoice_process task. On a MATCHED run the orchestrator posts the
// invoice, so the service needs the same ledger hooks, audit logger and tax
// capture as cmd/odyssey; without them the invoice is posted with no journal
// and no audit row. GRN/PO lookups (the procurement service) are not used on
// this path. configureAPWorkerService fails closed when the ledger, tax or
// FX boundary is missing.
func newWorkerAPStack(pool *pgxpool.Pool, taxService ap.TaxServicePort, fxResolver ap.FXRateResolver) (*ap.Service, *ap.Orchestrator, error) {
	auditLogger, hooks := newWorkerLedger(pool)

	apRepo := ap.NewRepository(pool)
	apService := ap.NewService(apRepo, nil)
	if err := configureAPWorkerService(apService, hooks, taxService, fxResolver); err != nil {
		return nil, nil, err
	}
	apService.SetAuditLogger(auditLogger)
	return apService, ap.NewOrchestrator(ap.NewMatchingService(apRepo), ap.NewExceptionService(apRepo), apService, apRepo), nil
}

// newWorkerLedger builds the hooks that post to the general ledger.
func newWorkerLedger(pool *pgxpool.Pool) (*shared.AuditLogger, *integration.Hooks) {
	auditLogger := shared.NewAuditLogger(pool)
	journalService := journals.NewService(journals.NewRepository(pool), auditLogger, closepkg.NewService(closepkg.NewRepository(pool)))
	return auditLogger, integration.NewHooks(journalService, periods.NewRepository(pool), mappings.NewRepository(pool))
}

// newWorkerARService builds the service that registers online payments, with
// ledger, tax, rates and audit like the one behind the pages, so that a payment
// is booked alike whoever records it. TestTheWorkerBooksThePaymentsItRegisters
// holds it to that.
func newWorkerARService(pool *pgxpool.Pool, taxService ar.TaxServicePort, fxResolver ar.FXRateResolver) *ar.Service {
	auditLogger, hooks := newWorkerLedger(pool)
	service := ar.NewService(ar.NewRepository(pool))
	service.SetAccountingService(hooks)
	service.SetTaxService(taxService)
	service.SetFXResolver(fxResolver)
	service.SetAuditLogger(auditLogger)
	return service
}

// newWorkerReversal takes back the payments that a provider has refunded.
func newWorkerReversal(pool *pgxpool.Pool, taxService reversals.Tax, systemUserID int64) ar.ReversePayment {
	_, hooks := newWorkerLedger(pool)
	service := reversals.NewService(pool, hooks, taxService)
	return func(ctx context.Context, companyID, paymentID int64, day time.Time, reason string) error {
		_, err := service.Reverse(ctx, reversals.Receivable, reversals.Input{CompanyID: companyID, UserID: systemUserID, PaymentID: paymentID, Day: day, Reason: reason, Refunded: true})
		if errors.Is(err, reversals.ErrReversed) {
			return nil
		}
		return err
	}
}
