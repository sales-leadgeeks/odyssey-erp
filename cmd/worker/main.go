package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/odyssey-erp/odyssey-erp/internal/access"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/analytics"
	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	apihttp "github.com/odyssey-erp/odyssey-erp/internal/api"
	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/approvals"
	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/auth"
	"github.com/odyssey-erp/odyssey-erp/internal/boardpack"
	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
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
	"github.com/odyssey-erp/odyssey-erp/internal/crm"
	"github.com/odyssey-erp/odyssey-erp/internal/docmail"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/documents/recognition"
	"github.com/odyssey-erp/odyssey-erp/internal/duties"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/bankfeeds"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/banking"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/forecasting"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payout"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/treasury"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	fxservice "github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/hr/checklists"
	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/mrp"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/observability"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/payroll"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/cache"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement/sourcing"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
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

func cashForecastScheduleEnabled(profile string) bool {
	parsed, err := app.ParseReleaseProfile(profile)
	if err != nil {
		return false
	}
	return parsed == app.ReleaseProfileV011Finance || parsed == app.ReleaseProfileFull
}

// apWorkerServiceConfigurator is the narrow setter surface required to make
// worker-triggered AP posting safe. Keeping the composition seam explicit
// makes it impossible to accidentally run the background matcher with a
// service that can mutate AP state but has no accounting/tax/FX boundaries.
type apWorkerServiceConfigurator interface {
	SetIntegrationHandler(procurement.IntegrationHandler)
	SetTaxService(ap.TaxServicePort)
	SetFXResolver(ap.FXRateResolver)
}

func configureAPWorkerService(service apWorkerServiceConfigurator, accounting procurement.IntegrationHandler, taxService ap.TaxServicePort, fxResolver ap.FXRateResolver) error {
	if service == nil {
		return errors.New("worker: AP service is not configured")
	}
	if accounting == nil {
		return errors.New("worker: AP accounting integration is not configured")
	}
	if taxService == nil {
		return errors.New("worker: AP tax service is not configured")
	}
	if fxResolver == nil {
		return errors.New("worker: AP FX resolver is not configured")
	}
	service.SetIntegrationHandler(accounting)
	service.SetTaxService(taxService)
	service.SetFXResolver(fxResolver)
	return nil
}

type paymentAlertSink struct {
	pool       *pgxpool.Pool
	dispatcher interface {
		Dispatch(context.Context, notifications.Message) error
	}
	logger *slog.Logger
}

func startWorkerMetricsServer(addr string, logger *slog.Logger) (func(context.Context) error, error) {
	if addr == "" {
		return func(context.Context) error { return nil }, nil
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen for worker metrics on %s: %w", addr, err)
	}
	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.Handler())
	server := &http.Server{
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && logger != nil {
			logger.Error("worker metrics server stopped", slog.Any("error", err))
		}
	}()
	return server.Shutdown, nil
}

func (s *paymentAlertSink) recipients(ctx context.Context, companyID int64, permission string) ([]int64, error) {
	if s == nil || s.pool == nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT u.id AS user_id
		FROM rbac_user_role_assignments a
		JOIN users u ON u.id = a.user_id AND u.is_active
		JOIN role_permissions rp ON rp.role_id = a.role_id
		JOIN permissions p ON p.id = rp.permission_id
		-- Those who can deal with it on the page that the notice leads
		-- to, in the company whose matter it is. An administrator of
		-- another company learns nothing of it.
		WHERE
			p.name = $2
			AND a.company_id = $1
			AND a.branch_id IS NULL
			AND a.valid_from <= NOW()
			AND (a.valid_to IS NULL OR a.valid_to > NOW())
		ORDER BY user_id`, companyID, permission)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *paymentAlertSink) AlertUnmatchedPayment(ctx context.Context, issue connectors.PaymentReconciliationIssue) error {
	if s == nil || s.dispatcher == nil {
		return nil
	}
	recipients, err := s.recipients(ctx, issue.CompanyID, "finance.ar.payment")
	if err != nil {
		return err
	}
	if len(recipients) == 0 {
		if s.logger != nil {
			s.logger.Warn("payment reconciliation issue has no administrator recipient", slog.Int64("company_id", issue.CompanyID), slog.String("provider_reference", issue.ProviderReference))
		}
		return nil
	}
	var failures []error
	for _, recipientID := range recipients {
		err := s.dispatcher.Dispatch(ctx, notifications.Message{
			RecipientID: recipientID,
			DedupeKey:   paymentIssueKey(issue),
			Type:        notifications.TypePaymentReconciliationUnmatched,
			Title:       "Pembayaran online perlu ditindaklanjuti / An online payment needs attention",
			Body:        notifications.Plain(fmt.Sprintf("Provider %s reported %q for payment %s; local status is %q. %s", issue.Provider, issue.ObservedStatus, issue.ProviderReference, issue.ExpectedStatus, issue.Details)),
			URL:         shared.InCompany("/finance/ar/online-payments", issue.CompanyID),
		})
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// tell sends a notice to those who can change connections.
func (s *paymentAlertSink) tell(ctx context.Context, companyID int64, msg notifications.Message) error {
	if s == nil || s.dispatcher == nil {
		return nil
	}
	recipients, err := s.recipients(ctx, companyID, "org.edit")
	if err != nil {
		return err
	}
	if len(recipients) == 0 && s.logger != nil {
		s.logger.Warn("nobody can be told", slog.Int64("company_id", companyID), slog.String("about", msg.DedupeKey))
	}
	var failures []error
	for _, msg.RecipientID = range recipients {
		failures = append(failures, s.dispatcher.Dispatch(ctx, msg))
	}
	return errors.Join(failures...)
}

func (s *paymentAlertSink) AlertConnectorDeadLetter(ctx context.Context, first connectors.ConnectorDeadLetter, others int) error {
	more := ""
	if others > 0 {
		more = fmt.Sprintf(" (+%d)", others)
	}
	return s.tell(ctx, first.CompanyID, notifications.Message{
		DedupeKey: fmt.Sprintf("connector-dead-letter:%d:%d", first.ID, first.DeadLetteredAt.Unix()),
		Type:      notifications.TypeConnectorDeadLetter,
		Title:     "Perintah ke penyedia berhenti / A command to a provider has stopped",
		Body:      notifications.Plain(fmt.Sprintf("%s: %s (%s)%s: %s", first.Provider, first.CommandType, first.CorrelationID, more, first.ErrorMessage)),
		URL:       fmt.Sprintf("/settings/integrations/%d", first.ConnectionID),
	})
}

// ConnectionFails implements connectors.OperatorAlerts.
func (s *paymentAlertSink) ConnectionFails(ctx context.Context, conn connectors.Connection, since time.Time, problem string) error {
	return s.tell(ctx, conn.CompanyID, notifications.Message{
		DedupeKey: fmt.Sprintf("connection-fails:%d:%d", conn.ID, since.Unix()),
		Type:      notifications.TypeConnectionFails,
		Title:     "Sebuah integrasi tidak bekerja / An integration does not work",
		Body:      notifications.Plain(fmt.Sprintf("%s: %s", conn.Name, problem)),
		URL:       fmt.Sprintf("/settings/integrations/%d", conn.ID),
	})
}

// EventsParked implements connectors.OperatorAlerts.
func (s *paymentAlertSink) EventsParked(ctx context.Context, companyID int64, events []int64, eventType string) error {
	return s.tell(ctx, companyID, notifications.Message{
		DedupeKey: fmt.Sprintf("events-parked:%d:%d", companyID, events[len(events)-1]),
		Type:      notifications.TypeEventsParked,
		Title:     "Berita antar modul berhenti / News between modules has stopped",
		Body:      notifications.Plain(fmt.Sprintf("%s (%d)", eventType, len(events))),
		URL:       shared.InCompany("/settings/integrations", companyID),
	})
}

func (d webhookDispatcher) DispatchWebhookDeliveries(ctx context.Context) error {
	_, err := d.handler.DeliverDue(ctx, apihttp.WebhookClient(), 10000)
	return err
}

func (f fxJobFetcher) FetchDailyRates(ctx context.Context, base string, date time.Time, force bool) error {
	return f.service.FetchDailyRatesForJob(ctx, base, date, force)
}

func (q payrollDeliveryQueue) EnqueuePayslip(ctx context.Context, line payroll.RunLine) error {
	return jobs.EnqueuePayslip(ctx, q.client, line.CompanyID, line.PayslipID)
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
// fill). They are neither registered nor scheduled under
// v0.10-core, so an injected task converges as "handler not found" and is
// archived after its retries. The v0.11 finance-prep scans, payment
// reconciliation, connector dead-letter audit and payment recovery are not
// part of the certified v0.10-core worker surface either.
var coreExcludedTaskTypes = map[string]struct{}{
	jobs.TypeBankFeedsSync:             {},
	jobs.TypeBankFeedsEvent:            {},
	jobs.TypeCashForecastRefresh:       {},
	jobs.TaskFinanceAutomationDispatch: {},
	jobs.TypeBankFeedsSyncScan:         {},
	jobs.TypeCashForecastRefreshScan:   {},
	jobs.TaskPaymentReconciliation:     {},
	jobs.TaskConnectorDeadLetterAudit:  {},
	jobs.TaskFinancePaymentRecovery:    {},
	jobs.TaskPaymentResults:            {},
	jobs.TaskMarketplace:               {},
	jobs.TaskMessages:                  {},
	jobs.TaskParcels:                   {},
	jobs.TaskNoticesSoon:               {}, // there is no page on which people choose what they get
	jobs.TaskNoticesDaily:              {},
	jobs.TaskSupplierWatch:             {},
	jobs.TaskReportsDue:                {},
	jobs.TaskReportRun:                 {},
	jobs.TaskDocumentTextSweep:         {},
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
	// Worker-originated writes (AR online payments) record this user; refuse
	// to start without it instead of parking every such event.
	if cfg.WorkerSystemUserID <= 0 {
		slog.Default().Error("worker system user", slog.Any("error", app.ErrSystemUserNotConfigured))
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

	textsAtOnce := 0
	if profile.Offers("GET /documents/library/{id}/versions/{versionID}/ocr") {
		textsAtOnce = cfg.DocumentTextAtOnce // each keeps a connection for as long as it reads
	}
	concurrency := jobs.WorkerConcurrency + textsAtOnce
	pool, err := db.NewWithMaxConns(ctx, cfg.PGDSN, cfg.PGMaxConns, workerDefaultPoolMaxConns+int32(workerPoolConnsPerTask*textsAtOnce)) // #nosec G115 -- checked with the configuration
	if err != nil {
		logger.Error("connect database", slog.Any("error", err))
		os.Exit(1)
	}
	defer pool.Close()
	if err := app.NewSystemUserChecker(pool).Check(ctx, cfg.WorkerSystemUserID); err != nil {
		logger.Error("worker system user", slog.Int64("worker_system_user_id", cfg.WorkerSystemUserID), slog.Any("error", err))
		pool.Close()
		os.Exit(1)
	}
	if maxConns := pool.Config().MaxConns; workerPoolUndersized(maxConns, concurrency) {
		logger.Warn("worker database pool is smaller than 3 x task concurrency; set PG_MAX_CONNS",
			slog.Int("max_conns", int(maxConns)),
			slog.Int("concurrency", concurrency),
			slog.Int("recommended_min", workerPoolConnsPerTask*concurrency))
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
	payslipProcessor := payroll.NewPayslipProcessor(payrollRepo, pdfClient, mailClient, letterhead.NewReader(pool))
	documentRenderer, err := docmail.NewRenderer(pdfClient, letterhead.NewReader(pool))
	if err != nil {
		logger.Error("init document email", slog.Any("error", err))
		os.Exit(1)
	}
	salesOrderEmail, err := newSalesOrderEmailConfig(pool, pdfClient, mailClient)
	if err != nil {
		logger.Error("init sales order PDF renderer", slog.Any("error", err))
		os.Exit(1)
	}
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
	notificationDispatcher := notifications.NewDispatcher(notificationService, notificationRepo, notificationEmailQueue{client: asynqClient}, nil).LinkTo(cfg.AppBaseURL)
	payrollOutbox := payroll.NewOutboxDispatcher(payrollRepo, payrollDeliveryQueue{client: asynqClient})
	taxService := tax.NewService(tax.NewRepository(pool), nil)
	crmService := crm.NewService(crm.NewRepository(pool), nil, nil, crm.NewNotificationAdapter(notificationDispatcher))
	cmmsService := cmms.NewService(cmms.NewRepository(pool))
	pmScanUser := pmScanUserID(profile, cfg)
	if pmScanUser <= 0 {
		logger.Warn("CMMS_SYSTEM_USER_ID is not set: the hourly CMMS PM schedule scan is disabled")
	}
	// Reminders need no employee lookups, so the employees dependency is nil.
	checklistService := checklists.NewService(pool, shared.NewAuditLogger(pool), nil, notificationDispatcher)
	fxRepo := fxservice.NewRepository(pool)
	fxResolver := fxservice.Resolver{Repo: fxRepo, MaxAge: cfg.FXMaxRateAge}
	fxProvider := fxservice.NewExchangeRateAPI(fxservice.ProviderConfig{BaseURL: cfg.FXAPIBaseURL, APIKey: cfg.FXAPIKey, Timeout: cfg.FXFetchTimeout})
	fxDailyService := &fxservice.Service{Provider: fxProvider, Repo: fxRepo, MaxRateAge: cfg.FXMaxRateAge}
	boardpackJob.SetNotificationDispatcher(notificationDispatcher)

	qmsService := qms.NewService(qms.NewRepository(pool))
	wireWorkerAudit(pool, cmmsService, qmsService)

	docStorage, documentStorageDir, err := openDocumentStorage(ctx, cfg)
	if err != nil {
		if app.DocumentStorageRequired(cfg) {
			logger.Error("init documents storage", slog.String("dir", documentStorageDir), slog.Any("error", err))
			os.Exit(1)
		}
		logger.Warn("init documents storage", slog.String("dir", documentStorageDir), slog.Any("error", err))
	}
	documentsService := documents.NewService(documents.NewRepository(pool), docStorage).KeepRetention(cfg.WorkerSystemUserID, profile != app.ReleaseProfileV010Core)

	reader := recognition.New(ctx, recognition.Options{Languages: cfg.DocumentTextLanguages, Timeout: cfg.DocumentTextTimeout, MaxPages: cfg.DocumentTextMaxPages, MaxBytes: cfg.DocumentTextMaxMB << 20, MemoryMB: cfg.DocumentTextMemoryMB, AtOnce: cfg.DocumentTextAtOnce})
	if textsAtOnce > 0 {
		documentsService.ReadTexts(jobs.DocumentTextQueue(asynqClient))
		if cfg.DocumentText {
			documentsService.WithOCRExtractor(reader)
			if err := recognition.HideProcess(); err != nil {
				logger.Error("hide the worker from the programs that read files", slog.Any("error", err))
				os.Exit(1)
			}
			if missing := reader.Missing(); len(missing) > 0 {
				logger.Warn("not every document can be read: programs are not installed", slog.Any("missing", missing))
			}
		}
	}

	vault, err := shared.NewVault()
	if err != nil {
		logger.Error("init vault", slog.Any("error", err))
		os.Exit(1)
	}
	apiHandler := apihttp.NewHandler(pool, vault, []byte(cfg.SessionSecret))

	connectorsRegistry := connectors.NewRegistry()
	if cfg.ConnectorDevelopmentMode {
		connectorsRegistry.Register("mockpay", mockpay.NewAdapter(logger))
	}
	providerOptions := connectors.ProviderOptions{
		Vault:           vault,
		HTTPClient:      connectors.HTTPClient(cfg.ConnectorDevelopmentMode),
		DevelopmentMode: cfg.ConnectorDevelopmentMode,
	}
	connectorsRegistry.Register("stripe", stripe.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("oidc", oidc.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("shopify", shopify.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("whatsapp", whatsapp.NewAdapter(logger, vault, providerOptions))
	connectorsRegistry.Register("dhl", dhl.NewAdapter(logger, providerOptions))
	connectorsRegistry.Register("awss3", awss3.NewAdapter(logger, vault, providerOptions))
	connectorsRegistry.Register("midtrans", midtrans.NewAdapter(logger, vault, providerOptions))
	connectorsRegistry.Register(snapbank.Provider, snapbank.Connector{Adapter: snapbank.NewAdapter(snapbank.Options{ProviderOptions: providerOptions})})
	connectorsRepo := connectors.NewRepository(pool)
	financeAutomationSettings := automation.NewRepository(pool)
	connectorsOutboxWorker := connectors.NewOutboxWorker(connectorsRepo, connectorsRegistry, connectors.WithOutboxWorkerLogger(logger), connectors.WithOutboxWorkerVault(vault), messageCheck(profile, pool, cfg.AppBaseURL))
	connectorsService := connectors.NewService(connectorsRepo, vault, connectorsRegistry)
	recoveryMetrics := observability.NewPaymentRecoveryMetrics(nil)
	operatorAlerts := &paymentAlertSink{pool: pool, dispatcher: notificationDispatcher, logger: logger}
	paymentReconciliation := connectors.NewPaymentReconciliationService(
		connectorsRepo,
		connectorsRegistry,
		logger,
		recoveryMetrics,
		operatorAlerts,
	)
	connectionCaretaker := connectors.NewCaretaker(connectors.NewOperations(pool, connectorsService, logger), paymentReconciliation, operatorAlerts)
	signInRules := auth.NewSingleSignOn(pool, nil, nil, "", false).Rules()
	connectionCaretaker.Also(func(ctx context.Context) error { return signInRules.Watch(ctx, notificationDispatcher) })
	outboxRepo := outbox.NewRepository(pool)
	outboxDispatcher := outbox.NewDispatcher(pool, outboxRepo, logger)
	cmms.RegisterOutboxHandlers(outboxDispatcher, cmmsService, logger)
	qms.RegisterOutboxHandlers(outboxDispatcher, qmsService, cfg.WorkerSystemUserID, logger)

	arService := newWorkerARService(pool, taxService, fxResolver)
	ar.RegisterOutboxHandlers(outboxDispatcher, arService, cfg.WorkerSystemUserID, newOnlineBooks(pool, taxService, connectorsRepo, cfg.WorkerSystemUserID), logger)

	outboxDispatcher.Register(auth.LoggedOutEvent, auth.EndAtProvider(pool))
	// Nobody has to do anything about these: the ledger has the disposal already, and an earlier release did not know what became of a message.
	outboxDispatcher.Ignore("fixed_assets.asset.disposed", "messaging.unknown")
	messagesTask, messagesSchedule := wireMessages(outboxDispatcher, profile, pool, notificationDispatcher, connectorsService, notificationEmailQueue{client: asynqClient}, cfg.AppBaseURL, logger)
	wireMarketplace(outboxDispatcher, profile, pool, connectorsService, logger)
	parcelsWorker := wireParcels(outboxDispatcher, profile, pool, connectorsService, cfg.WorkerSystemUserID, logger)

	bankfeedsRepo := bankfeeds.NewPGRepository(pool)
	bankFeedScheduleStore := newBankFeedScheduleStore(pool)
	// Without a ledger and rates the service only imports statements. Their rows wait
	// until somebody posts, matches or reconciles them on the page.
	bankingService := banking.NewService(pool, logger, nil, nil)
	bankfeedsService := bankfeeds.NewServiceWithProviderRouter(bankfeedsRepo, bankingService, snapbank.Ports(pool, connectorsRepo, providerOptions))
	bankFeedsProcessor := jobs.NewBankFeedsProcessor(bankfeedsService, logger)
	financeAutomationOutbox := automation.NewOutboxRepository(pool)
	financeAutomationDispatcher := automation.NewDispatcher(
		financeAutomationOutbox,
		fmt.Sprintf("finance-worker-%d", os.Getpid()),
		logger,
	)
	financePaymentEnabled := cfg.PaysThroughProviders()
	var paymentResults *payments.Watcher
	if financePaymentEnabled {
		desk := payout.New(pool, connectorsRepo, treasury.NewPGRepository(pool), payout.Options{Providers: providerOptions, RealMoney: cfg.IsProduction()}, logger)
		connectorsRegistry.Register(midtransiris.Provider, midtransiris.Connector{Adapter: desk.Provider})
		if paymentResults, err = desk.Work(financeAutomationDispatcher); err != nil {
			logger.Error("register payment execution handlers", slog.Any("error", err))
			os.Exit(1)
		}
	}
	var financePaymentRecovery *payments.PaymentRecoveryScanner
	if financePaymentEnabled {
		// The recovery projection reads only finance payment tables and never
		// retries or replays a provider command.
		financePaymentRecovery = payments.NewPaymentRecoveryScanner(
			payments.NewPaymentRecoveryRepository(pool),
			notificationDispatcher,
			recoveryMetrics,
		)
	}

	forecastService := forecasting.NewService(forecasting.NewPGRepository(pool), forecasting.NewBooks(pool), fxResolver, logger)
	forecastService.WarnWith(forecasting.Notices(pool, notificationDispatcher))
	forecastProcessor := jobs.NewCashForecastProcessor(forecastService, logger, financeAutomationSettings)
	forecastScheduleStore := newCashForecastScheduleStore(pool)

	_, apOrchestrator, err := newWorkerAPStack(pool, taxService, fxResolver)
	if err != nil {
		logger.Error("configure AP worker service", slog.Any("error", err))
		os.Exit(1)
	}

	approvalRepo := approvals.NewRepository(pool)
	approvalRepo.SetAccess(cfg.GlobalRoleNames(), app.ScopesPermissions(cfg.ReleaseProfile))
	reportSender := newReportSender(pool, cfg, notificationDispatcher, notificationService, mailClient, connectorsService, logger)
	handlers := []jobs.TaskHandler{
		{Type: jobs.TaskAnalyticsInsightsWarmup, Handler: warmupJob.Handle},
		{Type: jobs.TaskAnalyticsAnomalyScan, Handler: anomalyJob.Handle},
		{Type: jobs.TaskConsolidateRefresh, Handler: consolidator.Handle},
		{Type: jobs.TaskVarianceSnapshotProcess, Handler: varianceJob.Handle},
		{Type: jobs.TaskBoardPackGenerate, Handler: boardpackJob.Handle},
		{Type: jobs.TypeOverdueInvoicesScan, Handler: jobs.HandleOverdueInvoicesScanTask(logger, pool, asynqClient)},
		{Type: jobs.TypeReportScheduleScan, Handler: jobs.HandleReportScheduleScanTask(logger, pool, asynqClient, cfg.AppBaseURL)},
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
			if pmScanUser <= 0 {
				logger.Warn("cmms pm schedule scan disabled: CMMS_SYSTEM_USER_ID is not set")
				return nil
			}
			_, err := cmmsService.GenerateAllPMWorkOrders(ctx, pmScanUser)
			return err
		})},
		{Type: jobs.TaskDocumentOCR, Handler: jobs.HandleDocumentOCR(documentsService)},
		{Type: jobs.TaskDocumentTextSweep, Handler: jobs.HandleDocumentTextSweep(documentsService, cfg.DocumentTextTimeout, reader.Tidy)},
		{Type: jobs.TaskDocumentDisposition, Handler: jobs.HandleDocumentDisposition(documentsService)},
		{Type: jobs.TaskConnectorOutboxSweep, Handler: jobs.HandleConnectorOutboxSweep(connectorsOutboxWorker)},
		{Type: jobs.TaskPaymentReconciliation, Handler: jobs.HandlePaymentReconciliation(paymentReconciliation)},
		{Type: jobs.TaskConnectorDeadLetterAudit, Handler: jobs.HandleConnectorDeadLetterAudit(connectionCaretaker)},
		{Type: jobs.TaskHRChecklistReminders, Handler: jobs.HandleHRChecklistReminders(checklistService)},
		{Type: jobs.TaskRoleSync, Handler: jobs.HandleRoleSync(access.NewService(pool, cfg.GlobalRoleNames(), app.ScopesPermissions(cfg.ReleaseProfile)).SyncRoles)},
		{Type: jobs.TaskApprovalReminders, Handler: jobs.HandleApprovalReminders(logger, approvals.NewService(approvalRepo, approvals.NewNotificationAdapter(notificationDispatcher)))},
		{Type: jobs.TaskProcessAPInvoice, Handler: jobs.HandleProcessAPInvoice(apOrchestrator.ProcessInvoice, ap.ErrInvoiceNotFound, ap.ErrActorMismatch)},
		{Type: jobs.TaskOldRows, Handler: jobs.HandleOldRows(logger, pool)},
		{Type: jobs.TaskLedgerIntegrity, Handler: jobs.HandleLedgerIntegrity(logger, pool, notificationDispatcher)},
		{Type: jobs.TaskSupplierWatch, Handler: jobs.HandleSupplierWatch(func(ctx context.Context, today time.Time) error {
			return sourcing.NewService(pool, fxResolver).Watch(ctx, logger, notificationDispatcher, cfg.WorkerSystemUserID, today)
		})},
		{Type: jobs.TaskHRApplyJobChanges, Handler: jobs.HandleHRApplyJobChanges(newHRJobChangeApplier(pool), mustLocation("Asia/Jakarta"))},
		{Type: jobs.TaskReportsDue, Handler: jobs.HandleReportsDue(reportSender, asynqClient)},
		{Type: jobs.TaskReportRun, Handler: jobs.HandleReportRun(logger, reportSender)},
	}
	if cashForecastScheduleEnabled(cfg.ReleaseProfile) {
		handlers = append(handlers, jobs.TaskHandler{
			Type: jobs.TypeBankFeedsSyncScan,
			Handler: jobs.HandleBankFeedsSyncScanTask(bankFeedScheduleStore,
				func(ctx context.Context, companyID, connectionID int64) error {
					_, err := jobs.EnqueueBankFeedsSync(ctx, asynqClient, companyID, connectionID)
					return err
				}),
		})
		handlers = append(handlers, jobs.TaskHandler{
			Type: jobs.TypeCashForecastRefreshScan,
			Handler: jobs.HandleCashForecastRefreshScanTask(forecastScheduleStore,
				func(ctx context.Context, companyID, scenarioID int64) error {
					_, err := jobs.EnqueueCashForecastRefresh(ctx, asynqClient, companyID, scenarioID)
					return err
				}),
		})
	}
	cron := []jobs.CronRegistration{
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
		{Spec: "*/10 * * * *", Task: asynq.NewTask(jobs.TaskDocumentTextSweep, nil), Options: []asynq.Option{asynq.MaxRetry(0)}},
		{Spec: "0 18 * * *", Task: asynq.NewTask(jobs.TaskDocumentDisposition, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskConnectorOutboxSweep, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskPaymentReconciliation, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskConnectorDeadLetterAudit, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		// In the night of Jakarta.
		{Spec: "30 19 * * *", Task: asynq.NewTask(jobs.TaskLedgerIntegrity, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "50 19 * * *", Task: asynq.NewTask(jobs.TaskOldRows, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		// Before the approvals, which ask who holds a role.
		{Spec: "*/15 * * * *", Task: asynq.NewTask(jobs.TaskRoleSync, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "20 * * * *", Task: asynq.NewTask(jobs.TaskApprovalReminders, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "0 8 * * *", Task: asynq.NewTask(jobs.TaskHRChecklistReminders, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		// After midnight in Jakarta, when contracts have ended.
		{Spec: "20 17 * * *", Task: asynq.NewTask(jobs.TaskSupplierWatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		// Mirror job changes that have become effective since the last run
		{Spec: "10 17 * * *", Task: asynq.NewTask(jobs.TaskHRApplyJobChanges, nil), Options: []asynq.Option{asynq.MaxRetry(3)}},
		{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskReportsDue, nil), Options: []asynq.Option{asynq.MaxRetry(0)}}, // it comes round again soon enough
	}
	if cashForecastScheduleEnabled(cfg.ReleaseProfile) {
		// Scan every 15 minutes. The SQL projection applies each company's
		// configured interval, connection status, consent expiry, and recovery
		// eligibility before a scoped sync task is enqueued.
		cron = append(cron, jobs.CronRegistration{
			Spec:    "*/15 * * * *",
			Task:    jobs.NewBankFeedsSyncScanTask(),
			Options: []asynq.Option{asynq.MaxRetry(3)},
		})
		// Refresh each enabled company's owned scenarios nightly. The scan itself
		// is profile-gated; individual refreshes remain feature-flag and scope
		// checked by the handler before any work is enqueued.
		cron = append(cron, jobs.CronRegistration{
			Spec:    "25 0 * * *", // after the rates of the day, before work begins in Jakarta
			Task:    jobs.NewCashForecastRefreshScanTask(),
			Options: []asynq.Option{asynq.MaxRetry(3)},
		})
	}
	if profile != app.ReleaseProfileV010Core { // where neither lots, the comparison nor sensors have a page
		handlers = append(handlers, jobs.TaskHandler{Type: jobs.TaskCMMSOldReadings, Handler: jobs.HandleCMMSOldReadings(logger, cmmsService.RemoveOldReadings)})
		cron = append(cron, jobs.CronRegistration{Spec: "10 19 * * *", Task: asynq.NewTask(jobs.TaskCMMSOldReadings, nil), Options: []asynq.Option{asynq.MaxRetry(3)}}) // in the night of Jakarta
		handlers = append(handlers, jobs.TaskHandler{Type: jobs.TaskStockWatch, Handler: jobs.HandleStockWatch(logger, pool, notificationDispatcher)})
		cron = append(cron, jobs.CronRegistration{Spec: "40 23 * * *", Task: asynq.NewTask(jobs.TaskStockWatch, nil), Options: []asynq.Option{asynq.MaxRetry(3)}}) // before work begins in Jakarta
	}
	if profile != app.ReleaseProfileV010Core { // where nobody decides about production, and planning has no timetable
		handlers = append(handlers, jobs.TaskHandler{Type: jobs.TaskProductionDecisions, Handler: jobs.HandleProductionDecisions(logger, mrp.NewDecisionService(pool, nil), mrp.NewPlanningRunService(pool), cfg.WorkerSystemUserID)})
		cron = append(cron, jobs.CronRegistration{Spec: "50 18 * * *", Task: asynq.NewTask(jobs.TaskProductionDecisions, nil), Options: []asynq.Option{asynq.MaxRetry(3)}})
		handlers = append(handlers, jobs.TaskHandler{Type: jobs.TaskProductionPlanning, Handler: jobs.HandleProductionPlanning(logger, mrp.NewPlanningRunService(pool), cfg.WorkerSystemUserID)})
		cron = append(cron, jobs.CronRegistration{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskProductionPlanning, nil), Options: []asynq.Option{asynq.MaxRetry(0)}}) // it comes round again soon enough
	}
	teller := duties.NewTeller(pool, notificationDispatcher, profile.Offers)
	handlers = append(handlers, jobs.TaskHandler{Type: jobs.TaskNoticesSoon, Handler: jobs.HandleNoticesSoon(logger, teller)}, jobs.TaskHandler{Type: jobs.TaskNoticesDaily, Handler: jobs.HandleNoticesDaily(logger, teller)})
	cron = append(cron, jobs.CronRegistration{Spec: "2-59/5 * * * *", Task: asynq.NewTask(jobs.TaskNoticesSoon, nil), Options: []asynq.Option{asynq.MaxRetry(0)}}, // it comes round again soon enough
		jobs.CronRegistration{Spec: "50 23,0-4 * * *", Task: asynq.NewTask(jobs.TaskNoticesDaily, nil), Options: []asynq.Option{asynq.MaxRetry(3)}}) // at 6:50 in Jakarta, and every hour until noon for a worker that was away
	if paymentResults != nil {
		handlers = append(handlers, jobs.TaskHandler{Type: jobs.TaskPaymentResults, Handler: jobs.HandlePaymentResults(paymentResults.Look)})
		cron = append(cron, jobs.CronRegistration{Spec: "*/5 * * * *", Task: asynq.NewTask(jobs.TaskPaymentResults, nil), Options: []asynq.Option{asynq.MaxRetry(3)}})
	}
	if profile == app.ReleaseProfileFull { // which has the pages for it
		handler, schedule := marketplaceTask(pool, connectorsService, cfg.WorkerSystemUserID, notificationDispatcher, logger)
		handlers, cron = append(handlers, handler), append(cron, schedule)
	}
	if messagesTask != nil {
		handlers, cron = append(handlers, *messagesTask), append(cron, messagesSchedule)
	}
	if parcelsWorker != nil {
		handler, schedule := parcelsTask(parcelsWorker)
		handlers, cron = append(handlers, handler), append(cron, schedule)
	}
	if financePaymentRecovery != nil {
		handlers = append(handlers, jobs.TaskHandler{
			Type:    jobs.TaskFinancePaymentRecovery,
			Handler: jobs.HandleFinancePaymentRecoveryScan(financePaymentRecovery),
		})
		cron = append(cron, jobs.CronRegistration{
			Spec:    "*/5 * * * *",
			Task:    jobs.NewFinancePaymentRecoveryTask(),
			Options: []asynq.Option{asynq.MaxRetry(3)},
		})
	}

	worker, err := jobs.NewWorker(jobs.WorkerConfig{
		RedisOpts:       redisOpts,
		Logger:          logger,
		Mailer:          mailClient,
		Handlers:        workerHandlersForProfile(profile, handlers),
		FXFetcher:       fxJobFetcher{service: fxDailyService},
		FXCompanies:     fxRepo,
		FXLocation:      mustLocation("Asia/Jakarta"),
		FXLogger:        logger,
		Cron:            workerCronForProfile(profile, cron),
		SalesOrderEmail: salesOrderEmail,
		TextsAtOnce:     textsAtOnce,
		DocumentEmail:   jobs.DocumentEmailConfig{Reader: docmail.NewReader(pool), Renderer: documentRenderer, Mailer: mailClient},
	})
	if err != nil {
		logger.Error("init worker", slog.Any("error", err))
		os.Exit(1)
	}
	stopMetrics, err := startWorkerMetricsServer(cfg.WorkerMetricsAddr, logger)
	if err != nil {
		logger.Error("init worker metrics server", slog.Any("error", err))
		os.Exit(1)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := stopMetrics(shutdownCtx); err != nil {
			logger.Warn("shutdown worker metrics server", slog.Any("error", err))
		}
	}()

	if err := worker.Run(ctx); err != nil && err != context.Canceled {
		logger.Error("worker run", slog.Any("error", err))
		os.Exit(1)
	}
}

// newSalesOrderEmailConfig wires the sales:order_email handler: a
// company-scoped order reader, the sales order PDF template rendered through
// Gotenberg, and the SMTP client.
func newSalesOrderEmailConfig(pool *pgxpool.Pool, pdfClient orders.SalesOrderPDFClient, mailer jobs.PDFMailer) (jobs.SalesOrderEmailConfig, error) {
	renderer, err := orders.NewSalesOrderPDFRenderer(pdfClient, letterhead.NewReader(pool))
	if err != nil {
		return jobs.SalesOrderEmailConfig{}, err
	}
	return jobs.SalesOrderEmailConfig{Reader: orders.NewEmailOrderReader(pool), Renderer: renderer, Mailer: mailer}, nil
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
