package accounting

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/assets"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/banks"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/budgets"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/dimensions"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/reports"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/schedules"
	accountingshared "github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/fixedassets"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler wires finance ledger endpoints.
type Handler struct {
	logger         *slog.Logger
	templates      *view.Engine
	accountHandler *accounts.Handler
	accountService *accounts.Service
	journalHandler *journals.Handler
	banksHandler   *banks.Handler
	budgets        BudgetRepository
	db             *pgxpool.Pool
	// dimensionLister overrides the database read in listDimensions (tests).
	dimensionLister func(r *http.Request, table string) []reportDimension
	audit           journals.AuditPort
	csrf            *shared.CSRFManager
	assets          *assets.Service
	dimensions      *dimensions.Service
	schedules       *schedules.Service
	ledgerGuard     func(http.Handler) http.Handler
	assetDisposer   AssetDisposer
	now             func() time.Time
	pdf             PDFClient
	companyName     CompanyNameFunc
	books           func(ctx context.Context, companyID int64) (Books, error)
}

// Books is how a company keeps its ledger.
type Books struct {
	Currency        string
	FiscalYearStart int // month
}

// booksFromDB reads the ledger settings of a company.
func booksFromDB(db *pgxpool.Pool) func(context.Context, int64) (Books, error) {
	if db == nil {
		return nil
	}
	return func(ctx context.Context, companyID int64) (b Books, err error) {
		err = db.QueryRow(ctx, `SELECT base_currency, fiscal_year_start_month FROM companies WHERE id = $1`, companyID).Scan(&b.Currency, &b.FiscalYearStart)
		return b, err
	}
}

// reportBooks returns the ledger settings of the scope's company, or writes a 500.
func (h *Handler) reportBooks(w http.ResponseWriter, r *http.Request, scope reports.BalanceScope) (Books, bool) {
	if h.books == nil {
		return Books{Currency: "IDR", FiscalYearStart: 1}, true
	}
	books, err := h.books(r.Context(), scope.CompanyID)
	if err != nil {
		h.reportError(w, err)
		return Books{}, false
	}
	return books, true
}

// AssetDisposer disposes a fixed asset atomically (journal, disposal row, status).
type AssetDisposer interface {
	Dispose(context.Context, fixedassets.DisposeInput) error
}

// SetAssetDisposer sets the fixed-asset disposal service.
func (h *Handler) SetAssetDisposer(d AssetDisposer) {
	h.assetDisposer = d
}

// NewHandler builds a Handler instance.
func NewHandler(logger *slog.Logger, db *pgxpool.Pool, templates *view.Engine, csrf *shared.CSRFManager, audit journals.AuditPort, guard journals.PeriodGuard) *Handler {
	// Repositories
	accountRepo := accounts.NewRepository(db)
	journalRepo := journals.NewRepository(db)

	// Services
	accountService := accounts.NewService(accountRepo)
	journalService := journals.NewService(journalRepo, audit, guard)
	bankService := banks.NewService(db)
	assetRepo := assets.NewRepository(db)
	assetService := assets.NewService(assetRepo)
	dimRepo := dimensions.NewRepository(db)
	dimService := dimensions.NewService(dimRepo)
	schedRepo := schedules.NewRepository(db)
	schedService := schedules.NewService(schedRepo)

	// Handlers
	accountHandler := accounts.NewHandler(logger, accountService, templates)
	if db != nil {
		accountHandler.EnableEditing(db)
	}
	journalHandler := journals.NewHandler(logger, journalService, templates, db, csrf)
	if db != nil {
		journalHandler.OfferRepeats(journals.NewRepeats(db, journalService))
	}
	banksHandler := banks.NewHandler(logger, bankService, templates, csrf)

	return &Handler{
		logger:         logger,
		templates:      templates,
		accountHandler: accountHandler,
		accountService: accountService,
		journalHandler: journalHandler,
		banksHandler:   banksHandler,
		budgets:        NewBudgetRepository(db),
		db:             db,
		audit:          audit,
		csrf:           csrf,
		assets:         assetService,
		dimensions:     dimService,
		schedules:      schedService,
		now:            time.Now,
		companyName:    companyNameFromDB(db),
		books:          booksFromDB(db),
	}
}

// SetLedgerMutationGuard sets the middleware that protects ledger-mutating
// routes (finance.gl.edit). It may be called after MountRoutes.
func (h *Handler) SetLedgerMutationGuard(mw func(http.Handler) http.Handler) {
	h.ledgerGuard = mw
}

// requireLedgerMutation resolves the guard at request time and fails closed
// with 403 when none is set.
func (h *Handler) requireLedgerMutation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.ledgerGuard == nil {
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
		h.ledgerGuard(next).ServeHTTP(w, r)
	})
}

// MountRoutes registers HTTP routes for the ledger module.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Route("/coa", func(r chi.Router) {
		h.accountHandler.MountRoutes(r)
	})
	r.Route("/account-mappings", func(r chi.Router) {
		h.accountHandler.MountMappings(r)
	})
	r.Route("/journals", func(r chi.Router) {
		h.journalHandler.MountRoutes(r, h.requireLedgerMutation)
	})
	r.Route("/banks", func(r chi.Router) {
		h.banksHandler.MountRoutes(r)
	})
	r.Get("/gl", h.handleGeneralLedger)
	r.Get("/trial-balance", h.handleTrialBalance)
	r.Get("/pnl", h.handleProfitLoss)
	r.Get("/balance-sheet", h.handleBalanceSheet)
	r.Get("/cash-flow", h.handleCashFlow)
	r.Get("/budget", h.handleBudget)
	if h.db != nil {
		r.Route("/budgets", budgets.NewHandler(h.logger, h.db, h.templates, h.csrf).MountRoutes)
	}
	r.Get("/dimensions", h.handleDimensions)
	r.Post("/dimensions/departments", h.createDepartment)
	r.Post("/dimensions/cost-centers", h.createCostCenter)
	r.Get("/report-schedules", h.handleReportSchedules)
	r.Post("/report-schedules", h.createReportSchedule)
	r.Post("/report-schedules/{id}/toggle", h.toggleReportSchedule)
	r.Post("/report-schedules/{id}/retry", h.retryReportSchedule)
	r.Get("/fixed-assets", h.handleFixedAssets)
	r.Get("/fixed-assets/new", h.showFixedAssetForm)
	r.Post("/fixed-assets", h.createFixedAsset)
	r.Get("/fixed-assets/categories", h.handleFixedAssetCategories)
	r.Post("/fixed-assets/categories", h.createFixedAssetCategory)
	r.With(h.requireLedgerMutation).Post("/fixed-assets/{id}/dispose", h.disposeFixedAsset)
	r.Get("/pnl/export.xlsx", h.handleProfitLossExcel)
	r.Get("/budget/export.xlsx", h.handleBudgetExcel)

	r.Get("/finance/reports/trial-balance/pdf", h.handleTrialBalancePDF)
	r.Get("/finance/reports/pl/pdf", h.handleProfitLossPDF)
	r.Get("/finance/reports/bs/pdf", h.handleBalanceSheetPDF)
	r.Get("/finance/reports/cash-flow/pdf", h.handleCashFlowPDF)
}

func (h *Handler) companyID(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	return id
}
func (h *Handler) csrfToken(r *http.Request) string {
	if h.csrf == nil {
		return ""
	}
	token, _ := h.csrf.EnsureToken(r.Context(), shared.SessionFromContext(r.Context()))
	return token
}
func (h *Handler) renderAdmin(w http.ResponseWriter, r *http.Request, name, title string, data map[string]any) {
	if err := h.templates.Render(w, name, view.TemplateData{Title: title, CSRFToken: h.csrfToken(r), Data: data}); err != nil {
		h.reportError(w, err)
	}
}

func (h *Handler) handleDimensions(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	if companyID == 0 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Pilih perusahaan aktif terlebih dahulu")
		return
	}
	deps, err := h.dimensions.ListDepartments(r.Context(), companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	centers, err := h.dimensions.ListCostCenters(r.Context(), companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	h.renderAdmin(w, r, "pages/finance/dimensions.html", "Reporting dimensions", map[string]any{"Departments": deps, "CostCenters": centers})
}

func (h *Handler) createDepartment(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	code := strings.TrimSpace(r.PostFormValue("code"))
	name := strings.TrimSpace(r.PostFormValue("name"))
	if companyID == 0 || code == "" || name == "" {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Company, code, dan nama wajib diisi")
		return
	}
	if err := h.dimensions.CreateDepartment(r.Context(), companyID, code, name); err != nil {
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "create", "departments", code)
	http.Redirect(w, r, "/accounting/dimensions", http.StatusSeeOther)
}

func (h *Handler) createCostCenter(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	code := strings.TrimSpace(r.PostFormValue("code"))
	name := strings.TrimSpace(r.PostFormValue("name"))
	departmentID, _ := strconv.ParseInt(r.PostFormValue("department_id"), 10, 64)
	if companyID == 0 || code == "" || name == "" {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Company, code, dan nama wajib diisi")
		return
	}
	if err := h.dimensions.CreateCostCenter(r.Context(), companyID, code, name, departmentID); err != nil {
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "create", "cost_centers", code)
	http.Redirect(w, r, "/accounting/dimensions", http.StatusSeeOther)
}

func (h *Handler) handleReportSchedules(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	if companyID == 0 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Pilih perusahaan aktif terlebih dahulu")
		return
	}
	scheds, err := h.schedules.List(r.Context(), companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	deps, _ := h.dimensions.ListDepartments(r.Context(), companyID)
	centers, _ := h.dimensions.ListCostCenters(r.Context(), companyID)
	h.renderAdmin(w, r, "pages/finance/report_schedules.html", "Report schedules", map[string]any{"Schedules": scheds, "Departments": deps, "CostCenters": centers})
}

func (h *Handler) createReportSchedule(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	typ := r.PostFormValue("report_type")
	frequency := r.PostFormValue("frequency")
	departmentID, _ := strconv.ParseInt(r.PostFormValue("department_id"), 10, 64)
	costCenterID, _ := strconv.ParseInt(r.PostFormValue("cost_center_id"), 10, 64)
	offset, _ := strconv.Atoi(r.PostFormValue("period_offset_months"))
	recipients := []string{}
	for _, value := range strings.Split(r.PostFormValue("recipients"), ",") {
		if email := strings.TrimSpace(value); email != "" {
			recipients = append(recipients, email)
		}
	}
	if err := h.schedules.Create(r.Context(), companyID, typ, frequency, departmentID, costCenterID, offset, recipients); err != nil {
		if errors.Is(err, schedules.ErrInvalidSchedule) {
			shared.WriteHTTPError(w, http.StatusBadRequest, "Periksa laporan, frekuensi, departemen, dan alamat email penerima")
			return
		}
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "create", "report_schedule", typ)
	http.Redirect(w, r, "/accounting/report-schedules", http.StatusSeeOther)
}

func (h *Handler) retryReportSchedule(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	companyID := h.companyID(r)
	if err := h.schedules.Retry(r.Context(), id, companyID); err != nil {
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "retry", "report_schedule", strconv.FormatInt(id, 10))
	http.Redirect(w, r, "/accounting/report-schedules", http.StatusSeeOther)
}

func (h *Handler) handleFixedAssets(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	assets, err := h.assets.ListAssets(r.Context(), companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	books, ok := h.reportBooks(w, r, reports.BalanceScope{CompanyID: companyID})
	if !ok {
		return
	}
	h.renderAdmin(w, r, "pages/finance/fixed_assets.html", "Fixed assets", map[string]any{"Assets": assets, "Currency": books.Currency})
}

func (h *Handler) handleFixedAssetCategories(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	cats, err := h.assets.ListCategories(r.Context(), companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	accounts, err := h.db.Query(r.Context(), `SELECT id,code,name FROM accounts WHERE is_active AND (company_id=$1 OR company_id IS NULL) ORDER BY code`, companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	defer accounts.Close()
	h.renderAdmin(w, r, "pages/finance/fixed_asset_categories.html", "Fixed asset categories", map[string]any{"Categories": cats, "Accounts": rowsToDimensionMaps(accounts)})
}

func (h *Handler) createFixedAssetCategory(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	ids := []int64{}
	for _, key := range []string{"asset_account_id", "accumulated_depreciation_account_id", "depreciation_expense_account_id", "cash_proceeds_account_id", "disposal_gain_account_id", "disposal_loss_account_id"} {
		id, _ := strconv.ParseInt(r.PostFormValue(key), 10, 64)
		ids = append(ids, id)
	}
	life, _ := strconv.Atoi(r.PostFormValue("useful_life_months"))
	residual, residualErr := shared.ParseOptionalAmount(r.PostFormValue("residual_rate"))
	if residualErr != nil || residual < 0 || residual > 100 || companyID == 0 || life <= 0 || ids[0] == 0 || ids[1] == 0 || ids[2] == 0 {
		shared.WriteHTTPError(w, 400, "Kategori aset tidak valid")
		return
	}
	if err := h.assets.CreateCategory(r.Context(), companyID, r.PostFormValue("code"), r.PostFormValue("name"), ids[0], ids[1], ids[2], ids[3], ids[4], ids[5], life, residual); err != nil {
		if errors.Is(err, assets.ErrAccountUnavailable) {
			shared.WriteHTTPError(w, http.StatusBadRequest, "Akun tidak tersedia untuk perusahaan ini")
			return
		}
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "create", "fixed_asset_category", r.PostFormValue("code"))
	http.Redirect(w, r, "/accounting/fixed-assets/categories", http.StatusSeeOther)
}

func (h *Handler) showFixedAssetForm(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	cats, err := h.assets.ListCategories(r.Context(), companyID)
	if err != nil {
		h.reportError(w, err)
		return
	}
	h.renderAdmin(w, r, "pages/finance/fixed_asset_form.html", "New fixed asset", map[string]any{"Categories": cats})
}

func rowsToDimensionMaps(rows interface {
	Next() bool
	Scan(...any) error
}) []map[string]any {
	result := []map[string]any{}
	for rows != nil && rows.Next() {
		var id int64
		var code, name string
		if rows.Scan(&id, &code, &name) == nil {
			result = append(result, map[string]any{"ID": id, "Code": code, "Name": name})
		}
	}
	return result
}

func (h *Handler) createFixedAsset(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	categoryID, _ := strconv.ParseInt(r.PostFormValue("category_id"), 10, 64)
	cost, costErr := shared.ParseMoney(r.PostFormValue("acquisition_cost"))
	life, _ := strconv.Atoi(r.PostFormValue("useful_life_months"))
	date, err := time.Parse("2006-01-02", r.PostFormValue("in_service_date"))
	if errors.Is(costErr, shared.ErrUnclearAmount) {
		shared.WriteHTTPError(w, 400, shared.UserSafeMessage(costErr))
		return
	}
	if err != nil || costErr != nil || companyID == 0 || categoryID == 0 || cost <= 0 || life <= 0 {
		shared.WriteHTTPError(w, 400, "Data aset tidak valid")
		return
	}
	if err := h.assets.CreateAsset(r.Context(), companyID, categoryID, r.PostFormValue("number"), r.PostFormValue("name"), date, date, cost, life); err != nil {
		if errors.Is(err, assets.ErrCategoryUnavailable) {
			shared.WriteHTTPError(w, http.StatusBadRequest, "Kategori aset tidak tersedia untuk perusahaan ini")
			return
		}
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "create", "fixed_asset", r.PostFormValue("number"))
	http.Redirect(w, r, "/accounting/fixed-assets", http.StatusSeeOther)
}

func (h *Handler) disposeFixedAsset(w http.ResponseWriter, r *http.Request) {
	companyID := h.companyID(r)
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if companyID <= 0 || id <= 0 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Aset tidak valid")
		return
	}
	date, err := time.Parse("2006-01-02", r.PostFormValue("disposal_date"))
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Tanggal disposal tidak valid")
		return
	}
	proceeds, err := fixedassets.ParseCents(r.PostFormValue("proceeds"))
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Hasil penjualan tidak valid")
		return
	}
	actorID := h.actorID(r)
	if actorID <= 0 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Pengguna tidak valid")
		return
	}
	if h.assetDisposer == nil {
		shared.WriteHTTPError(w, http.StatusServiceUnavailable, "Disposal aset belum tersedia")
		return
	}
	err = h.assetDisposer.Dispose(r.Context(), fixedassets.DisposeInput{
		CompanyID:     companyID,
		AssetID:       id,
		Date:          date,
		ProceedsCents: proceeds,
		ActorID:       actorID,
	})
	if err != nil {
		if status, msg, ok := disposalErrorResponse(err); ok {
			shared.WriteHTTPError(w, status, msg)
			return
		}
		h.logger.Error("dispose fixed asset", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "Gagal melakukan disposal aset")
		return
	}
	h.auditRecord(r, "dispose", "fixed_asset", strconv.FormatInt(id, 10))
	http.Redirect(w, r, "/accounting/fixed-assets", http.StatusSeeOther)
}

// disposalErrorResponse maps typed disposal errors to an HTTP status and a
// specific user-facing message.
func disposalErrorResponse(err error) (int, string, bool) {
	switch {
	case errors.Is(err, fixedassets.ErrAssetNotFound):
		return http.StatusNotFound, "Aset tidak ditemukan", true
	case errors.Is(err, fixedassets.ErrAlreadyDisposed):
		return http.StatusConflict, "Aset sudah dilepas", true
	case errors.Is(err, accountingshared.ErrSourceAlreadyLinked):
		return http.StatusConflict, "Jurnal disposal untuk aset ini sudah ada dan perlu ditinjau secara manual", true
	case errors.Is(err, accountingshared.ErrPeriodLocked):
		return http.StatusBadRequest, "Periode akuntansi sudah ditutup permanen", true
	case errors.Is(err, fixedassets.ErrNoOpenPeriod):
		return http.StatusBadRequest, "Tidak ada periode akuntansi terbuka untuk tanggal disposal", true
	case errors.Is(err, fixedassets.ErrInvalidDisposalDate):
		return http.StatusBadRequest, "Tanggal disposal tidak valid untuk aset ini", true
	case errors.Is(err, fixedassets.ErrCashAccountRequired):
		return http.StatusBadRequest, "Akun kas hasil penjualan belum diatur pada kategori aset", true
	case errors.Is(err, fixedassets.ErrGainAccountRequired):
		return http.StatusBadRequest, "Akun keuntungan disposal belum diatur pada kategori aset", true
	case errors.Is(err, fixedassets.ErrLossAccountRequired):
		return http.StatusBadRequest, "Akun kerugian disposal belum diatur pada kategori aset", true
	case errors.Is(err, fixedassets.ErrInvalidAmount), errors.Is(err, fixedassets.ErrInvalidDisposalInput):
		return http.StatusBadRequest, "Data disposal tidak valid", true
	}
	return 0, "", false
}

func (h *Handler) actorID(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}

func (h *Handler) toggleReportSchedule(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	companyID := h.companyID(r)
	if err := h.schedules.Toggle(r.Context(), id, companyID); err != nil {
		h.reportError(w, err)
		return
	}
	h.auditRecord(r, "toggle", "report_schedule", strconv.FormatInt(id, 10))
	http.Redirect(w, r, "/accounting/report-schedules", http.StatusSeeOther)
}

func (h *Handler) auditRecord(r *http.Request, action, entity, entityID string) {
	if h.audit == nil {
		return
	}
	sess := shared.SessionFromContext(r.Context())
	actorID := int64(0)
	if sess != nil {
		actorID, _ = strconv.ParseInt(sess.User(), 10, 64)
	}
	_ = h.audit.Record(r.Context(), shared.AuditLog{ActorID: actorID, Action: "reporting." + action, Entity: entity, EntityID: entityID, Meta: map[string]any{"company_id": h.companyID(r)}})
}

func (h *Handler) handleGeneralLedger(w http.ResponseWriter, r *http.Request) {
	h.accountHandler.List(w, r)
}

// reportScope returns the balance scope for the session's active company.
// The company only ever comes from the session, never from the query or form.
// Without a positive company it writes 403 and returns false, before any
// query (the same fail-closed outcome as requireActiveCompany in
// internal/app/router.go).
func (h *Handler) reportScope(w http.ResponseWriter, r *http.Request) (reports.BalanceScope, bool) {
	companyID := h.companyID(r)
	if companyID <= 0 {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return reports.BalanceScope{}, false
	}
	return reports.BalanceScope{CompanyID: companyID}, true
}

// reportAsOf applies the optional as_of=YYYY-MM-DD query parameter (Trial
// Balance, Balance Sheet, Cash Flow) to scope. Absent or empty means today, see
// reportYear; any other value must parse as a date in or after 1900 (so that, for
// example, 0001-01-01 cannot pass as a zero "no bound" date), else it writes
// 400 and returns false.
func reportAsOf(w http.ResponseWriter, r *http.Request, scope *reports.BalanceScope) bool {
	raw := r.URL.Query().Get("as_of")
	if raw == "" {
		return true
	}
	asOf, err := time.Parse("2006-01-02", raw)
	if err != nil || asOf.Year() < 1900 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Tanggal as_of harus berformat YYYY-MM-DD")
		return false
	}
	scope.AsOf = asOf
	return true
}

// reportYear reads the as_of and from parameters of a cumulative report. Without a from
// it starts with the fiscal year. A report spans one fiscal year at most, for revenue
// and expenses start at zero in the next. It writes the answer and returns false for
// anything else.
func (h *Handler) reportYear(w http.ResponseWriter, r *http.Request, scope *reports.BalanceScope) (Books, bool) {
	if !reportAsOf(w, r, scope) {
		return Books{}, false
	}
	books, ok := h.reportBooks(w, r, *scope)
	if !ok {
		return books, false
	}
	// Without a day it is today: entries with a later date, perhaps of the next year, do
	// not belong to a report that names this day.
	if scope.AsOf.IsZero() {
		now := h.now()
		scope.AsOf = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}
	last := scope.AsOf
	scope.YearStart = reports.YearStart(last, books.FiscalYearStart)
	scope.From = scope.YearStart
	if raw := r.URL.Query().Get("from"); raw != "" {
		from, err := time.Parse(time.DateOnly, raw)
		if err != nil || from.Before(scope.YearStart) || from.After(last) {
			shared.WriteHTTPError(w, http.StatusBadRequest, fmt.Sprintf("Tanggal awal harus dari %[1]s sampai %[2]s, dalam satu tahun buku / The first day has to be from %[1]s to %[2]s, in one fiscal year", scope.YearStart.Format(time.DateOnly), last.Format(time.DateOnly)))
			return books, false
		}
		scope.From = from
	}
	return books, true
}

// reportFields are what the pages of cumulative reports show besides the report.
func (h *Handler) reportFields(report any, scope reports.BalanceScope, books Books) map[string]any {
	return map[string]any{"Report": report, "Currency": books.Currency, "From": scope.From, "FromValue": scope.From.Format(time.DateOnly),
		"AsOf": scope.AsOf, "AsOfValue": scope.AsOf.Format(time.DateOnly)}
}

// writeScopeError writes 403 for accounts.ErrCompanyRequired (a second line
// of defence behind reportScope) and reports whether it handled err.
func writeScopeError(w http.ResponseWriter, err error) bool {
	if errors.Is(err, accounts.ErrCompanyRequired) {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return true
	}
	return false
}

func (h *Handler) handleTrialBalance(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	books, ok := h.reportYear(w, r, &scope)
	if !ok {
		return
	}
	balances, err := h.accountService.ListBalances(r.Context(), scope)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	tb := reports.BuildTrialBalance(balances)
	if err := h.templates.Render(w, "pages/finance/trial_balance.html", view.TemplateData{Title: "Trial Balance", CSRFToken: h.csrfToken(r), Data: h.reportFields(tb, scope, books)}); err != nil {
		h.reportError(w, err)
	}
}

func (h *Handler) handleBalanceSheet(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	books, ok := h.reportYear(w, r, &scope)
	if !ok {
		return
	}
	balances, err := h.accountService.ListBalances(r.Context(), scope)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	bs := reports.BuildBalanceSheet(balances)
	if err := h.templates.Render(w, "pages/finance/balance_sheet.html", view.TemplateData{Title: "Balance Sheet", CSRFToken: h.csrfToken(r), Data: h.reportFields(bs, scope, books)}); err != nil {
		h.reportError(w, err)
	}
}

func (h *Handler) handleProfitLoss(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	year, month, err := budgetPeriod(r, time.Now())
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Periode harus berformat YYYY-MM")
		return
	}
	filter := dimensionFilter(r)
	balances, err := h.accountService.ListBalancesForPeriodAndDimensions(r.Context(), scope, year, month, filter)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	books, ok := h.reportBooks(w, r, scope)
	if !ok {
		return
	}
	h.renderProfitLoss(w, r, reports.BuildProfitAndLoss(balances), books, year, month, filter)
}

// cashFlow makes the statement of the company for the dates of the request, or answers why there is none.
func (h *Handler) cashFlow(w http.ResponseWriter, r *http.Request) (cf reports.CashFlow, scope reports.BalanceScope, books Books, ok bool) {
	if scope, ok = h.reportScope(w, r); !ok {
		return
	}
	if books, ok = h.reportYear(w, r, &scope); !ok {
		return
	}
	scope.CashOnly = true
	balances, err := h.accountService.ListBalances(r.Context(), scope)
	if writeScopeError(w, err) {
		return cf, scope, books, false
	}
	if err != nil {
		h.logger.Error("list balances for cash flow", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "Gagal memuat data laporan")
		return cf, scope, books, false
	}
	return reports.BuildCashFlow(balances), scope, books, true
}

func (h *Handler) handleCashFlow(w http.ResponseWriter, r *http.Request) {
	cf, scope, books, ok := h.cashFlow(w, r)
	if !ok {
		return
	}
	viewData := view.TemplateData{
		Title:     "Cash Flow",
		CSRFToken: h.csrfToken(r),
		Data:      h.reportFields(cf, scope, books),
	}
	if err := h.templates.Render(w, "pages/finance/cashflow.html", viewData); err != nil {
		h.logger.Error("render cash flow", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

func (h *Handler) handleBudget(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	year, month, err := budgetPeriod(r, time.Now())
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Periode harus berformat YYYY-MM")
		return
	}
	filter := dimensionFilter(r)
	balances, err := h.accountService.ListBalancesForPeriodAndDimensions(r.Context(), scope, year, month, filter)
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.logger.Error("list balances for budget", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "Gagal memuat data laporan")
		return
	}

	rows, err := h.budgets.ListBudgetsByPeriod(r.Context(), scope.CompanyID, int32(year), int32(month))
	if err != nil {
		h.logger.Error("list budgets", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "Gagal memuat data laporan")
		return
	}
	budgetData := make(reports.BudgetData, len(rows))
	for _, row := range rows {
		budgetData[row.AccountID] = row.Amount
	}
	bva := reports.BuildBudgetVsActual(balances, budgetData)
	books, ok := h.reportBooks(w, r, scope)
	if !ok {
		return
	}

	viewData := view.TemplateData{
		Title:     "Budget vs Actual",
		CSRFToken: h.csrfToken(r),
		Data: map[string]any{
			"Report":      bva,
			"Currency":    books.Currency,
			"Period":      time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).Format("January 2006"),
			"PeriodValue": time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).Format("2006-01"),
			"Filter":      filter,
			"Departments": h.listDimensions(r, "departments"),
			"CostCenters": h.listDimensions(r, "cost_centers"),
		},
	}
	if err := h.templates.Render(w, "pages/finance/budget.html", viewData); err != nil {
		h.logger.Error("render budget", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

type reportDimension struct {
	ID   int64
	Name string
}

func dimensionFilter(r *http.Request) reports.DimensionFilter {
	department, _ := strconv.ParseInt(r.URL.Query().Get("department_id"), 10, 64)
	costCenter, _ := strconv.ParseInt(r.URL.Query().Get("cost_center_id"), 10, 64)
	return reports.DimensionFilter{DepartmentID: department, CostCenterID: costCenter}
}

func (h *Handler) listDimensions(r *http.Request, table string) []reportDimension {
	if table != "departments" && table != "cost_centers" {
		return nil
	}
	if h.dimensionLister != nil {
		return h.dimensionLister(r, table)
	}
	if h.db == nil {
		return nil
	}
	rows, err := h.db.Query(r.Context(), "SELECT id, name FROM "+table+" WHERE is_active = true AND company_id = $1 ORDER BY name", h.companyID(r))
	if err != nil {
		return nil
	}
	defer rows.Close()
	result := []reportDimension{}
	for rows.Next() {
		var item reportDimension
		if rows.Scan(&item.ID, &item.Name) == nil {
			result = append(result, item)
		}
	}
	return result
}

func (h *Handler) renderProfitLoss(w http.ResponseWriter, r *http.Request, report reports.ProfitAndLoss, books Books, year int, month time.Month, filter reports.DimensionFilter) {
	period := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	data := map[string]any{"Report": report, "Currency": books.Currency, "Period": period.Format("January 2006"), "PeriodValue": period.Format("2006-01"), "Filter": filter, "Departments": h.listDimensions(r, "departments"), "CostCenters": h.listDimensions(r, "cost_centers")}
	if err := h.templates.Render(w, "pages/finance/pnl.html", view.TemplateData{Title: "Profit and Loss", CSRFToken: h.csrfToken(r), Data: data}); err != nil {
		h.reportError(w, err)
	}
}

func (h *Handler) handleProfitLossExcel(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	year, month, err := budgetPeriod(r, time.Now())
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Periode harus berformat YYYY-MM")
		return
	}
	balances, err := h.accountService.ListBalancesForPeriodAndDimensions(r.Context(), scope, year, month, dimensionFilter(r))
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	var buf bytes.Buffer
	if err := reports.WriteProfitAndLossXLSX(&buf, reports.BuildProfitAndLoss(balances), fmt.Sprintf("%04d-%02d", year, month)); err != nil {
		h.logger.Error("write P&L workbook", slog.Any("error", err))
		h.reportError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=profit-loss-%04d-%02d.xlsx", year, month))
	if _, err := w.Write(buf.Bytes()); err != nil {
		h.logger.Error("write P&L response", slog.Any("error", err))
	}
}

func (h *Handler) handleBudgetExcel(w http.ResponseWriter, r *http.Request) {
	scope, ok := h.reportScope(w, r)
	if !ok {
		return
	}
	year, month, err := budgetPeriod(r, time.Now())
	if err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "Periode harus berformat YYYY-MM")
		return
	}
	balances, err := h.accountService.ListBalancesForPeriodAndDimensions(r.Context(), scope, year, month, dimensionFilter(r))
	if writeScopeError(w, err) {
		return
	}
	if err != nil {
		h.reportError(w, err)
		return
	}
	rows, err := h.budgets.ListBudgetsByPeriod(r.Context(), scope.CompanyID, int32(year), int32(month))
	if err != nil {
		h.reportError(w, err)
		return
	}
	planned := reports.BudgetData{}
	for _, row := range rows {
		planned[row.AccountID] = row.Amount
	}
	var buf bytes.Buffer
	if err := reports.WriteBudgetVsActualXLSX(&buf, reports.BuildBudgetVsActual(balances, planned), fmt.Sprintf("%04d-%02d", year, month)); err != nil {
		h.logger.Error("write budget workbook", slog.Any("error", err))
		h.reportError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=budget-vs-actual-%04d-%02d.xlsx", year, month))
	if _, err := w.Write(buf.Bytes()); err != nil {
		h.logger.Error("write budget response", slog.Any("error", err))
	}
}

func (h *Handler) reportError(w http.ResponseWriter, err error) {
	h.logger.Error("load accounting report", slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "Gagal memuat data laporan")
}

func budgetPeriod(r *http.Request, now time.Time) (int, time.Month, error) {
	period := r.URL.Query().Get("period")
	if period == "" {
		return now.Year(), now.Month(), nil
	}
	var year int
	var month int
	if _, err := fmt.Sscanf(period, "%d-%d", &year, &month); err != nil {
		return 0, 0, err
	}
	if month < 1 || month > 12 {
		return 0, 0, fmt.Errorf("invalid month")
	}
	return year, time.Month(month), nil
}
