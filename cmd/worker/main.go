package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/analytics"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/boardpack"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/awss3"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/dhl"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/midtrans"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/mockpay"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/oidc"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/openai"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/stripe"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/whatsapp"
	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	"github.com/odyssey-erp/odyssey-erp/internal/crm"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	fxservice "github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/hr/checklists"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/cache"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
	"github.com/odyssey-erp/odyssey-erp/internal/variance"
	"github.com/odyssey-erp/odyssey-erp/jobs"
	"github.com/odyssey-erp/odyssey-erp/report"
)

type notificationEmailQueue struct{ client *asynq.Client }

type payrollDeliveryQueue struct{ client *asynq.Client }

type fxJobFetcher struct{ service *fxservice.Service }

type webhookDispatcher struct{ handler *apihttp.Handler }

func (d webhookDispatcher) DispatchWebhookDeliveries(ctx context.Context) error {
	_, err := d.handler.DeliverDue(ctx, http.DefaultClient, 100)
	return err
}

func (f fxJobFetcher) FetchDailyRates(ctx context.Context, base string, date time.Time, force bool) error {
	return f.service.FetchDailyRatesForJob(ctx, base, date, force)
}

func (q payrollDeliveryQueue) EnqueuePayslip(ctx context.Context, line payroll.RunLine) error {
	task, err := jobs.NewPayrollPayslipTask(line.PayslipID)
	if err != nil {
		return err
	}
	_, err = q.client.EnqueueContext(ctx, task, asynq.Queue(jobs.QueueDefault), asynq.MaxRetry(5), asynq.Timeout(3*time.Minute), asynq.TaskID(fmt.Sprintf("payroll-payslip-%d", line.PayslipID)))
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

func (q notificationEmailQueue) EnqueueEmail(ctx context.Context, email notifications.Email) error {
	task, err := jobs.NewSendEmailTask(jobs.SendEmailPayload{To: email.To, Subject: email.Subject, Body: email.Body, CorrelationID: email.CorrelationID})
	if err != nil {
		return err
	}
	options := []asynq.Option{asynq.Queue(jobs.QueueDefault), asynq.MaxRetry(5)}
	if email.CorrelationID != "" {
		options = append(options, asynq.TaskID(email.CorrelationID))
	}
	_, err = q.client.EnqueueContext(ctx, task, options...)
	if errors.Is(err, asynq.ErrTaskIDConflict) {
		return nil
	}
	return err
}

const (
	// workerDefaultPoolMaxConns is the worker pool size when neither
	// PG_MAX_CONNS nor pool_max_conns in PG_DSN is set.
	workerDefaultPoolMaxConns int32 = 16
	// workerPoolConnsPerTask budgets one connection held by a task (for
	// example the AP processing lock) plus nested transactions.
	workerPoolConnsPerTask = 3
)

// workerPoolUndersized reports whether the pool is below
// workerPoolConnsPerTask connections per concurrent task.
func workerPoolUndersized(maxConns int32, concurrency int) bool {
	return int(maxConns) < workerPoolConnsPerTask*concurrency
}

// coreExcludedTaskTypes are task types with no v0.10-core producer: their
// routes are v0.11-finance only (bankfeeds, cashforecast, treasury), or no
// application code enqueues them at all (finance:automation_dispatch drains
// finance_automation_outbox, which only the v0.11 automation surfaces would
// fill; analytics:bi_export). They are neither registered nor scheduled under
// v0.10-core, so an injected task converges as "handler not found" and is
// archived after its retries.
var coreExcludedTaskTypes = map[string]struct{}{
	jobs.TypeBankFeedsSync:             {},
	jobs.TypeBankFeedsEvent:            {},
	jobs.TypeCashForecastRefresh:       {},
	jobs.TaskFinanceAutomationDispatch: {},
}

// taskTypeEnabledForProfile reports whether a task type is registered and
// scheduled under the release profile. Every profile except v0.10-core keeps
// the full set.
func taskTypeEnabledForProfile(profile app.ReleaseProfile, taskType string) bool {
	if profile != app.ReleaseProfileV010Core {
		return true
	}
	_, excluded := coreExcludedTaskTypes[taskType]
	return !excluded
}

// workerHandlersForProfile filters the full handler set down to the handlers
// registered for the release profile.
func workerHandlersForProfile(profile app.ReleaseProfile, all []jobs.TaskHandler) []jobs.TaskHandler {
	out := make([]jobs.TaskHandler, 0, len(all))
	for _, h := range all {
		if taskTypeEnabledForProfile(profile, h.Type) {
			out = append(out, h)
		}
	}
	return out
}

// workerCronForProfile drops periodic schedules whose task type is not
// registered under the release profile. A schedule without a handler would
// enqueue a task every period that can only fail with "handler not found".
func workerCronForProfile(profile app.ReleaseProfile, all []jobs.CronRegistration) []jobs.CronRegistration {
	out := make([]jobs.CronRegistration, 0, len(all))
	for _, c := range all {
		if c.Task != nil && !taskTypeEnabledForProfile(profile, c.Task.Type()) {
			continue
		}
		out = append(out, c)
	}
	return out
}

// registerBIExportForProfile reports whether analytics:bi_export is
// registered; it has no in-profile producer under v0.10-core.
func registerBIExportForProfile(profile app.ReleaseProfile) bool {
	return profile != app.ReleaseProfileV010Core
}

func main() {
	if app.InTestMode() {
		slog.Default().Info("test mode detected, skipping worker startup")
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
	profile, err := app.ParseReleaseProfile(cfg.ReleaseProfile)
	if err != nil {
		logger.Error("parse release profile", slog.Any("error", err))
		os.Exit(1)
	}
	logger.Info("worker release profile", slog.String("profile", string(profile)))
	mailClient := shared.NewMailClient(shared.MailConfig{Host: cfg.SMTPHost, Port: cfg.SMTPPort, From: cfg.SMTPFrom, Username: cfg.SMTPUsername, Password: cfg.SMTPPassword})

	pool, err := db.NewWithMaxConns(ctx, cfg.PGDSN, cfg.PGMaxConns, workerDefaultPoolMaxConns)
	if err != nil {
		logger.Error("connect database", slog.Any("error", err))
		os.Exit(1)
	}
	defer pool.Close()
	if maxConns := pool.Config().MaxConns; workerPoolUndersized(maxConns, jobs.WorkerConcurrency) {
		logger.Warn("worker database pool is smaller than 3 x task concurrency; set PG_MAX_CONNS",
			slog.Int("max_conns", int(maxConns)),
			slog.Int("concurrency", jobs.WorkerConcurrency),
			slog.Int("recommended_min", workerPoolConnsPerTask*jobs.WorkerConcurrency))
	}

	redisClient, err := cache.New(ctx, cfg.RedisAddr)
	if err != nil {
		logger.Error("connect redis", slog.Any("error", err))
		os.Exit(1)
	}
	defer func() {
		if err := redisClient.Close(); err != nil {
			logger.Warn("redis close", slog.Any("error", err))
		}
	}()
	if err := redisClient.Ping(ctx).Err(); err != nil {
		logger.Warn("redis ping", slog.Any("error", err))
	}
	redisOpts, err := cache.AsynqOptions(cfg.RedisAddr)
	if err != nil {
		logger.Error("parse redis configuration", slog.Any("error", err))
		os.Exit(1)
	}

	analyticsRepo := analytics.NewRepository(pool)
	analyticsCache := analytics.NewCache(redisClient, 10*time.Minute)
	analyticsService := analytics.NewService(analyticsRepo, analyticsCache)

	warmupJob := jobs.NewInsightsWarmupJob(analyticsService, pool, logger, nil)
	anomalyJob := jobs.NewAnomalyScanJob(pool, logger, nil)
	consolRepo := consol.NewRepository(pool)
	consolService := consol.NewService(consolRepo)
	consolidator := jobs.NewConsolidateRefreshJob(consolService, consolRepo, logger, nil)
	varianceRepo := variance.NewRepository(pool)
	varianceService := variance.NewService(varianceRepo)
	fixedAssetService := fixedassets.NewService(pool, journals.NewService(journals.NewRepository(pool), nil, nil))
	varianceJob := variance.NewSnapshotJob(varianceService, logger)

	boardpackRepo := boardpack.NewRepository(pool)
	boardpackService := boardpack.NewService(boardpackRepo)
	boardpackBuilder := boardpack.NewBuilder(boardpackRepo, varianceService, analyticsService)
	pdfClient := report.NewClient(cfg.GotenbergURL)
	payrollRepo := payroll.NewRepository(pool)
	payslipProcessor := payroll.NewPayslipProcessor(payrollRepo, pdfClient, mailClient)
	boardpackRenderer, err := boardpack.NewRenderer(pdfClient)
	if err != nil {
		logger.Error("init board pack renderer", slog.Any("error", err))
		os.Exit(1)
	}
	boardpackStorage, err := boardpack.NewStorage(ctx, boardpack.StorageConfig{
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
		logger.Error("init board pack storage", slog.Any("error", err))
		os.Exit(1)
	}
	boardpackJob := boardpack.NewJob(boardpack.JobConfig{
		Service:  boardpackService,
		Builder:  boardpackBuilder,
		Renderer: boardpackRenderer,
		Storage:  boardpackStorage,
		Logger:   logger,
	})

	warmupTask, err := jobs.NewInsightsWarmupTask("active")
	if err != nil {
		logger.Error("build warmup task", slog.Any("error", err))
		os.Exit(1)
	}
	anomalyTask, err := jobs.NewAnomalyScanTask(12, 2.5)
	if err != nil {
		logger.Error("build anomaly task", slog.Any("error", err))
		os.Exit(1)
	}
	consolidateTask, err := jobs.NewConsolidateRefreshTask("all", "active")
	if err != nil {
		logger.Error("build consolidate task", slog.Any("error", err))
		os.Exit(1)
	}

	asynqClient := asynq.NewClient(redisOpts)
	defer func() {
		if err := asynqClient.Close(); err != nil {
			logger.Warn("close asynq client", slog.Any("error", err))
		}
	}()
	notificationRepo := notifications.NewRepository(pool)
	notificationService := notifications.NewService(notificationRepo)
	notificationDispatcher := notifications.NewDispatcher(notificationService, notificationRepo, notificationEmailQueue{client: asynqClient}, nil)
	payrollOutbox := payroll.NewOutboxDispatcher(payrollRepo, payrollDeliveryQueue{client: asynqClient})
	taxService := tax.NewService(tax.NewRepository(pool), nil)
	crmService := crm.NewService(crm.NewRepository(pool), nil, nil, crm.NewNotificationAdapter(notificationDispatcher))
	cmmsService := cmms.NewService(cmms.NewRepository(pool))
	cmmsService.SetAuditLogger(shared.NewAuditLogger(pool))
	if cfg.CMMSSystemUserID <= 0 {
		logger.Warn("CMMS_SYSTEM_USER_ID is not set: the hourly CMMS PM schedule scan is disabled")
	}
	// Reminders need no employee lookups, so the employees dependency is nil.
	checklistService := checklists.NewService(pool, shared.NewAuditLogger(pool), nil, notificationDispatcher)
	fxRepo := fxservice.NewRepository(pool)
	fxProvider := fxservice.NewExchangeRateAPI(fxservice.ProviderConfig{BaseURL: cfg.FXAPIBaseURL, APIKey: cfg.FXAPIKey, Timeout: cfg.FXFetchTimeout})
	fxDailyService := &fxservice.Service{Provider: fxProvider, Repo: fxRepo, MaxRateAge: cfg.FXMaxRateAge}
	apiHandler := apihttp.NewHandler(pool, []byte(cfg.SessionSecret))
	boardpackJob.SetNotificationDispatcher(notificationDispatcher)

	qmsService := qms.NewService(qms.NewRepository(pool))

	docStorage, documentStorageDir, err := openDocumentStorage(ctx, cfg)
	if err != nil {
		if app.DocumentStorageRequired(cfg) {
			logger.Error("init documents storage", slog.String("dir", documentStorageDir), slog.Any("error", err))
			os.Exit(1)
		}
		logger.Warn("init documents storage", slog.String("dir", documentStorageDir), slog.Any("error", err))
	}
	documentsService := documents.NewService(documents.NewRepository(pool), docStorage)

	vault, err := shared.NewVault()
	if err != nil {
		logger.Error("init vault", slog.Any("error", err))
		os.Exit(1)
	}

	connectorsRegistry := connectors.NewRegistry()
	if cfg.ConnectorDevelopmentMode {
		connectorsRegistry.Register("mockpay", mockpay.NewAdapter(logger))
	}
	providerOptions := connectors.ProviderOptions{
		Vault:           vault,
		HTTPClient:      &http.Client{Timeout: 15 * time.Second},
		DevelopmentMode: cfg.ConnectorDevelopmentMode,
	}
	connectorsRegistry.Register("stripe", stripe.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("oidc", oidc.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("shopify", shopify.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("whatsapp", whatsapp.NewAdapter(logger, vault, providerOptions))
	connectorsRegistry.Register("openai", openai.NewAdapter(logger))
	connectorsRegistry.Register("dhl", dhl.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("awss3", awss3.NewAdapter(logger, vault, providerOptions))
	connectorsRegistry.Register("midtrans", midtrans.NewAdapter(logger, vault))
	connectorsRepo := connectors.NewRepository(pool)
	connectorsOutboxWorker := connectors.NewOutboxWorker(connectorsRepo, connectorsRegistry)
	connectorsService := connectors.NewService(connectorsRepo, vault, connectorsRegistry)

	outboxRepo := outbox.NewRepository(pool)
	outboxDispatcher := outbox.NewDispatcher(pool, outboxRepo, logger)
	cmms.RegisterOutboxHandlers(outboxDispatcher, cmmsService, logger)
	qms.RegisterOutboxHandlers(outboxDispatcher, qmsService, logger)

	arRepo := ar.NewRepository(pool)
	arService := ar.NewService(arRepo)
	ar.RegisterOutboxHandlers(outboxDispatcher, arService, logger)

	// Marketplace outbox routing
	salesCustRepo := customers.NewRepository(pool)
	salesQuoteRepo := quotations.NewRepository(pool)
	salesOrdersRepo := orders.NewRepository(pool)
	salesOrdersSvc := orders.NewService(salesOrdersRepo, salesCustRepo, salesQuoteRepo)
	marketplaceProc := orders.NewMarketplaceProcessor(logger, salesOrdersSvc, orders.NewMappingRepository(pool))
	orders.RegisterOutboxHandlers(outboxDispatcher, marketplaceProc)

	bankfeedsRepo := bankfeeds.NewPGRepository(pool)
	bankingRepo := banking.NewRepository(pool)
	// We don't have a poster in worker, but ImportStatement doesn't post to GL directly.
	bankingService := banking.NewService(bankingRepo, logger, nil)
	bankfeedsService := bankfeeds.NewService(bankfeedsRepo, bankingService, nil)
	bankFeedsProcessor := jobs.NewBankFeedsProcessor(bankfeedsService, logger)
	financeAutomationDispatcher := automation.NewDispatcher(
		automation.NewOutboxRepository(pool),
		fmt.Sprintf("finance-worker-%d", os.Getpid()),
		logger,
	)

	forecastRepo := forecasting.NewPGRepository(pool)
	forecastReaders := forecasting.NewDatabaseReaders(pool)
	forecastService := forecasting.NewServiceWithFXResolver(
		forecastRepo,
		forecastReaders,
		fxservice.Resolver{Repo: fxRepo, MaxAge: cfg.FXMaxRateAge},
		logger,
	)
	forecastProcessor := jobs.NewCashForecastProcessor(forecastService, logger)

	_, apOrchestrator := newWorkerAPStack(pool, taxService)

	worker, err := jobs.NewWorker(jobs.WorkerConfig{
		RedisOpts: redisOpts,
		Logger:    logger,
		Mailer:    mailClient,
		Handlers: workerHandlersForProfile(profile, []jobs.TaskHandler{
			{Type: jobs.TaskAnalyticsInsightsWarmup, Handler: warmupJob.Handle},
			{Type: jobs.TaskAnalyticsAnomalyScan, Handler: anomalyJob.Handle},
			{Type: jobs.TaskConsolidateRefresh, Handler: consolidator.Handle},
			{Type: jobs.TaskVarianceSnapshotProcess, Handler: varianceJob.Handle},
			{Type: jobs.TaskBoardPackGenerate, Handler: boardpackJob.Handle},
			{Type: jobs.TypeOverdueInvoicesScan, Handler: jobs.HandleOverdueInvoicesScanTask(logger, pool, asynqClient)},
			{Type: jobs.TypeReportScheduleScan, Handler: jobs.HandleReportScheduleScanTask(logger, pool, asynqClient)},
			{Type: jobs.TaskFixedAssetDepreciation, Handler: jobs.HandleFixedAssetDepreciation(fixedAssetService)},
			{Type: jobs.TaskPayrollPayslipEmail, Handler: jobs.HandlePayrollPayslipEmail(payslipProcessor)},
			{Type: jobs.TaskPayrollPayslipDispatch, Handler: jobs.HandlePayrollPayslipDispatch(payrollOutbox)},
			{Type: jobs.TaskTaxCaptureDispatch, Handler: jobs.HandleTaxCaptureDispatch(taxService)},
			{Type: jobs.TaskCRMReminderDispatch, Handler: jobs.HandleCRMReminderDispatch(crmService)},
			{Type: jobs.TaskWebhookDeliveryDispatch, Handler: jobs.HandleWebhookDeliveryDispatch(webhookDispatcher{handler: apiHandler})},
			{Type: jobs.TaskOutboxSweep, Handler: jobs.HandleOutboxSweep(outboxDispatcher)},
			{Type: jobs.TaskFinanceAutomationDispatch, Handler: jobs.HandleFinanceAutomationDispatch(financeAutomationDispatcher)},
			{Type: jobs.TypeBankFeedsSync, Handler: bankFeedsProcessor.ProcessSyncTask},
			{Type: jobs.TypeBankFeedsEvent, Handler: bankFeedsProcessor.ProcessEventTask},
			{Type: jobs.TypeCashForecastRefresh, Handler: forecastProcessor.ProcessRefreshTask},
			{Type: jobs.TypeCMMSPMGeneratorScan, Handler: jobs.HandleCMMSPMGeneratorScanTask(logger, func(ctx context.Context) error {
				if cfg.CMMSSystemUserID <= 0 {
					logger.Warn("cmms pm schedule scan disabled: CMMS_SYSTEM_USER_ID is not set")
					return nil
				}
				_, err := cmmsService.GenerateAllPMWorkOrders(ctx, cfg.CMMSSystemUserID)
				return err
			})},
			{Type: jobs.TaskDocumentOCR, Handler: jobs.HandleDocumentOCR(documentsService)},
			{Type: jobs.TaskDocumentDisposition, Handler: jobs.HandleDocumentDisposition(documentsService)},
			{Type: jobs.TaskConnectorOutboxSweep, Handler: jobs.HandleConnectorOutboxSweep(connectorsOutboxWorker)},
			{Type: jobs.TaskHRChecklistReminders, Handler: jobs.HandleHRChecklistReminders(checklistService)},
			{Type: jobs.TaskProcessAPInvoice, Handler: jobs.HandleProcessAPInvoice(apOrchestrator.ProcessInvoice, ap.ErrInvoiceNotFound, ap.ErrActorMismatch)},
			{Type: jobs.TaskHRApplyJobChanges, Handler: jobs.HandleHRApplyJobChanges(newHRJobChangeApplier(pool), mustLocation("Asia/Jakarta"))},
		}),
		RegisterBIExport: registerBIExportForProfile(profile),
		FXFetcher:        fxJobFetcher{service: fxDailyService},
		FXCompanies:      fxRepo,
		FXLocation:       mustLocation("Asia/Jakarta"),
		FXLogger:         logger,
		Analytics:        analyticsService,
		Connectors:       connectorsService,
		Cron: workerCronForProfile(profile, []jobs.CronRegistration{
			{Spec: "15 1 * * *", Task: warmupTask, Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "30 1 * * *", Task: anomalyTask, Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "0 2 * * *", Task: consolidateTask, Options: []asynq.Option{asynq.MaxRetry(3)}},
			// Run overdue invoice scan every day at 8:00 AM
			{Spec: "0 8 * * *", Task: asynq.NewTask(jobs.TypeOverdueInvoicesScan, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "5 * * * *", Task: asynq.NewTask(jobs.TypeReportScheduleScan, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "10 2 1 * *", Task: asynq.NewTask(jobs.TaskFixedAssetDepreciation, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskPayrollPayslipDispatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskTaxCaptureDispatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskCRMReminderDispatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskWebhookDeliveryDispatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskOutboxSweep, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskFinanceAutomationDispatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			// Run CMMS PM generator hourly
			{Spec: "0 * * * *", Task: asynq.NewTask(jobs.TypeCMMSPMGeneratorScan, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "5 0 * * *", Task: func() *asynq.Task { task, _ := jobs.NewFXDailyRatesTask(time.Time{}, false); return task }(), Options: []asynq.Option{asynq.MaxRetry(5)}},
			{Spec: "0 1 * * *", Task: asynq.NewTask(jobs.TaskDocumentDisposition, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskConnectorOutboxSweep, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			{Spec: "0 8 * * *", Task: asynq.NewTask(jobs.TaskHRChecklistReminders, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
			// Mirror job changes that have become effective since the last run
			{Spec: "10 17 * * *", Task: asynq.NewTask(jobs.TaskHRApplyJobChanges, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		}),
	})
	if err != nil {
		logger.Error("init worker", slog.Any("error", err))
		os.Exit(1)
	}

	if err := worker.Run(ctx); err != nil && err != context.Canceled {
		logger.Error("worker run", slog.Any("error", err))
		os.Exit(1)
	}
}

func mustLocation(name string) *time.Location {
	location, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return location
}

// openDocumentStorage opens the documents storage. It must stay
// app.OpenDocumentStorage, the function cmd/odyssey uses too, so both
// processes share one blob directory.
var openDocumentStorage = app.OpenDocumentStorage
