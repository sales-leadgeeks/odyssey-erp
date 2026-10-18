package main

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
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
	auditLogger := shared.NewAuditLogger(pool)
	journalService := journals.NewService(journals.NewRepository(pool), auditLogger, closepkg.NewService(closepkg.NewRepository(pool)))
	hooks := integration.NewHooks(journalService, periods.NewRepository(pool), mappings.NewRepository(pool))

	apRepo := ap.NewRepository(pool)
	apService := ap.NewService(apRepo, nil)
	if err := configureAPWorkerService(apService, hooks, taxService, fxResolver); err != nil {
		return nil, nil, err
	}
	apService.SetAuditLogger(auditLogger)
	return apService, ap.NewOrchestrator(ap.NewMatchingService(apRepo), ap.NewExceptionService(apRepo), apService, apRepo), nil
}
