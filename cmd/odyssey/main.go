package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/cache"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"

	fxcli "github.com/odyssey-erp/odyssey-erp/cmd/odyssey/cli"
	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	openings "github.com/odyssey-erp/odyssey-erp/internal/accounting/opening"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/periods"
	rateshttp "github.com/odyssey-erp/odyssey-erp/internal/accounting/rates"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/revaluation"
	"github.com/odyssey-erp/odyssey-erp/internal/analytics"
	"github.com/odyssey-erp/odyssey-erp/internal/analytics/export"
	analytichttp "github.com/odyssey-erp/odyssey-erp/internal/analytics/http"
	"github.com/odyssey-erp/odyssey-erp/internal/analytics/svg"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	approvalengine "github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/attachments"
	"github.com/odyssey-erp/odyssey-erp/internal/audit"
	audithttp "github.com/odyssey-erp/odyssey-erp/internal/audit/http"
	"github.com/odyssey-erp/odyssey-erp/internal/auth"
	boardpacksvc "github.com/odyssey-erp/odyssey-erp/internal/boardpack"
	boardpackhttp "github.com/odyssey-erp/odyssey-erp/internal/boardpack/http"
	closepkg "github.com/odyssey-erp/odyssey-erp/internal/close"
	closehttp "github.com/odyssey-erp/odyssey-erp/internal/close/http"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	cmmshttp "github.com/odyssey-erp/odyssey-erp/internal/cmms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/awss3"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/dhl"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/midtrans"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/midtransiris"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/mockpay"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/oidc"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/snapbank"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/stripe"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/whatsapp"
	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	consolhttp "github.com/odyssey-erp/odyssey-erp/internal/consol/http"
	"github.com/odyssey-erp/odyssey-erp/internal/crm"
	"github.com/odyssey-erp/odyssey-erp/internal/dashboard"
	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/docmail"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	documentshttp "github.com/odyssey-erp/odyssey-erp/internal/documents/http"
	"github.com/odyssey-erp/odyssey-erp/internal/documents/recognition"
	eliminationpkg "github.com/odyssey-erp/odyssey-erp/internal/elimination"
	eliminationhttp "github.com/odyssey-erp/odyssey-erp/internal/elimination/http"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payout"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/received"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/reversals"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	"github.com/odyssey-erp/odyssey-erp/internal/freight"
	fxservice "github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/gettingstarted"
	hrattendance "github.com/odyssey-erp/odyssey-erp/internal/hr/attendance"
	hrchecklists "github.com/odyssey-erp/odyssey-erp/internal/hr/checklists"
	hrcompensation "github.com/odyssey-erp/odyssey-erp/internal/hr/compensation"
	hremployees "github.com/odyssey-erp/odyssey-erp/internal/hr/employees"
	hrexpenses "github.com/odyssey-erp/odyssey-erp/internal/hr/expenses"
	hrleave "github.com/odyssey-erp/odyssey-erp/internal/hr/leave"
	hrovertime "github.com/odyssey-erp/odyssey-erp/internal/hr/overtime"
	hrperformance "github.com/odyssey-erp/odyssey-erp/internal/hr/performance"
	hrprofilechanges "github.com/odyssey-erp/odyssey-erp/internal/hr/profilechanges"
	hrreports "github.com/odyssey-erp/odyssey-erp/internal/hr/reports"
	hrschedule "github.com/odyssey-erp/odyssey-erp/internal/hr/schedule"
	"github.com/odyssey-erp/odyssey-erp/internal/insights"
	insightshhtp "github.com/odyssey-erp/odyssey-erp/internal/insights/http"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	jobmetrics "github.com/odyssey-erp/odyssey-erp/internal/jobs"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/marketplace"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/imports"
	"github.com/odyssey-erp/odyssey-erp/internal/messaging"
	"github.com/odyssey-erp/odyssey-erp/internal/modules"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/observability"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/parcels"
	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
	"github.com/odyssey-erp/odyssey-erp/internal/portal"
	"github.com/odyssey-erp/odyssey-erp/internal/pos"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement/sourcing"
	"github.com/odyssey-erp/odyssey-erp/internal/projects"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	qmshttp "github.com/odyssey-erp/odyssey-erp/internal/qms/http"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/reporting"
	"github.com/odyssey-erp/odyssey-erp/internal/roles"
	"github.com/odyssey-erp/odyssey-erp/internal/sales"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/search"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
	"github.com/odyssey-erp/odyssey-erp/internal/users"
	variancepkg "github.com/odyssey-erp/odyssey-erp/internal/variance"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
	"github.com/odyssey-erp/odyssey-erp/internal/wms"
	"github.com/odyssey-erp/odyssey-erp/jobs"
	"github.com/odyssey-erp/odyssey-erp/report"
)

type lineRenderer struct{}

func (lineRenderer) Line(width, height int, series []float64, labels []string, opts svg.LineOpts) (template.HTML, error) {
	return svg.Line(width, height, series, labels, opts)
}

type barRenderer struct{}

func (barRenderer) Bars(width, height int, seriesA, seriesB []float64, labels []string, opts svg.BarOpts) (template.HTML, error) {
	return svg.Bars(width, height, seriesA, seriesB, labels, opts)
}

type notificationEmailQueue struct{ client *jobs.Client }

type payrollDeliveryQueue struct{ client *jobs.Client }

func (q payrollDeliveryQueue) EnqueuePayslip(ctx context.Context, line payroll.RunLine) error {
	return jobs.EnqueuePayslip(ctx, q.client.AsynqClient(), line.CompanyID, line.PayslipID)
}

func (q notificationEmailQueue) EnqueueEmail(ctx context.Context, email notifications.Email) error {
	_, err := q.client.EnqueueSendEmail(ctx, jobs.SendEmailPayload{To: email.To, Subject: email.Subject, Body: email.Body, CorrelationID: email.CorrelationID})
	return err
}

type analyticsPeriodValidator struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
}

func (v analyticsPeriodValidator) ValidatePeriod(ctx context.Context, period string) error {
	if v.pool == nil || period == "" {
		return nil
	}
	companyID, ok := shared.CompanyIDFromContext(ctx)
	if !ok {
		return errors.New("analytics: no active company")
	}
	// A company that keeps no accounting periods yet may look at any month;
	// one that does, only at months of the ledger.
	const query = `SELECT NOT EXISTS (SELECT 1 FROM accounting_periods WHERE company_id = $1)
		OR EXISTS (SELECT 1 FROM periods WHERE TO_CHAR(start_date, 'YYYY-MM') <= $2 AND TO_CHAR(end_date, 'YYYY-MM') >= $2)`
	var accessible bool
	if err := v.pool.QueryRow(ctx, query, companyID, period).Scan(&accessible); err != nil {
		return fmt.Errorf("analytics: validate period: %w", err)
	}
	if !accessible {
		return fmt.Errorf("analytics: period %s not accessible", period)
	}
	return nil
}

// jobsTemplates adapts the view engine to the jobs package's TemplateRenderer,
// which is deliberately decoupled from internal/view. Without this adapter the
// jobs handler receives no renderer and silently serves a standalone fallback
// page instead of the application shell.
type jobsTemplates struct {
	engine *view.Engine
}

func (j jobsTemplates) Render(w http.ResponseWriter, name string, data any) error {
	viewData, ok := data.(jobs.ViewData)
	if !ok {
		return fmt.Errorf("jobs template data has unexpected type %T", data)
	}
	return j.engine.Render(w, name, view.TemplateData{
		Title:       viewData.Title,
		CurrentPath: viewData.CurrentPath,
		CSRFToken:   viewData.CSRFToken,
		Data:        viewData.Data,
	})
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "fx" {
		if err := runFXCommand(context.Background(), os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if app.InTestMode() {
		slog.Default().Info("test mode detected, skipping runtime startup")
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := app.LoadConfig()
	if err != nil {
		slog.Default().Error("load config", slog.Any("error", err))
		os.Exit(1)
	}

	logger := app.NewLogger(cfg)

	router, cleanup, err := buildRouter(ctx, cfg, logger)
	if err != nil {
		logger.Error("start application", slog.Any("error", err))
		os.Exit(1)
	}
	defer cleanup()

	// Route dump mode: print the real routing table and exit without serving.
	// The E2E suite uses this to derive its page coverage from the router
	// rather than a hand-maintained list. Bounded profiles emit only their
	// admitted surface so the manifest and running server share one contract.
	if os.Getenv("ODYSSEY_DUMP_ROUTES") != "" {
		if err := app.WriteRoutesForProfile(router, cfg.ReleaseProfile, os.Stdout); err != nil {
			logger.Error("dump routes", slog.Any("error", err))
			os.Exit(1)
		}
		return
	}

	// Workspace tenancy: holders of these roles see every company; everyone
	// else sees the companies of their active role assignments.
	logger.Info("rbac global roles", slog.Any("roles", cfg.GlobalRoleNames()))

	// The programs with which the worker reads files run as the same user where both are installed on one machine.
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && cfg.DocumentText && profile.Offers("GET /documents/library/{id}/versions/{versionID}/ocr") {
		if err := recognition.HideProcess(); err != nil {
			logger.Error("hide the application from the programs that read files", slog.Any("error", err))
		}
	}

	server := &http.Server{
		Addr:         cfg.AppAddr,
		Handler:      router,
		ReadTimeout:  cfg.AppReadTimeout,
		WriteTimeout: cfg.AppWriteTimeout,
	}

	go func() {
		logger.Info("starting http server", slog.String("addr", cfg.AppAddr))
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("http server", slog.Any("error", err))
			stop()
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		logger.Error("graceful shutdown", slog.Any("error", err))
	}
}

// buildRouter composes the whole HTTP application. The returned cleanup closes
// every client it opened, in reverse order; it is also what tests use, so they
// exercise the routes, services and middleware that ship.
func buildRouter(ctx context.Context, cfg *app.Config, logger *slog.Logger) (_ http.Handler, _ func(), err error) {
	var closers []func()
	release := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	defer func() {
		if err != nil {
			release()
		}
	}()

	dbpool, err := db.New(ctx, cfg.PGDSN)
	if err != nil {
		return nil, nil, fmt.Errorf("connect postgres: %w", err)
	}
	closers = append(closers, dbpool.Close)

	redisClient, err := cache.New(ctx, cfg.RedisAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("connect redis: %w", err)
	}
	if err := redisClient.Ping(ctx).Err(); err != nil {
		logger.Warn("redis ping", slog.Any("error", err))
	}
	closers = append(closers, func() {
		if err := redisClient.Close(); err != nil {
			logger.Warn("redis close", slog.Any("error", err))
		}
	})
	redisOpts, err := cache.AsynqOptions(cfg.RedisAddr)
	if err != nil {
		return nil, nil, fmt.Errorf("parse redis configuration: %w", err)
	}

	sessionManager := shared.NewSessionManager(redisClient, "odyssey_session", cfg.SessionSecret, cfg.SessionTTL, cfg.SecureCookies())
	csrfManager := shared.NewCSRFManager(cfg.CSRFSecret)

	releaseProfile, err := app.ParseReleaseProfile(cfg.ReleaseProfile)
	if err != nil {
		return nil, nil, fmt.Errorf("parse release profile: %w", err)
	}
	templates, err := view.NewEngine(view.WithPathAllowed(releaseProfile.Offers))
	if err != nil {
		return nil, nil, fmt.Errorf("parse templates: %w", err)
	}

	vault, err := shared.NewVault()
	if err != nil {
		if cfg.IsProduction() {
			return nil, nil, fmt.Errorf("init vault: %w", err)
		}
		logger.Error("init vault", slog.Any("error", err))
	}
	signInChecker := signin.NewChecker(sessionManager.Attempts(), vault, logger)
	if !signin.PublishedPasswordsWork(cfg.AppEnv) {
		signInChecker.RefusePublished()
	}
	authHandler := auth.NewHandler(logger, auth.NewService(auth.NewRepository(dbpool), signInChecker), templates, sessionManager, csrfManager)

	auditLogger := shared.NewAuditLogger(dbpool)
	approvalRecorder := shared.NewApprovalRecorder(dbpool, logger)
	idempotencyStore := shared.NewIdempotencyStore(dbpool)
	closeRepo := closepkg.NewRepository(dbpool)
	closeService := closepkg.NewService(closeRepo)
	closeService.SetAuditLogger(auditLogger)

	journalRepo := journals.NewRepository(dbpool)
	periodRepo := periods.NewRepository(dbpool)
	mappingRepo := mappings.NewRepository(dbpool)

	journalService := journals.NewService(journalRepo, auditLogger, closeService)
	reportClient := report.NewClient(cfg.GotenbergURL)
	accountingHandler := accounting.NewHandler(logger, dbpool, templates, csrfManager, auditLogger, closeService)
	accountingHandler.SetPDFClient(reportClient)
	accountingHandler.SetAssetDisposer(fixedassets.NewService(dbpool, journalService).WithPeriodGuard(closeService))
	integrationHooks := integration.NewHooks(journalService, periodRepo, mappingRepo)

	rates := fxservice.Resolver{Repo: fxservice.NewRepository(dbpool), MaxAge: cfg.FXMaxRateAge}
	bankingService := banking.NewService(dbpool, logger, journalService, rates)
	bankingHandler := banking.NewHandler(logger, bankingService, templates, csrfManager)

	forecastService := forecasting.NewService(forecasting.NewPGRepository(dbpool), forecasting.NewBooks(dbpool), rates, logger)
	financeAutomationSettings := automation.NewRepository(dbpool)
	forecastHandler := forecasting.NewHandler(forecastService, financeAutomationSettings)

	treasuryRepo := treasury.NewPGRepository(dbpool)
	treasuryService := treasury.NewService(treasuryRepo, nil, logger, financeAutomationSettings)
	treasuryHandler := treasury.NewHandler(treasuryService)

	inventoryRepo := inventory.NewRepository(dbpool)
	inventoryService := inventory.NewService(inventoryRepo, auditLogger, idempotencyStore, inventory.ServiceConfig{}, integrationHooks)

	procurementRepo := procurement.NewRepository(dbpool)
	procurementService := procurement.NewService(logger, procurementRepo, inventoryService, approvalRecorder, auditLogger, idempotencyStore, integrationHooks)
	procurementService.SetRateResolver(rates)

	rbacService := rbac.NewService(rbac.NewRepository(dbpool))
	rbacMiddleware := rbac.Middleware{Service: rbacService, Logger: logger}
	accountingHandler.SetLedgerMutationGuard(rbacMiddleware.RequireAny(shared.PermFinanceGLEdit))

	usersRepo := users.NewRepository(dbpool)
	usersService := users.NewService(usersRepo, cfg.GlobalRoleNames()...)
	usersHandler := users.NewHandler(logger, usersService, templates, csrfManager, sessionManager, rbacMiddleware, cfg.GlobalRoleNames()...)

	rolesRepo := roles.NewRepository(dbpool)
	rolesService := roles.NewService(rolesRepo)
	rolesHandler := roles.NewHandler(logger, rolesService, templates, csrfManager, sessionManager, rbacMiddleware)

	reportPages := reporting.NewPages(dbpool, reporting.NewReader(dbpool).ForPages(cfg.LongestRequest()), app.ReportRights(rbacService, cfg.ReleaseProfile), logger, templates, csrfManager)
	permissionsHandler := rbac.NewPermissionsHandler(logger, rbacService, templates, csrfManager, sessionManager, rbacMiddleware)
	accessService := access.NewService(dbpool, cfg.GlobalRoleNames(), app.ScopesPermissions(cfg.ReleaseProfile))
	// The worker does this every 15 minutes; after an upgrade nobody should wait for it.
	if err := accessService.SyncRoles(ctx); err != nil {
		logger.Error("apply roles", slog.Any("error", err))
	}
	usersHandler.SetDirectory(accessService)
	usersRepo.SetRights(accessService)
	permissionsHandler.SetAdministration(access.JSON{Service: accessService, Read: rbacService})
	accessHandler := access.NewHandler(logger, accessService, templates, csrfManager, rbacMiddleware)

	jobClient, err := jobs.NewClient(redisOpts)
	if err != nil {
		return nil, nil, fmt.Errorf("init job client: %w", err)
	}
	closers = append(closers, func() {
		if err := jobClient.Close(); err != nil {
			logger.Warn("close job client", slog.Any("error", err))
		}
	})
	outboxRepo := outbox.NewRepository(dbpool)
	connectorsRepo := connectors.NewRepository(dbpool)
	connectorsRegistry := connectors.NewRegistry()
	providerOptions := connectors.ProviderOptions{
		Vault:           vault,
		HTTPClient:      providerClient(cfg.ConnectorDevelopmentMode),
		DevelopmentMode: cfg.ConnectorDevelopmentMode,
	}
	// Customers pay online in the full profile only: the others serve neither the pages nor the notices of a provider.
	if releaseProfile == app.ReleaseProfileFull {
		connectorsRegistry.Register("stripe", stripe.NewAdapter(logger, providerOptions))
		connectorsRegistry.Register("midtrans", midtrans.NewAdapter(logger, vault, providerOptions))
		if cfg.ConnectorDevelopmentMode {
			connectorsRegistry.Register("mockpay", mockpay.NewAdapter(logger))
		}
	}
	identityProvider := oidc.NewAdapter(logger, providerOptions)
	connectorsRegistry.Register("oidc", identityProvider)
	// v0.10-core has no page to connect a provider, nor the table of those who use one. A provider needs the address
	// to send people back to. A nil *SingleSignOn still ends the sessions that began at one.
	var singleSignOn *auth.SingleSignOn
	if releaseProfile != app.ReleaseProfileV010Core && cfg.AppBaseURL != "" {
		singleSignOn = auth.NewSingleSignOn(dbpool, identityProvider, cfg.GlobalRoleNames(), cfg.AppBaseURL, cfg.SecureCookies())
		authHandler.SetSingleSignOn(singleSignOn)
	}
	connectorsRegistry.Register("shopify", shopify.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("whatsapp", whatsapp.NewAdapter(logger, vault, providerOptions))
	connectorsRegistry.Register("dhl", dhl.NewAdapter(logger, providerOptions))
	if releaseProfile != app.ReleaseProfileV010Core { // whose reports go nowhere
		connectorsRegistry.Register("awss3", awss3.NewAdapter(logger, vault, providerOptions))
	}
	connectorsRegistry.Register(snapbank.Provider, snapbank.Connector{Adapter: snapbank.NewAdapter(snapbank.Options{ProviderOptions: providerOptions})})
	bankFeedPorts := snapbank.Ports(dbpool, connectorsRepo, providerOptions)
	bankFeedsHandler := bankfeeds.NewHandler(bankfeeds.NewServiceWithProviderRouter(bankfeeds.NewPGRepository(dbpool), bankingService, bankFeedPorts), logger)
	bankFeedsHandler.SetEventEnqueuer(func(ctx context.Context, companyID, eventID int64) error {
		_, err := jobClient.EnqueueBankFeedsEvent(ctx, companyID, eventID)
		return err
	})
	forecastHandler.SetPages(forecasting.NewPages(dbpool, forecastService, financeAutomationSettings, logger, templates, csrfManager, rbacMiddleware))
	bankFeedsHandler.SetPages(bankfeeds.NewPages(dbpool, logger, templates, csrfManager, bankFeedPorts, func(ctx context.Context, companyID, connectionID int64) error {
		_, err := jobClient.EnqueueBankFeedsSync(ctx, companyID, connectionID)
		return err
	}))
	payoutDesk := payout.New(dbpool, connectorsRepo, treasuryRepo, payout.Options{Providers: providerOptions, RealMoney: cfg.IsProduction()}, logger)
	if cfg.PaysThroughProviders() {
		connectorsRegistry.Register(midtransiris.Provider, midtransiris.Connector{Adapter: payoutDesk.Provider})
	}
	financeAutomationOutbox := automation.NewOutboxRepository(dbpool)
	operationsReader := treasury.NewOperationsRepository(dbpool)
	treasuryPages := treasury.NewOperationsHandler(
		logger,
		treasury.NewOperationsService(operationsReader, financeAutomationOutbox),
		templates,
		csrfManager,
		rbacMiddleware,
	)
	treasuryPages.SetRules(treasury.NewRulesRepository(dbpool))
	treasuryHandler.SetOperationsHandler(treasuryPages)
	batchPages := treasury.NewPages(treasuryPages, treasuryService, dbpool)
	treasuryHandler.SetPages(batchPages)
	if cfg.PaysThroughProviders() {
		enqueuer := treasury.NewBatchExecutionEnqueuer(treasuryRepo, financeAutomationOutbox, payoutDesk.Coordinator, payoutDesk.Connection)
		treasuryService.SetExecutionEnqueuer(enqueuer)
		batchPages.SetPayouts(treasury.NewPayouts(enqueuer, treasuryService, dbpool))
	}
	connectorsProcessor := connectors.NewInboxProcessor(connectorsRepo, connectorsRegistry, logger)
	connectorsHandler := connectors.NewWebhookHandler(connectorsProcessor)

	connectorsService := connectors.NewService(connectorsRepo, vault, connectorsRegistry)
	connectorsService.SetReturnURL(paymentDonePage(cfg.AppBaseURL))
	connectorsAdminHandler := connectors.NewAdminHandler(connectorsService, logger, templates, csrfManager, rbacMiddleware)
	connectorsAdminHandler.SetPublicURL(cfg.AppBaseURL)
	connectorsAdminHandler.SetOperations(connectors.NewOperations(dbpool, connectorsService, logger))
	var shopOrders *marketplace.Pages
	if releaseProfile == app.ReleaseProfileFull { // the others hold the orders of shops
		connectorsAdminHandler.SetShops(marketplace.NewSettings(dbpool, connectorsService))
		connectorsAdminHandler.SetCarriers(parcels.NewSettings(dbpool))
		shopOrders = marketplace.NewPages(dbpool, templates, csrfManager, rbacMiddleware, logger)
	}

	notificationRepo := notifications.NewRepository(dbpool)
	notificationService := notifications.NewService(notificationRepo)
	notificationDispatcher := notifications.NewDispatcher(notificationService, notificationRepo, notificationEmailQueue{client: jobClient}, nil).LinkTo(cfg.AppBaseURL)
	noticeChoices := notifications.NewChoices(dbpool, logger, templates, csrfManager, rbacMiddleware, releaseProfile.Offers)
	if releaseProfile == app.ReleaseProfileFull { // the others have no address to which a provider sends its news
		notificationDispatcher.SetMessaging(messaging.NewSender(dbpool, cfg.AppBaseURL))
		connectorsAdminHandler.SetMessages(messaging.NewSettings(dbpool, connectorsService, cfg.AppBaseURL))
		noticeChoices.SetPhones(messaging.NewPeople(dbpool, cfg.AppBaseURL, jobClient.EnqueueConnectorSweep, logger))
	}
	forecastService.WarnWith(forecasting.Notices(dbpool, notificationDispatcher))
	if singleSignOn != nil {
		rules := singleSignOn.Rules()
		connectorsAdminHandler.SetSignInRules(rules)
		authHandler.SetExceptionNotice(func(ctx context.Context, userID int64) {
			if err := rules.TellAboutException(ctx, notificationDispatcher, userID); err != nil {
				logger.Warn("tell about an emergency password", slog.Any("error", err))
			}
		})
	}
	if releaseProfile != app.ReleaseProfileV010Core {
		authHandler.SetPasswordLinks(auth.NewPasswordLinks(dbpool, sessionManager.Attempts(), notificationEmailQueue{client: jobClient}, notificationDispatcher, cfg.AppBaseURL, logger))
	}
	tellAboutPassword := func(ctx context.Context, userID int64) {
		if err := notificationDispatcher.Dispatch(ctx, notifications.PasswordGiven(userID, rand.Text())); err != nil {
			logger.Warn("tell about a new password", slog.Any("error", err))
		}
	}
	accessHandler.OnNewPassword(tellAboutPassword)
	authHandler.SetLinkNotice(func(ctx context.Context, userID int64, email string) {
		if err := notificationDispatcher.Dispatch(ctx, notifications.IdentityLinked(userID, email, rand.Text())); err != nil {
			logger.Warn("tell about a linked identity", slog.Any("error", err))
		}
	})
	notificationHandler := notifications.NewHandler(notificationService)
	approvalRepo := approvalengine.NewRepository(dbpool)
	approvalRepo.SetAccess(cfg.GlobalRoleNames(), app.ScopesPermissions(cfg.ReleaseProfile))
	approvalService := approvalengine.NewService(approvalRepo, approvalengine.NewNotificationAdapter(notificationDispatcher))
	approvalService.RegisterFinalizer("PO", procurementService)
	procurementService.SetApprovalEngine(approvalService)
	sourcingService := procurement.NewSourcingService(procurement.NewSourcingRepository(dbpool), approvalService, auditLogger, procurement.NewAsynqRFQEmailQueue(jobClient.AsynqClient()))
	approvalService.RegisterFinalizer("RFQ_AWARD", sourcingService)
	approvalsHandler := approvalengine.NewHandler(logger, approvalService, templates, csrfManager, rbacMiddleware, dbpool)
	hrCompensationService := hrcompensation.NewService(dbpool, auditLogger)
	hrEmployeeService := hremployees.NewService(dbpool, auditLogger)
	hrEmployeeService.SetCompensationCreator(hrCompensationService)
	hrEmployeesHandler := hremployees.NewHandler(logger, hrEmployeeService, hrCompensationService, templates, csrfManager, rbacMiddleware)
	hrScheduleService := hrschedule.NewService(dbpool, auditLogger)
	hrScheduleHandler := hrschedule.NewHandler(logger, hrScheduleService, templates, csrfManager, rbacMiddleware)
	hrLeaveService := hrleave.NewService(dbpool, approvalService, auditLogger, hrScheduleService)
	approvalService.RegisterFinalizer("LEAVE", hrLeaveService)
	hrLeaveHandler := hrleave.NewHandler(logger, hrLeaveService, templates, csrfManager, rbacMiddleware)
	hrOvertimeService := hrovertime.NewService(dbpool, approvalService, auditLogger, notificationDispatcher)
	approvalService.RegisterFinalizer("OVERTIME", hrOvertimeService)
	hrOvertimeHandler := hrovertime.NewHandler(logger, hrOvertimeService, templates, csrfManager, rbacMiddleware)
	hrExpenseService := hrexpenses.NewService(dbpool, approvalService, auditLogger)
	if releaseProfile.Offers("GET /hr/expenses/payments") { // else nobody could pay what is posted
		hrExpenseService.SetLedger(journalService)
	}
	approvalService.RegisterFinalizer("EXPENSE", hrExpenseService)
	hrProfileChangeService := hrprofilechanges.NewService(dbpool, approvalService, auditLogger, hrCompensationService)
	approvalService.RegisterFinalizer(hrprofilechanges.Module, hrProfileChangeService)
	hrExpensesHandler := hrexpenses.NewHandler(logger, hrExpenseService, templates, csrfManager, rbacMiddleware)
	hrProfileChangeHandler := hrprofilechanges.NewHandler(logger, hrProfileChangeService, hrEmployeeService, hrCompensationService, templates, csrfManager, rbacMiddleware)
	hrAttendanceService := hrattendance.NewService(dbpool)
	hrAttendanceHandler := hrattendance.NewHandler(logger, hrAttendanceService, templates, csrfManager, rbacMiddleware)
	hrChecklistService := hrchecklists.NewService(dbpool, auditLogger, hrEmployeeService, notificationDispatcher)
	hrChecklistService.SetAccess(accessService)
	hrChecklistsHandler := hrchecklists.NewHandler(logger, hrChecklistService, hrEmployeeService, templates, csrfManager, rbacMiddleware)
	hrEmployeesHandler.SetChecklists(hrchecklists.NewEmployeeDetailSource(hrChecklistService))
	hrPerformanceService := hrperformance.NewService(dbpool, hrEmployeeService, auditLogger)
	hrPerformanceHandler := hrperformance.NewHandler(logger, hrPerformanceService, hrEmployeeService, templates, csrfManager, rbacMiddleware)
	hrReportsService := hrreports.NewService(dbpool, hrScheduleService)
	if releaseProfile == app.ReleaseProfileV010Core { // as it was released
		hrReportsService.ShowEveryGroup()
	}
	hrReportsHandler := hrreports.NewHandler(logger, hrReportsService, auditLogger, templates, csrfManager, rbacMiddleware)
	payrollRepo := payroll.NewRepository(dbpool)
	reportPages.SetQueue(func(ctx context.Context, companyID, runID int64) error {
		return jobs.EnqueueReportRun(ctx, jobClient.AsynqClient(), companyID, runID)
	})
	payrollService := payroll.NewService(payrollRepo, approvalService, journalService, payrollDeliveryQueue{client: jobClient})
	approvalService.RegisterFinalizer("PAYROLL", payrollService)
	taxRepo := tax.NewRepository(dbpool)
	taxService := tax.NewService(taxRepo, tax.ReviewedSchemaValidator{})
	taxHandler := tax.NewHandler(logger, taxService, templates, csrfManager, rbacMiddleware)

	arRepo := ar.NewRepository(dbpool)
	arService := ar.NewService(arRepo)
	arInvoicing := deliveryorders.NewInvoicingAdapter(dbpool)
	arService.SetDeliveryService(arInvoicing)
	arService.SetReturnDeliveryService(arInvoicing)
	arService.SetAccountingService(integrationHooks)
	arService.SetTaxService(taxService)
	arService.SetFXResolver(rates)

	documentSender := docmail.NewSender(dbpool, jobClient.AsynqClient())
	arHandler := ar.NewHandler(logger, arService, templates, csrfManager, sessionManager, rbacMiddleware, documentSender)
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && profile == app.ReleaseProfileFull {
		arHandler.TakeOnlinePayments(onlinePayments{svc: connectorsService, issues: connectorsRepo, pool: dbpool})
	}
	arHandler.SetNotificationDispatcher(notificationDispatcher)
	formChoices := choices.NewService(dbpool)
	arHandler.SetChoices(formChoices)

	apRepo := ap.NewRepository(dbpool)
	apService := ap.NewService(apRepo, procurementService)
	apService.SetIntegrationHandler(integrationHooks)
	apService.SetTaxService(taxService)
	apService.SetFXResolver(rates)
	treasuryService.SetPayables(batchPayments{pool: dbpool, payables: apService})
	apHandler := ap.NewHandler(logger, apService, templates, csrfManager, sessionManager, rbacMiddleware)
	apHandler.SetChoices(formChoices)
	var creditsHandler *credits.Handler
	receivedHandler := received.NewHandler(logger, received.NewService(dbpool, integrationHooks), templates, rbacMiddleware)
	reversalsHandler := reversals.NewHandler(logger, reversals.NewService(dbpool, integrationHooks, taxService), templates, rbacMiddleware)
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && profile != app.ReleaseProfileV010Core {
		arHandler.OfferReversals()
		apHandler.OfferReversals()
		creditsService := credits.NewService(dbpool, integrationHooks, rates)
		creditsService.KeepBack(taxService)
		creditsService.TakeFrom(bankingService)
		creditsHandler = credits.NewHandler(logger, creditsService, templates, rbacMiddleware)
		arService.UseAdvances(credits.Planner{Service: creditsService, Side: credits.Receivable})
		apService.UseAdvances(credits.Planner{Service: creditsService, Side: credits.Payable})
		arHandler.ShowAdvances(creditsHandler.ForInvoice(credits.Receivable))
		apHandler.ShowAdvances(creditsHandler.ForInvoice(credits.Payable))
		bankingHandler.OfferAdvances(creditsHandler.Records)
		arService.KeepCredits(credits.Mover{Side: credits.Receivable, Ledger: integrationHooks}.Free)
		apService.KeepCredits(credits.Mover{Side: credits.Payable, Tax: taxService, Ledger: integrationHooks}.FreeTaxed)
		apHandler.OfferMatching()
		apHandler.OfferWithholding()
		taxHandler.OfferSettings(taxRepo)
	}
	// Match (and, on a match, post) new invoices inside the create request;
	// the queued ap:invoice_process task is the retry path.
	apOrchestrator := ap.NewOrchestrator(ap.NewMatchingService(apRepo), ap.NewExceptionService(apRepo), apService, apRepo)
	apHandler.SetInlineProcessor(apOrchestrator.ProcessInvoice)
	apHandler.SetEnqueueJob(func(companyID, invoiceID, createdBy int64) error {
		return jobs.EnqueueProcessAPInvoice(jobClient.AsynqClient(), companyID, invoiceID, createdBy)
	})

	closeHandler := closehttp.NewHandler(logger, closeService, templates, csrfManager, rbacMiddleware)
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && !profile.AllowsPath("/close-runs") {
		closeHandler.WithoutRuns()
	}
	eliminationRepo := eliminationpkg.NewRepository(dbpool)
	eliminationService := eliminationpkg.NewService(eliminationRepo, journalService)
	eliminationHandler := eliminationhttp.NewHandler(logger, eliminationService, templates, csrfManager, rbacMiddleware)

	analyticsRepo := analytics.NewRepository(dbpool)
	analyticsCache := analytics.NewCache(redisClient, 10*time.Minute)
	analyticsService := analytics.NewService(analyticsRepo, analyticsCache)
	pdfExporter := &export.PDFExporter{Endpoint: cfg.GotenbergURL, Client: http.DefaultClient}
	analyticsValidator := analyticsPeriodValidator{pool: dbpool, logger: logger}
	analyticsHandler := analytichttp.NewHandler(
		logger,
		analyticsService,
		templates,
		lineRenderer{},
		barRenderer{},
		pdfExporter,
		rbacService,
		analyticsValidator,
	)

	insightsRepo := insights.NewRepository(dbpool)
	insightsService := insights.NewService(insightsRepo)
	insightsHandler := insightshhtp.NewHandler(logger, insightsService, templates, rbacService)
	insightsHandler.SetChoices(formChoices)
	auditRepo := audit.NewRepository(dbpool)
	auditService := audit.NewService(auditRepo)
	auditExporter := audit.NewExporter(templates)
	auditExporter.SetPDFClient(reportClient)
	auditHandler := audithttp.NewHandler(logger, auditService, templates, auditExporter, rbacService)
	metrics := observability.NewMetrics()
	jobmetrics.NewMetrics(metrics.Registerer())

	inventoryHandler := inventory.NewHandler(logger, inventoryService, templates, csrfManager, sessionManager, rbacMiddleware, dbpool)
	inventoryHandler.SetReorder(procurementService.Reorder)
	procurementHandler := procurement.NewHandler(logger, procurementService, templates, csrfManager, sessionManager, rbacMiddleware, documentSender)
	procurementHandler.SetForms(choices.NewService(dbpool), procurementRepo)
	var supplierPages *sourcing.Handler
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && profile != app.ReleaseProfileV010Core {
		procurementHandler.OfferOrderPages()
		inventoryHandler.OfferLots(inventoryRepo)
		suppliers := sourcing.NewService(dbpool, rates)
		procurementService.SetContracts(suppliers)
		suppliers.SetOrders(procurementService)
		approvalRepo.SetCheck("PO", suppliers.MayApprove)
		supplierPages = sourcing.NewHandler(logger, suppliers, formChoices, templates, rbacMiddleware, documentSender)
		procurementHandler.OfferSuppliers(supplierPages.MountRoutes)
	}
	procurementHandler.ServePrograms(sourcingService, procurement.NewContractService(dbpool), procurement.NewScorecardService(dbpool))

	salesService := sales.NewService(dbpool)
	salesService.Orders.SetRates(rates)
	hasPriceLists := releaseProfile.Offers("GET /sales/price-lists")
	if hasPriceLists {
		salesService.ByLists()
	}
	salesHandler := sales.NewHandler(logger, salesService, templates, csrfManager, sessionManager, rbacMiddleware, jobClient.AsynqClient())
	if creditsHandler != nil {
		salesHandler.ShowAdvances(creditsHandler.ForOrder(credits.Receivable))
		procurementHandler.ShowAdvances(creditsHandler.ForOrder(credits.Payable))
	}
	crmService := crm.NewService(crm.NewRepository(dbpool), salesService.Customers, salesService.Quotations, crm.NewNotificationAdapter(notificationDispatcher))
	crmHandler := crm.NewHandler(logger, crmService, templates, csrfManager, rbacMiddleware)
	crmHandler.SetForms(salesshared.Forms{Choices: choices.NewService(dbpool), Lists: hasPriceLists})

	var firstSteps *gettingstarted.Pages
	if releaseProfile.Offers("GET " + gettingstarted.Path) {
		firstSteps = gettingstarted.NewPages(dbpool, logger, templates, rbacMiddleware, cfg.WorkerSystemUserID, releaseProfile.Offers)
	}
	masterdataHandler := masterdata.NewHandler(logger, dbpool, templates, csrfManager, sessionManager, rbacMiddleware, cfg.GlobalRoleNames()...)
	if supplierPages != nil {
		masterdataHandler.ShowCourse(supplierPages.SupplierCourse)
	}

	if releaseProfile.Offers("POST /masterdata/products/{id}/units") {
		masterdataHandler.OfferUnits()
	}

	var companyModules *modules.Store // the certified release has no page for them
	if releaseProfile != app.ReleaseProfileV010Core {
		companyModules = modules.NewStore(dbpool)
	}
	payrollProcessor := payroll.NewPayslipProcessor(payrollRepo, reportClient, nil, letterhead.NewReader(dbpool))
	payrollHandler := payroll.NewHandler(logger, payrollService, payrollRepo, payrollProcessor, templates, csrfManager, rbacMiddleware)
	if releaseProfile != app.ReleaseProfileV010Core {
		payrollHandler.OfferPages()
	}
	reportHandler := report.NewHandler(reportClient, logger)
	reportHandler.SetDocuments(reportDocuments{pool: dbpool, stock: inventoryService, receipts: procurementService})
	creditNotePDF, err := ar.NewCreditNotePDFRenderer(reportClient, letterhead.NewReader(dbpool))
	if err != nil {
		return nil, nil, fmt.Errorf("init AR credit note PDF renderer: %w", err)
	}
	arHandler.SetCreditNotePDFRenderer(creditNotePDF)
	debitNotePDF, err := ap.NewDebitNotePDFRenderer(reportClient, letterhead.NewReader(dbpool))
	if err != nil {
		return nil, nil, fmt.Errorf("init AP debit note PDF renderer: %w", err)
	}
	apHandler.SetDebitNotePDFRenderer(debitNotePDF)

	consolRepo := consol.NewRepository(dbpool)
	consolService := consol.NewService(consolRepo)
	consolBSService := consol.NewBalanceSheetService(consolRepo)
	consolPLService := consol.NewProfitLossService(consolRepo)

	consolBSHandler, err := consolhttp.NewBalanceSheetHandler(logger, consolBSService, templates, csrfManager, sessionManager, rbacMiddleware, reportClient)
	if err != nil {
		return nil, nil, fmt.Errorf("init consol bs handler: %w", err)
	}

	consolPLHandler, err := consolhttp.NewProfitLossHandler(logger, consolPLService, templates, csrfManager, sessionManager, rbacMiddleware, reportClient)
	if err != nil {
		return nil, nil, fmt.Errorf("init consol pl handler: %w", err)
	}

	consolHandler, err := consolhttp.NewHandler(logger, consolService, consolBSHandler, consolPLHandler, templates, csrfManager, sessionManager, rbacMiddleware, reportClient)
	if err != nil {
		return nil, nil, fmt.Errorf("init consolidation handler: %w", err)
	}
	consolHandler.SetGroups(consolRepo)
	consolHandler.SetSetup(consol.NewSetup(dbpool))
	varianceRepo := variancepkg.NewRepository(dbpool)
	varianceService := variancepkg.NewService(varianceRepo)
	boardpackRepo := boardpacksvc.NewRepository(dbpool)
	boardpackService := boardpacksvc.NewService(boardpackRepo)
	boardpackStorage, err := boardpacksvc.NewStorage(ctx, boardpacksvc.StorageConfig{
		Driver:          cfg.BoardPackStorageDriver,
		LocalDir:        cfg.BoardPackStorageDir,
		Endpoint:        cfg.BoardPackS3Endpoint,
		Region:          cfg.BoardPackS3Region,
		Bucket:          cfg.BoardPackS3Bucket,
		AccessKeyID:     cfg.BoardPackS3AccessKeyID,
		SecretAccessKey: cfg.BoardPackS3SecretAccessKey,
		UsePathStyle:    cfg.BoardPackS3UsePathStyle,
		AutoCreate:      cfg.BoardPackS3AutoCreate,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("init board pack storage: %w", err)
	}

	varianceHandler := variancepkg.NewHandler(logger, varianceService, templates, csrfManager, rbacMiddleware, jobClient)
	boardpackHandler := boardpackhttp.NewHandler(logger, boardpackService, templates, csrfManager, rbacMiddleware, jobClient, boardpackStorage)

	inspector := asynq.NewInspector(redisOpts)
	closers = append(closers, func() {
		if err := inspector.Close(); err != nil {
			logger.Warn("inspector close", slog.Any("error", err))
		}
	})
	jobHandler := jobs.NewHandler(inspector, logger, jobsTemplates{engine: templates})
	dashboardService := dashboard.NewService(dbpool)
	dashboardHandler := dashboard.NewHandler(logger, dashboardService, rbacMiddleware)
	wmsHandler := wms.NewHandler(rbacMiddleware, dbpool, inventoryService, templates, csrfManager, logger)
	apiHandler := apihttp.NewHandler(dbpool, vault, []byte(cfg.SessionSecret))
	apiHandler.SetRights(rbacService)
	portalHandler := portal.NewHandler(dbpool, templates, csrfManager, rbacMiddleware)
	portalHandler.SetSignIn(signInChecker)
	portalHandler.OnNewPassword(tellAboutPassword)
	if singleSignOn != nil {
		portalHandler.SetBound(singleSignOn.Bound)
	}
	if releaseProfile.Offers("POST /portal/customer/invoices/{id}/pay") {
		portalHandler.SetPayments(portalPayments{online: onlinePayments{svc: connectorsService, issues: connectorsRepo, pool: dbpool}, invoices: arService})
	}
	portalHandler.SetHRServices(hrLeaveService, hrOvertimeService, hrExpenseService, hrProfileChangeService, hrScheduleService)
	portalHandler.SetEmployeeProfileService(hrEmployeeService)
	posHandler := pos.NewHandler(pos.NewService(pos.NewRepository(dbpool)), rbacMiddleware, dbpool)
	till := pos.NewTill(dbpool, inventoryService, integrationHooks)
	if hasPriceLists {
		till.ByLists()
	}
	posHandler.SetTill(till)
	posHandler.SetPages(templates, csrfManager)
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && profile != app.ReleaseProfileV010Core {
		posHandler.ShowLots(inventoryRepo)
	}
	projectsHandler := projects.NewHandler(logger, projects.NewService(dbpool, rates), rbacMiddleware, templates, csrfManager)
	afterCore := releaseProfile != app.ReleaseProfileV010Core // which has no pages to decide on, and none for accounts
	mrpHandler := mrp.NewHandler(mrp.NewService(mrp.NewRepository(dbpool).WithDecisionGates(afterCore)), rbacMiddleware, dbpool)
	mrpHandler.SetDecisionGates(afterCore)
	mrpHandler.SetProductionCosts(afterCore)
	mrpHandler.SetSignIn(signInChecker, app.ScopesPermissions(cfg.ReleaseProfile))
	mrpHandler.SetInventoryService(inventoryService)
	mrpHandler.SetManufacturingAccounting(integrationHooks)
	mrpHandler.SetUI(templates, csrfManager)
	mrpHandler.SetOutboxRepository(outboxRepo)

	documentsRepo := documents.NewRepository(dbpool)
	sharedStorage, documentStorageDir, err := openDocumentStorage(ctx, cfg)
	if err != nil {
		if app.DocumentStorageRequired(cfg) {
			return nil, nil, fmt.Errorf("init documents storage: %w", err)
		}
		logger.Warn("init documents storage", slog.String("dir", documentStorageDir), slog.Any("error", err))
	}
	documentsService := documents.NewService(documentsRepo, sharedStorage)
	documentsService.LimitUploads(cfg.MaxUploadMB)
	if profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile); err == nil && profile != app.ReleaseProfileV010Core {
		documentsService.Control(signInChecker, app.ScopesPermissions(cfg.ReleaseProfile))
		documentsService.ShowAudience(documents.NewAudience(redisClient))
	}
	if releaseProfile.Offers("GET /documents/library/{id}/versions/{versionID}/ocr") {
		queue := jobs.DocumentTextQueue(jobClient.AsynqClient())
		if !cfg.DocumentText {
			queue = nil
		}
		documentsService.ReadTexts(queue)
	}
	portalHandler.SetDocumentsService(documentsService)
	portalHandler.SetStaff(notificationEmailQueue{client: jobClient}, cfg.AppBaseURL, choices.NewService(dbpool), releaseProfile.Offers("GET /portal/admin"))
	portalHandler.SetPayslips(func(ctx context.Context, companyID, payslipID, userID int64) ([]byte, error) {
		line, err := payrollService.OwnPayslip(ctx, companyID, payslipID, userID)
		if err != nil {
			return nil, errors.Join(shared.ErrNotFound, err) // missing or somebody else's
		}
		return payrollProcessor.Render(ctx, companyID, payroll.PayslipRecord{ID: payslipID, Line: line, PeriodCode: line.PeriodCode})
	})
	documentsHandler := documentshttp.NewHandler(logger, documentsService, templates, csrfManager, rbacMiddleware, nil)

	var recordFiles *attachments.Handler
	if releaseProfile.Offers("GET /files/{kind}/{id}") {
		recordFiles = attachments.NewHandler(logger, dbpool, documentsService, templates, csrfManager, rbacMiddleware)
	}

	cmmsRepo := cmms.NewRepository(dbpool)
	cmmsService := cmms.NewService(cmmsRepo)
	if releaseProfile != app.ReleaseProfileV010Core {
		cmmsService.MoveStock(inventoryService)
	}
	cmmsHandler := cmmshttp.NewHandler(logger, cmmsService, templates, csrfManager, rbacMiddleware, dbpool)

	qmsRepo := qms.NewRepository(dbpool)
	qmsService := qms.NewService(qmsRepo)
	wireAuditLoggers(auditLogger, arService, apService, cmmsService, qmsService)
	qmsHandler := qmshttp.NewHandler(logger, qmsService, templates, csrfManager, rbacMiddleware, dbpool, outboxRepo)

	apiHandler.TakeFromDevices(cmmsService, qmsService)

	mrpHandler.SetQMSService(qmsService)
	if wireQualityHolds(releaseProfile, inventoryService, procurementService, mrpHandler, qmsService) {
		logger.Info("quality holds enforced on outbound stock moves", slog.String("release_profile", string(releaseProfile)))
	}

	transport, transfers := logistics.NewTransport(dbpool), distribution.NewTransfers(dbpool, inventoryService, integrationHooks)
	deliveries := deliveryorders.NewService(deliveryorders.NewRepository(dbpool))
	deliveries.SetInventory(deliveryorders.NewInventoryAdapter(inventoryService))
	loads := distribution.NewLoads(dbpool, transfers, app.LoadDeliveries{Orders: deliveries}, app.LoadTrips{Transport: transport})
	loadHandler := distribution.NewLoadHandler(logger, loads, rbacMiddleware, templates, csrfManager)
	var parcelPages *parcels.Pages
	if releaseProfile == app.ReleaseProfileFull { // which has the pages for carriers
		parcelPages = parcels.NewPages(parcels.NewService(dbpool), templates, csrfManager, rbacMiddleware, logger)
		loadHandler.SetBookings(parcelPages)
	}

	// Init Freight Module
	freightQueries := sqlc.New(dbpool)
	freightRepo := freight.NewPostgresRepository(freightQueries)
	freightService := freight.NewFreightService(freightRepo)
	freightCharges := freight.NewCharges(logger, dbpool, inventoryService, integrationHooks, rates, freightRepo)
	procurementService.OnReceipt(func(ctx context.Context, companyID, receiptID, userID int64) {
		freightCharges.Arrived(ctx, freight.Actor{UserID: userID, CompanyID: companyID}, receiptID)
	})
	if releaseProfile.Offers("GET /logistics/freight/{id}") {
		apHandler.ShowsFreight()
	}

	router := app.NewRouter(app.RouterParams{
		Logger:                 logger,
		Config:                 cfg,
		Templates:              templates,
		SessionManager:         sessionManager,
		CSRFManager:            csrfManager,
		AuthHandler:            authHandler,
		SingleSignOn:           singleSignOn,
		AccountingHandler:      accountingHandler,
		Modules:                companyModules,
		ARHandler:              arHandler,
		APHandler:              apHandler,
		RolesHandler:           rolesHandler,
		UsersHandler:           usersHandler,
		AccessHandler:          accessHandler,
		CloseHandler:           closeHandler,
		RatesHandler:           rateshttp.NewHandler(logger, dbpool, templates),
		RevaluationHandler:     revaluation.NewHandler(logger, revaluation.NewService(dbpool, rates, integrationHooks), templates, rbacMiddleware),
		EliminationHandler:     eliminationHandler,
		VarianceHandler:        varianceHandler,
		BoardPackHandler:       boardpackHandler,
		InventoryHandler:       inventoryHandler,
		ProcurementHandler:     procurementHandler,
		SalesHandler:           salesHandler,
		ShopOrders:             shopOrders,
		MasterDataHandler:      masterdataHandler,
		GettingStarted:         firstSteps,
		OpeningPages:           openings.NewPages(logger, openings.NewService(dbpool, journalService, inventoryService), templates, rbacMiddleware),
		ImportPages:            imports.NewPages(logger, imports.NewService(dbpool, hrEmployeeService, hrCompensationService, releaseProfile.Offers), templates, rbacMiddleware),
		Pool:                   dbpool,
		RBACMiddleware:         rbacMiddleware,
		ReportHandler:          reportHandler,
		ConsolHandler:          consolHandler,
		JobHandler:             jobHandler,
		AnalyticsHandler:       analyticsHandler,
		InsightsHandler:        insightsHandler,
		ReportPages:            reportPages,
		AuditHandler:           auditHandler,
		PermissionsHandler:     permissionsHandler,
		BankingHandler:         bankingHandler,
		ReversalsHandler:       reversalsHandler,
		CreditsHandler:         creditsHandler,
		ReceivedHandler:        receivedHandler,
		BankFeedsHandler:       bankFeedsHandler,
		ForecastingHandler:     forecastHandler,
		TreasuryHandler:        treasuryHandler,
		InventoryService:       inventoryService,
		LogisticsPages:         logistics.NewPages(logger, transport, rbacMiddleware, templates, csrfManager, releaseProfile.Offers),
		LoadHandler:            loadHandler,
		Parcels:                parcelPages,
		TransferHandler:        distribution.NewTransferHandler(logger, transfers, rbacMiddleware, templates, csrfManager),
		FreightService:         freightService,
		FreightPages:           freight.NewPages(logger, freightCharges, rbacMiddleware, templates, csrfManager, releaseProfile.Offers, apHandler.BillFreight),
		Metrics:                metrics,
		DashboardHandler:       dashboardHandler,
		SearchHandler:          search.NewHandler(logger, search.NewService(dbpool), rbacMiddleware),
		NotificationHandler:    notificationHandler,
		NoticeChoices:          noticeChoices,
		NotificationDispatcher: notificationDispatcher,
		ApprovalsHandler:       approvalsHandler,
		SignIn:                 signInChecker,
		HREmployeesHandler:     hrEmployeesHandler,
		HRLeaveHandler:         hrLeaveHandler,
		HRAttendanceHandler:    hrAttendanceHandler,
		HRScheduleHandler:      hrScheduleHandler,
		HROvertimeHandler:      hrOvertimeHandler,
		HRExpensesHandler:      hrExpensesHandler,
		HRProfileChangeHandler: hrProfileChangeHandler,
		HRChecklistsHandler:    hrChecklistsHandler,
		HRPerformanceHandler:   hrPerformanceHandler,
		HRReportsHandler:       hrReportsHandler,
		PayrollHandler:         payrollHandler,
		TaxHandler:             taxHandler,
		CRMHandler:             crmHandler,
		WMSHandler:             wmsHandler,
		APIHandler:             apiHandler,
		APIPages:               apihttp.NewPages(apiHandler, logger, templates, rbacMiddleware),
		PortalHandler:          portalHandler,
		POSHandler:             posHandler,
		ProjectsHandler:        projectsHandler,
		MRPHandler:             mrpHandler,
		DocumentsHandler:       documentsHandler,
		Attachments:            recordFiles,
		CMMSHandler:            cmmsHandler,
		QMSHandler:             qmsHandler,
		ConnectorsHandler:      connectorsHandler,
		ConnectorsAdminHandler: connectorsAdminHandler,
	})
	return router, release, nil
}

func runFXCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: odyssey fx fetch|status --date YYYY-MM-DD")
	}
	cfg, err := app.LoadConfig()
	if err != nil {
		return err
	}
	pool, err := db.New(ctx, cfg.PGDSN)
	if err != nil {
		return err
	}
	defer pool.Close()
	repo := fxservice.NewRepository(pool)
	provider := fxservice.NewExchangeRateAPI(fxservice.ProviderConfig{BaseURL: cfg.FXAPIBaseURL, APIKey: cfg.FXAPIKey, Timeout: cfg.FXFetchTimeout})
	service := &fxservice.Service{Provider: provider, Repo: repo, MaxRateAge: cfg.FXMaxRateAge}
	ops := fxservice.Operations{Service: service, Repository: repo}
	opts := fxcli.TransactionFXCommandOptions{}
	for i := 1; i < len(args); i++ {
		if args[i] == "--date" && i+1 < len(args) {
			opts.Date = args[i+1]
			i++
		} else if args[i] == "--force" {
			opts.Force = true
		} else {
			return fmt.Errorf("unknown fx option %q", args[i])
		}
	}
	switch args[0] {
	case "fetch":
		returnCode := fxcli.RunTransactionFXFetch(ctx, opsAdapter{ops}, opts)
		if returnCode != 0 {
			return fmt.Errorf("fx fetch failed")
		}
		return nil
	case "status":
		returnCode := fxcli.RunTransactionFXStatus(ctx, opsAdapter{ops}, opts)
		if returnCode != 0 {
			return fmt.Errorf("fx status failed")
		}
		return nil
	default:
		return fmt.Errorf("unknown fx command %q", args[0])
	}
}

type opsAdapter struct{ fxservice.Operations }

func (o opsAdapter) Status(ctx context.Context, date time.Time) ([]fxcli.FXRateStatus, error) {
	rows, err := o.Operations.Status(ctx, date)
	if err != nil {
		return nil, err
	}
	result := make([]fxcli.FXRateStatus, len(rows))
	for i, row := range rows {
		result[i] = fxcli.FXRateStatus{BaseCurrency: row.BaseCurrency, QuoteCurrency: row.QuoteCurrency, Source: row.Source, Status: row.Status, Rate: row.Rate, RateDate: row.RateDate}
	}
	return result, nil
}

// openDocumentStorage opens the documents storage. It must stay
// app.OpenDocumentStorage, the function cmd/worker uses too, so both
// processes share one blob directory.
var openDocumentStorage = app.OpenDocumentStorage
