package main

import (
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5/pgxpool"
	"hash/crc32"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/online"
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
	// An invoice that matches uses the advances that somebody has planned for it, like one that is posted by hand.
	withholder, ok := taxService.(credits.Withholder)
	if !ok {
		return nil, nil, errors.New("worker: tax service cannot withhold when an advance is used")
	}
	unused := credits.NewService(pool, hooks, nil)
	unused.KeepBack(withholder)
	apService.UseAdvances(credits.Planner{Service: unused, Side: credits.Payable})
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

// newOnlineBooks keeps the books of payments with a provider, as TestCustomersPayOnline does.
func newOnlineBooks(pool *pgxpool.Pool, taxService reversals.Tax, issues *connectors.PGRepository, systemUserID int64) ar.OnlineBooks {
	_, hooks := newWorkerLedger(pool)
	return online.Books(pool, hooks, taxService, issues, systemUserID)
}

// paymentIssueKey lets people hear of an issue once an hour, and at once when it says something else.
func paymentIssueKey(issue connectors.PaymentReconciliationIssue) string {
	return fmt.Sprintf("payment-reconciliation:%d:%d:%s:%s:%x:%d", issue.CompanyID, issue.ConnectionID, issue.ProviderReference, issue.IssueType, crc32.ChecksumIEEE([]byte(issue.Details)), time.Now().Truncate(time.Hour).Unix())
}
