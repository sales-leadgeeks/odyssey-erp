package qmshttp

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Handler wires HTTP endpoints for QMS.
type Handler struct {
	logger    *slog.Logger
	service   *qms.Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	pool      *pgxpool.Pool
	outbox    *outbox.Repository
}

// NewHandler constructs a Handler value.
func NewHandler(logger *slog.Logger, service *qms.Service, templates *view.Engine, csrf *shared.CSRFManager, rbac rbac.Middleware, pool *pgxpool.Pool, ob *outbox.Repository) *Handler {
	return &Handler{
		logger:    logger,
		service:   service,
		templates: templates,
		csrf:      csrf,
		rbac:      rbac,
		pool:      pool,
		outbox:    ob,
	}
}

// MountRoutes registers HTTP routes for QMS.
func (h *Handler) MountRoutes(r chi.Router) {
	// Non-Conformance Reports
	r.Route("/ncrs", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSNCRView))
		r.Get("/", h.listNCRs)
		r.Get("/new", h.newNCRForm)
		r.With(h.rbac.RequireAny(shared.PermQMSNCRCreate)).Post("/", h.createNCR)
		r.Get("/{id}", h.getNCR)
		r.With(h.rbac.RequireAny(shared.PermQMSNCRManage)).Post("/{id}/status", h.updateNCRStatus)
		r.With(h.rbac.RequireAny(shared.PermQMSNCRManage)).Post("/{id}/disposition", h.recordDisposition)
	})

	// CAPAs
	r.Route("/capas", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSCAPAView))
		r.Get("/", h.listCAPAs)
		r.Get("/new", h.newCAPAForm)
		r.With(h.rbac.RequireAny(shared.PermQMSCAPACreate)).Post("/", h.createCAPA)
		r.Get("/{id}", h.getCAPA)
		r.With(h.rbac.RequireAny(shared.PermQMSCAPAManage)).Post("/{id}/status", h.updateCAPAStatus)
		r.With(h.rbac.RequireAny(shared.PermQMSCAPAVerify)).Post("/{id}/verify", h.verifyCAPA)
	})

	// Audits
	r.Route("/audits", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSAuditView))
		r.Get("/", h.listAudits)
		r.With(h.rbac.RequireAny(shared.PermQMSAuditManage)).Get("/new", h.newAuditForm)
		r.With(h.rbac.RequireAny(shared.PermQMSAuditManage)).Post("/", h.createAudit)
		r.Get("/{id}", h.getAudit)
		r.With(h.rbac.RequireAny(shared.PermQMSAuditManage)).Post("/{id}/findings", h.addFinding)
		r.With(h.rbac.RequireAny(shared.PermQMSAuditManage)).Post("/{id}/findings/{findingID}/calibration", h.requestCalibration)
		r.With(h.rbac.RequireAny(shared.PermQMSAuditManage)).Post("/{id}/findings/{findingID}/close", h.closeFinding())
		r.With(h.rbac.RequireAny(shared.PermQMSAuditManage)).Post("/{id}/status", h.moveAudit())
	})

	// Supplier Quality
	r.Route("/supplier-quality", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSSupplierQualityView))
		r.Get("/", h.listSupplierQuality)
		r.Get("/new", h.newSupplierQualityForm)
		r.With(h.rbac.RequireAny(shared.PermQMSSupplierQualityManage)).Post("/", h.createSupplierQuality)
		r.Get("/{id}", h.getSupplierQuality)
	})

	// Inspections
	r.Route("/inspections", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSInspectionView, shared.PermQMSAdmin))
		r.Get("/", h.listInspections)
		r.Get("/new", h.newInspection)
		r.With(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin)).Post("/", h.createInspection)
		r.Get("/{id}", h.getInspection)
		r.With(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin)).Post("/{id}/results", h.recordInspectionResults)
		r.With(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin)).Post("/{id}/withdraw", h.form("/qms/inspections/{id}", "Pemeriksaan ditarik kembali / The inspection was withdrawn", func(ctx context.Context, r *http.Request, id int64) error {
			return h.service.WithdrawInspection(ctx, by(r), id, r.PostFormValue("reason"))
		}))
		r.With(h.rbac.RequireAny(shared.PermQMSGoodsDecide)).Post("/{id}/decide", h.form("/qms/inspections/{id}", "Keputusannya dijalankan / The decision was carried out", h.decide))
		r.With(h.rbac.RequireAny(shared.PermQMSGoodsDecide)).Post("/{id}/not-found", h.form("/qms/inspections/{id}", "Barang itu tidak ditunggu lagi / Nobody waits for those goods any more", func(ctx context.Context, r *http.Request, id int64) error {
			return h.service.ExpectNoMore(shared.OnceOnly(r, "goods that were not found"), by(r), id, r.PostFormValue("reason"))
		}))
	})

	h.mountPlans(r)
	h.mountObjectives(r)

	// Complaints
	r.Route("/complaints", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSComplaintView, shared.PermQMSAdmin))
		r.Get("/", h.listComplaints)
		r.Get("/{id}", h.getComplaint)
		r.Group(func(r chi.Router) {
			r.Use(h.rbac.RequireAny(shared.PermQMSComplaintManage, shared.PermQMSAdmin))
			r.Get("/new", h.newComplaint)
			r.Post("/", h.createComplaint)
			r.Post("/{id}/status", h.moveComplaint())
			r.Post("/{id}/escalate", h.escalate())
		})
	})
	h.mountMeasurements(r)

	// Quality holds
	r.Route("/holds", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSHoldView))
		r.Get("/", h.listHolds)
		r.With(h.rbac.RequireAny(shared.PermQMSHoldManage)).Post("/", h.placeHold)
		r.With(h.rbac.RequireAny(shared.PermQMSHoldManage)).Post("/{id}/release", h.releaseHold)
	})

	// Advanced QMS Features (SPC, ATE, LIMS)
	r.Route("/spc", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSInspectionView, shared.PermQMSAdmin))
		r.With(h.rbac.RequireAny(shared.PermQMSSpecificationManage, shared.PermQMSAdmin)).Post("/charts", h.createSPCControlChart)
		r.With(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin)).Post("/data", h.recordSPCDataPoint)
	})
	r.Route("/ate", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin))
		r.Post("/results", h.processATEResult)
	})
	r.Route("/lims", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermQMSInspectionExecute, shared.PermQMSAdmin))
		r.Post("/samples", h.createLIMSSample)
		r.Post("/results", h.recordLIMSResult)
	})
}

// ============================================================================
// NCRs
// ============================================================================

func (h *Handler) listNCRs(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	filter := qms.ListNCRsFilter{
		CompanyID:  companyID,
		SourceType: r.URL.Query().Get("source_type"),
		Category:   r.URL.Query().Get("category"),
		Severity:   r.URL.Query().Get("severity"),
		Limit:      50,
		Offset:     0,
	}
	if s := r.URL.Query().Get("status"); s != "" {
		status := qms.NormaliseStatus(s)
		filter.Status = &status
	}

	ncrs, err := h.service.ListNCRs(r.Context(), filter)
	if err != nil {
		h.logger.Error("list ncrs", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/ncrs.html", "Non-Conformance Reports", map[string]any{
		"NCRs":       ncrs,
		"Filter":     filter,
		"Severities": []string{"MINOR", "MAJOR", "CRITICAL"},
		"Categories": []string{"MATERIAL", "PROCESS", "PRODUCT", "DOCUMENTATION", "SERVICE"},
		"Statuses": []qms.Status{
			qms.NCRStatusOpen, qms.NCRStatusUnderReview,
			qms.NCRStatusDispositioned, qms.NCRStatusClosed, qms.NCRStatusCancelled,
		},
	})
}

func (h *Handler) newNCRForm(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, "pages/qms/ncr_new.html", "New NCR", map[string]any{
		"Categories":  []string{"MATERIAL", "PROCESS", "PRODUCT", "DOCUMENTATION", "SERVICE"},
		"Severities":  []string{"MINOR", "MAJOR", "CRITICAL"},
		"SourceTypes": qms.NCRSourceTypes,
	})
}

func (h *Handler) createNCR(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actorID := currentUser(r)
	companyID := currentCompany(r)

	req := qms.CreateNCRRequest{
		CompanyID:        companyID,
		Title:            strings.TrimSpace(r.PostFormValue("title")),
		Description:      strings.TrimSpace(r.PostFormValue("description")),
		SourceType:       strings.ToUpper(strings.TrimSpace(r.PostFormValue("source_type"))),
		SourceReference:  strings.TrimSpace(r.PostFormValue("source_reference")),
		Category:         strings.ToUpper(strings.TrimSpace(r.PostFormValue("category"))),
		Severity:         strings.ToUpper(strings.TrimSpace(r.PostFormValue("severity"))),
		DetectedBy:       actorID,
		DetectedLocation: strings.TrimSpace(r.PostFormValue("detected_location")),
		ActorID:          actorID,
	}
	if assigned := parseInt64(r.PostFormValue("assigned_to")); assigned > 0 {
		req.AssignedTo = &assigned
	}
	var err error
	if req.TargetClosureDate, err = optionalDate(r.PostFormValue("target_closure_date")); err != nil {
		h.redirectWithFlash(w, r, "/qms/ncrs/new", "danger", qms.UserMessage(err))
		return
	}

	if err := choices.NewService(h.pool).CheckColleague(r.Context(), companyID, req.AssignedTo); err != nil {
		h.redirectWithFlash(w, r, "/qms/ncrs/new", "danger", qms.UserMessage(err))
		return
	}

	ncr, err := h.service.CreateNCR(r.Context(), req)
	if err != nil {
		h.logger.Warn("create ncr", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/ncrs/new", "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/ncrs/"+strconv.FormatInt(ncr.ID, 10), "success", "NCR "+ncr.Number+" created")
}

func (h *Handler) getNCR(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	ncr, err := h.service.GetNCR(r.Context(), id, currentCompany(r))
	if err != nil {
		if errors.Is(err, qms.ErrNCRNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get ncr", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	capas, err := h.service.ListCAPAsForNCR(r.Context(), ncr.ID, currentCompany(r))
	if err != nil {
		h.logger.Error("list ncr capas", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/ncr_detail.html", "NCR "+ncr.Number, map[string]any{
		"NCR":              ncr,
		"CAPAs":            capas,
		"DispositionTypes": qms.DispositionTypes,
		// DISPOSITIONED is set by the disposition form, not the status form.
		"Statuses": []qms.Status{
			qms.NCRStatusOpen, qms.NCRStatusUnderReview,
			qms.NCRStatusClosed, qms.NCRStatusCancelled,
		},
	})
}

func (h *Handler) updateNCRStatus(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	status := qms.NormaliseStatus(r.PostFormValue("status"))
	actorID := currentUser(r)

	if _, err := h.service.UpdateNCRStatus(r.Context(), id, currentCompany(r), status, actorID); err != nil {
		if errors.Is(err, qms.ErrNCRNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Warn("update ncr status", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/ncrs/"+strconv.FormatInt(id, 10), "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/ncrs/"+strconv.FormatInt(id, 10), "success", "NCR status updated")
}

func (h *Handler) recordDisposition(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	actorID := currentUser(r)

	req := qms.RecordDispositionRequest{
		CompanyID:       currentCompany(r),
		NCRID:           id,
		DispositionType: strings.ToUpper(strings.TrimSpace(r.PostFormValue("disposition_type"))),
		Description:     strings.TrimSpace(r.PostFormValue("description")),
		ApprovedBy:      actorID,
		ActorID:         actorID,
	}
	if _, err := h.service.RecordDisposition(r.Context(), req); err != nil {
		if errors.Is(err, qms.ErrNCRNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Warn("record ncr disposition", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/ncrs/"+strconv.FormatInt(id, 10), "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/ncrs/"+strconv.FormatInt(id, 10), "success", "Disposition recorded")
}

// ============================================================================
// CAPAs
// ============================================================================

func (h *Handler) listCAPAs(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	filter := qms.ListCAPAsFilter{
		CompanyID:  companyID,
		SourceType: r.URL.Query().Get("source_type"),
		Priority:   r.URL.Query().Get("priority"),
		Limit:      50,
		Offset:     0,
	}
	if s := r.URL.Query().Get("status"); s != "" {
		status := qms.NormaliseStatus(s)
		filter.Status = &status
	}

	capas, err := h.service.ListCAPAs(r.Context(), filter)
	if err != nil {
		h.logger.Error("list capas", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/capas.html", "Corrective Actions (CAPA)", map[string]any{
		"CAPAs":      capas,
		"Filter":     filter,
		"Priorities": []string{"LOW", "MEDIUM", "HIGH", "CRITICAL"},
		"Statuses": []qms.Status{
			qms.CAPAStatusOpen, qms.CAPAStatusInProgress,
			qms.CAPAStatusVerifying, qms.CAPAStatusEffective, qms.CAPAStatusClosed,
		},
	})
}

func (h *Handler) newCAPAForm(w http.ResponseWriter, r *http.Request) {
	open, err := choices.NewService(h.pool).Documents(r.Context(), currentCompany(r), choices.NonConformance)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	// Opened from an NCR, the form names it.
	number := ""
	if id := parseInt64(r.URL.Query().Get("ncr_id")); id > 0 {
		if ncr, err := h.service.GetNCR(r.Context(), id, currentCompany(r)); err == nil {
			number = ncr.Number
		}
	}
	h.render(w, r, "pages/qms/capa_new.html", "New CAPA", map[string]any{
		"NCR": number, "Documents": open,
		"Priorities":       []string{"LOW", "MEDIUM", "HIGH", "CRITICAL"},
		"SourceTypes":      qms.CAPASourceTypes,
		"RootCauseMethods": []string{"FIVE_WHYS", "FISHBONE", "FAULT_TREE", "PARETO"},
	})
}

func (h *Handler) createCAPA(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actorID := currentUser(r)
	companyID := currentCompany(r)

	req := qms.CreateCAPARequest{
		CompanyID:       companyID,
		Title:           strings.TrimSpace(r.PostFormValue("title")),
		Description:     strings.TrimSpace(r.PostFormValue("description")),
		SourceType:      strings.ToUpper(strings.TrimSpace(r.PostFormValue("source_type"))),
		SourceReference: strings.TrimSpace(r.PostFormValue("source_reference")),
		Priority:        strings.ToUpper(strings.TrimSpace(r.PostFormValue("priority"))),
		OwnerID:         actorID,
		RootCauseMethod: strings.ToUpper(strings.TrimSpace(r.PostFormValue("root_cause_method"))),
		ActorID:         actorID,
	}
	var err error
	if req.TargetDate, err = optionalDate(r.PostFormValue("target_date")); err != nil {
		h.redirectWithFlash(w, r, "/qms/capas/new", "danger", qms.UserMessage(err))
		return
	}
	if number := strings.TrimSpace(r.PostFormValue("ncr")); number != "" {
		ncrID, _, _, err := choices.NewService(h.pool).Document(r.Context(), companyID, number, choices.NonConformance)
		if err != nil {
			h.redirectWithFlash(w, r, "/qms/capas/new", "danger", qms.UserMessage(err))
			return
		}
		req.NCRID = &ncrID
	}

	capa, err := h.service.CreateCAPA(r.Context(), req)
	if err != nil {
		h.logger.Warn("create capa", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/capas/new", "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/capas/"+strconv.FormatInt(capa.ID, 10), "success", "CAPA "+capa.Number+" created")
}

func (h *Handler) getCAPA(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	capa, err := h.service.GetCAPA(r.Context(), id, currentCompany(r))
	if err != nil {
		if errors.Is(err, qms.ErrCAPANotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get capa", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/capa_detail.html", "CAPA "+capa.Number, map[string]any{
		"CAPA": capa,
		// EFFECTIVE is set by the verify form, not the status form.
		"Statuses": []qms.Status{
			qms.CAPAStatusOpen, qms.CAPAStatusInProgress,
			qms.CAPAStatusVerifying, qms.CAPAStatusClosed,
		},
	})
}

func (h *Handler) updateCAPAStatus(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	status := qms.NormaliseStatus(r.PostFormValue("status"))
	actorID := currentUser(r)

	if _, err := h.service.UpdateCAPAStatus(r.Context(), id, currentCompany(r), status, actorID); err != nil {
		if errors.Is(err, qms.ErrCAPANotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Warn("update capa status", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/capas/"+strconv.FormatInt(id, 10), "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/capas/"+strconv.FormatInt(id, 10), "success", "CAPA status updated")
}

// verifyCAPA records the effectiveness verification of a VERIFYING CAPA
// (qms.capa.verify); the service refuses the CAPA owner.
func (h *Handler) verifyCAPA(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	result := r.PostFormValue("verification_result")

	if _, err := h.service.VerifyCAPA(r.Context(), id, currentCompany(r), currentUser(r), result); err != nil {
		if errors.Is(err, qms.ErrCAPANotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Warn("verify capa", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/capas/"+strconv.FormatInt(id, 10), "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/capas/"+strconv.FormatInt(id, 10), "success", "CAPA verified effective")
}

// ============================================================================
// Audits
// ============================================================================

func (h *Handler) listAudits(w http.ResponseWriter, r *http.Request) {
	companyID, query := currentCompany(r), r.URL.Query()
	status, kind, supplier := qms.Status(oneOf(query.Get("status"), auditStates)), oneOf(query.Get("type"), qms.AuditTypes), parseInt64(query.Get("supplier_id"))
	var only *qms.Status
	if status != "" {
		only = &status
	}
	suppliers, err := choices.NewService(h.pool).Suppliers(r.Context(), companyID)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	audits, err := h.service.ListAudits(r.Context(), companyID, only, kind, supplier, 200, 0)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/audits.html", "Audit mutu / Quality audits", map[string]any{"Audits": audits, "Types": qms.AuditTypes, "Type": kind, "States": auditStates, "Status": string(status),
		"Suppliers": suppliers, "Supplier": supplier, "Manages": h.may(r, shared.PermQMSAuditManage)})
}

var (
	auditStates    = []string{string(qms.AuditStatusPlanned), string(qms.AuditStatusInProgress), string(qms.AuditStatusCompleted), string(qms.AuditStatusReported), string(qms.AuditStatusClosed)}
	auditStandards = []string{"ISO9001", "ISO13485", "IATF16949", "AS9100", "CUSTOM"}
)

func (h *Handler) newAuditForm(w http.ResponseWriter, r *http.Request) {
	h.auditForm(w, r, map[string]string{"audit_type": oneOf(r.URL.Query().Get("type"), qms.AuditTypes)}, nil)
}

// auditForm shows the form with what was typed, if that was refused.
func (h *Handler) auditForm(w http.ResponseWriter, r *http.Request, form map[string]string, problem error) {
	suppliers, err := choices.NewService(h.pool).Suppliers(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	status, data := http.StatusOK, map[string]any{"Form": form, "Types": qms.AuditTypes, "Standards": auditStandards, "Suppliers": suppliers}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "create audit", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, qms.UserMessage(problem)
	}
	h.renderStatus(w, r, status, "audit_new", "Audit baru / New audit", data)
}

func (h *Handler) createAudit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	supplier := parseInt64(r.PostFormValue("supplier_id"))
	form := map[string]string{"supplier_id": strconv.FormatInt(supplier, 10)}
	for _, name := range []string{"title", "description", "audit_type", "standard", "scope", "planned_start", "planned_end"} {
		form[name] = strings.TrimSpace(r.PostForm.Get(name))
	}
	actorID := currentUser(r)
	req := qms.CreateAuditRequest{CompanyID: currentCompany(r), Title: form["title"], Description: form["description"], AuditType: strings.ToUpper(form["audit_type"]), Standard: form["standard"], Scope: form["scope"],
		SupplierID: supplier, LeadAuditorID: actorID, ActorID: actorID}
	var starts, ends error
	req.PlannedStart, starts = optionalDate(form["planned_start"])
	req.PlannedEnd, ends = optionalDate(form["planned_end"])
	if err := errors.Join(starts, ends); err != nil {
		h.auditForm(w, r, form, err)
		return
	}
	audit, err := h.service.CreateAudit(r.Context(), req)
	if err != nil {
		h.auditForm(w, r, form, err)
		return
	}
	h.redirectWithFlash(w, r, "/qms/audits/"+strconv.FormatInt(audit.ID, 10), "success", "Audit "+audit.Number+" dibuat / Audit "+audit.Number+" created")
}

func (h *Handler) getAudit(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	companyID := currentCompany(r)
	audit, err := h.service.GetAudit(r.Context(), id, companyID)
	if err != nil {
		if errors.Is(err, qms.ErrAuditNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get audit", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	findings, err := h.service.GetFindings(r.Context(), audit.ID, companyID)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	assets, err := h.assets(r.Context(), companyID)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/audit_detail.html", "Audit "+audit.Number, map[string]any{
		"Audit":             audit,
		"Findings":          findings,
		"Next":              qms.AuditStep(audit.Status),
		"Assets":            assets,
		"Manages":           h.may(r, shared.PermQMSAuditManage),
		"FindingCategories": []string{"MAJOR", "MINOR", "OBSERVATION", "OPPORTUNITY"},
		"RiskLevels":        []string{"HIGH", "MEDIUM", "LOW"},
	})
}

func (h *Handler) addFinding(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	actorID := currentUser(r)

	req := qms.CreateFindingRequest{
		CompanyID:   currentCompany(r),
		AuditID:     id,
		Category:    strings.ToUpper(strings.TrimSpace(r.PostFormValue("category"))),
		Clause:      strings.TrimSpace(r.PostFormValue("clause")),
		Description: strings.TrimSpace(r.PostFormValue("description")),
		Evidence:    strings.TrimSpace(r.PostFormValue("evidence")),
		Requirement: strings.TrimSpace(r.PostFormValue("requirement")),
		RiskLevel:   strings.ToUpper(strings.TrimSpace(r.PostFormValue("risk_level"))),
		ActorID:     actorID,
	}

	if _, err := h.service.AddFinding(r.Context(), req); err != nil {
		if errors.Is(err, qms.ErrAuditNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Warn("add finding", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/audits/"+strconv.FormatInt(id, 10), "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/audits/"+strconv.FormatInt(id, 10), "success", "Finding added")
}

// ============================================================================
// Supplier Quality
// ============================================================================

func (h *Handler) listSupplierQuality(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	var statusFilter *qms.Status
	if s := r.URL.Query().Get("status"); s != "" {
		st := qms.NormaliseStatus(s)
		statusFilter = &st
	}
	records, err := h.service.ListSupplierQuality(r.Context(), companyID, statusFilter, 50, 0)
	if err != nil {
		h.logger.Error("list supplier quality", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/supplier_quality.html", "Supplier Quality", map[string]any{
		"Records": records,
		"Statuses": []qms.Status{
			qms.SupplierStatusApproved, qms.SupplierStatusConditional,
			qms.SupplierStatusRejected, qms.SupplierStatusOnHold,
		},
	})
}

func (h *Handler) newSupplierQualityForm(w http.ResponseWriter, r *http.Request) {
	suppliers, err := choices.NewService(h.pool).Suppliers(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/supplier_quality_new.html", "New Supplier Quality Record", map[string]any{
		"Suppliers":  suppliers,
		"Statuses":   []string{"APPROVED", "CONDITIONAL", "REJECTED", "ON_HOLD"},
		"RiskLevels": []string{"LOW", "MEDIUM", "HIGH", "CRITICAL"},
	})
}

func (h *Handler) createSupplierQuality(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	actorID := currentUser(r)
	companyID := currentCompany(r)

	status := qms.NormaliseStatus(r.PostFormValue("status"))
	req := qms.CreateSupplierQualityRequest{
		CompanyID:     companyID,
		SupplierID:    parseInt64(r.PostFormValue("supplier_id")),
		Status:        status,
		QualityRating: parseFloat64(r.PostFormValue("quality_rating")),
		RiskLevel:     strings.ToUpper(strings.TrimSpace(r.PostFormValue("risk_level"))),
		Notes:         strings.TrimSpace(r.PostFormValue("notes")),
		ActorID:       actorID,
	}

	var approved, expires error
	req.ApprovedDate, approved = optionalDate(r.PostFormValue("approved_date"))
	req.ExpiryDate, expires = optionalDate(r.PostFormValue("expiry_date"))
	if err := errors.Join(approved, expires); err != nil {
		h.redirectWithFlash(w, r, "/qms/supplier-quality/new", "danger", qms.UserMessage(err))
		return
	}

	record, err := h.service.CreateSupplierQuality(r.Context(), req)
	if err != nil {
		h.logger.Warn("create supplier quality", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/supplier-quality/new", "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/supplier-quality/"+strconv.FormatInt(record.ID, 10), "success", "Supplier quality record created")
}

func (h *Handler) getSupplierQuality(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	record, err := h.service.GetSupplierQuality(r.Context(), id, currentCompany(r))
	if err != nil {
		if errors.Is(err, qms.ErrSupplierQualityNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("get supplier quality", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/supplier_quality_detail.html", "Supplier Quality Record", map[string]any{
		"Record": record,
	})
}

// ============================================================================
// Helpers
// ============================================================================

func (h *Handler) render(w http.ResponseWriter, r *http.Request, tpl, title string, data any) {
	sess := shared.SessionFromContext(r.Context())
	csrfToken, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	viewData := view.TemplateData{
		Title:       title,
		CSRFToken:   csrfToken,
		Flash:       flash,
		CurrentPath: r.URL.Path,
		Data:        data,
	}
	if err := h.templates.Render(w, tpl, viewData); err != nil && h.logger != nil {
		h.logger.Error("render qms template", slog.Any("error", err))
	}
}

func (h *Handler) redirectWithFlash(w http.ResponseWriter, r *http.Request, location, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func currentUser(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.User(), 10, 64)
	return id
}

func currentCompany(r *http.Request) int64 {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0
	}
	id, _ := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	return id
}

func parseInt64(value string) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

// parseFloat64 is 0 for a blank field and NaN for one that holds no number,
// which the validator refuses by the name of its rule.
func parseFloat64(value string) float64 {
	v, err := shared.ParseOptionalAmount(value)
	if err != nil {
		return math.NaN()
	}
	return v
}

// ============================================================================
// Customer Complaints
// ============================================================================

func (h *Handler) listComplaints(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	status := r.URL.Query().Get("status")
	severity := r.URL.Query().Get("severity")

	complaints, err := h.service.ListComplaints(r.Context(), companyID, status, severity, nil, 50, 0)
	if err != nil {
		h.logger.Error("list complaints", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/qms/complaints.html", "Customer Complaints", map[string]any{
		"Complaints": complaints,
		"Manages":    h.may(r, shared.PermQMSComplaintManage, shared.PermQMSAdmin),
	})
}

// ============================================================================
// Quality holds
// ============================================================================

// holdDocuments are the kinds of documents whose goods can be on hold.
var holdDocuments = map[string]string{choices.GoodsReceipt: qms.HoldModuleGRN, choices.WorkOrder: qms.HoldModuleWorkOrder}

// holdModules are the module filter options of the hold list.
var holdModules = []string{qms.HoldModuleWorkOrder, qms.HoldModuleGRN, qms.HoldModuleProduct, qms.HoldModuleInspection}

func (h *Handler) listHolds(w http.ResponseWriter, r *http.Request) {
	companyID := currentCompany(r)
	module := strings.TrimSpace(r.URL.Query().Get("module"))
	var referenceID *int64
	reference := strings.TrimSpace(r.URL.Query().Get("reference"))
	if reference != "" {
		id, _, kind, err := choices.NewService(h.pool).Document(r.Context(), companyID, reference, choices.GoodsReceipt, choices.WorkOrder)
		if err != nil {
			h.redirectWithFlash(w, r, "/qms/holds", "danger", qms.UserMessage(err))
			return
		}
		referenceID, module = &id, holdDocuments[kind]
	}
	holds, err := h.service.ListQualityHolds(r.Context(), companyID, module, referenceID)
	if err != nil {
		h.logger.Error("list quality holds", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	data := map[string]any{
		"Manages":   h.may(r, shared.PermQMSHoldManage),
		"Holds":     holds,
		"Modules":   holdModules,
		"Module":    qms.NormaliseHoldModule(module),
		"Reference": reference,
		"Form":      r.URL.Query(),
	}
	if data["Manages"] == true {
		offers := choices.NewService(h.pool)
		documents, err := offers.Inspectable(r.Context(), companyID)
		if err == nil {
			data["Documents"] = documents
			data["Products"], err = offers.Products(r.Context(), companyID)
		}
		if err == nil {
			data["Warehouses"], err = offers.Warehouses(r.Context(), companyID)
		}
		if err != nil {
			h.failed(w, r, err, nil)
			return
		}
	}
	h.render(w, r, "pages/qms/holds.html", "Quality Holds", data)
}

// placeHold puts goods on hold that somebody names: those of a receipt or a work order, or a product, one lot of it, or
// what is in one warehouse. A form with a mistake comes back as it was.
func (h *Handler) placeHold(w http.ResponseWriter, r *http.Request) {
	req, err := h.holdFromForm(r)
	if err == nil {
		_, err = h.service.CreateQualityHold(r.Context(), req)
	}
	if err != nil {
		h.logger.Warn("place quality hold", slog.Any("error", err))
		typed := url.Values{}
		for _, field := range []string{"document", "product", "warehouse_id", "lot", "reason"} {
			typed.Set(field, r.PostFormValue(field))
		}
		h.redirectWithFlash(w, r, "/qms/holds?"+typed.Encode(), "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/holds", "success", "Barang ditahan / The goods are on hold")
}

func (h *Handler) holdFromForm(r *http.Request) (qms.CreateQualityHoldRequest, error) {
	req := qms.CreateQualityHoldRequest{CompanyID: currentCompany(r), ActorID: currentUser(r), Reason: strings.TrimSpace(r.PostFormValue("reason"))}
	document, product, lot := strings.TrimSpace(r.PostFormValue("document")), strings.TrimSpace(r.PostFormValue("product")), strings.TrimSpace(r.PostFormValue("lot"))
	warehouse := parseInt64(r.PostFormValue("warehouse_id"))
	offers := choices.NewService(h.pool)
	switch {
	case req.Reason == "" || utf8.RuneCountInString(req.Reason) > 500:
		return req, shared.NewValidationError("", "Tulis alasannya, paling banyak 500 huruf / Write the reason, at most 500 characters")
	case (document == "") == (product == ""):
		return req, shared.NewValidationError("", "Sebut dokumen atau produk, salah satu / Name a document or a product, one of them")
	case document != "":
		if lot != "" || warehouse > 0 {
			return req, shared.NewValidationError("", "Lot dan gudang hanya untuk produk / A lot and a warehouse are for a product only")
		}
		id, _, kind, err := offers.Document(r.Context(), req.CompanyID, document, choices.GoodsReceipt, choices.WorkOrder)
		req.ReferenceModule, req.ReferenceID = holdDocuments[kind], id
		return req, err
	}
	found, err := offers.Find(r.Context(), req.CompanyID, []string{product})
	if err != nil {
		return req, err
	}
	named, ok := found[product]
	if !ok {
		return req, qms.ErrProductNotFound
	}
	req.ReferenceModule, req.ReferenceID = qms.HoldModuleProduct, named.ID
	if warehouse > 0 {
		req.WarehouseID = &warehouse
	}
	if lot != "" {
		id, err := h.service.LotToHold(r.Context(), req.CompanyID, named.ID, warehouse, lot)
		if err != nil {
			return req, err
		}
		req.LotID = &id
	}
	return req, nil
}

// releaseHold releases an ACTIVE hold of the active company
// (qms.hold.manage). An unknown, foreign or already released hold is a 404.
func (h *Handler) releaseHold(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	if id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := h.service.ReleaseQualityHold(r.Context(), id, currentCompany(r), currentUser(r)); err != nil {
		if errors.Is(err, qms.ErrHoldNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Warn("release quality hold", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/qms/holds", "danger", qms.UserMessage(err))
		return
	}
	h.redirectWithFlash(w, r, "/qms/holds", "success", "Quality hold #"+strconv.FormatInt(id, 10)+" released")
}

// CalibrationRequestedPayload defines the payload for qms.calibration.required
type CalibrationRequestedPayload struct {
	FindingID int64 `json:"finding_id"`
	AssetID   int64 `json:"asset_id"`
	ActorID   int64 `json:"actor_id"`
}

func (h *Handler) requestCalibration(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	findingID, err := strconv.ParseInt(chi.URLParam(r, "findingID"), 10, 64)
	if err != nil {
		http.Error(w, "invalid finding id", http.StatusBadRequest)
		return
	}
	auditID := chi.URLParam(r, "id")

	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}

	// The audit and the finding must both belong to the session company, and
	// the finding to that audit, before anything is published.
	companyID := currentCompany(r)
	audit, err := h.service.GetAudit(ctx, parseInt64(auditID), companyID)
	if err != nil {
		if errors.Is(err, qms.ErrAuditNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("load audit for calibration", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	finding, err := h.service.GetFinding(ctx, findingID, companyID)
	if err != nil || finding.AuditID != audit.ID {
		if err == nil || errors.Is(err, qms.ErrFindingNotFound) {
			http.NotFound(w, r)
			return
		}
		h.logger.Error("load finding for calibration", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}

	assetID, err := strconv.ParseInt(r.FormValue("asset_id"), 10, 64)
	if err != nil {
		h.redirectWithFlash(w, r, "/qms/audits/"+auditID, "danger", "Asset ID is required for calibration.")
		return
	}

	session := shared.SessionFromContext(ctx)
	actorID := parseInt64(session.User())

	_, err = h.outbox.InsertEvent(ctx, outbox.PublishRequest{
		CompanyID:     companyID,
		CorrelationID: uuid.New(),
		EventType:     "qms.calibration.required",
		AggregateType: "qms_audit_finding",
		AggregateID:   findingID,
		Payload: CalibrationRequestedPayload{
			FindingID: findingID,
			AssetID:   assetID,
			ActorID:   actorID,
		},
	})

	if err != nil {
		h.logger.Error("failed to publish calibration event", slog.Any("err", err))
		h.redirectWithFlash(w, r, "/qms/audits/"+auditID, "danger", "Failed to request calibration.")
		return
	}

	h.redirectWithFlash(w, r, "/qms/audits/"+auditID, "success", "Calibration requested in CMMS.")
}

// ============================================================================
// Advanced QMS (SPC, ATE, LIMS)
// ============================================================================

// jsonServiceError answers a service error on the JSON routes: 404 for the
// listed not-found sentinels; 400 for a validation error (its message) and
// for values Postgres refuses as out of range or malformed (SQLSTATE 22003
// numeric_value_out_of_range, 22P02 invalid_text_representation); 500
// otherwise, with the shared safe message.
func jsonServiceError(w http.ResponseWriter, err error, notFound ...error) {
	for _, sentinel := range notFound {
		if errors.Is(err, sentinel) {
			shared.JSONErrorFrom(w, http.StatusNotFound, err)
			return
		}
	}
	if errors.Is(err, shared.ErrValidation) {
		shared.JSONError(w, http.StatusBadRequest, qms.UserMessage(err))
		return
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "22003" || pgErr.Code == "22P02") {
		shared.JSONErrorFrom(w, http.StatusBadRequest, shared.ErrInvalidInput)
		return
	}
	shared.JSONErrorFrom(w, http.StatusInternalServerError, err)
}

func (h *Handler) createSPCControlChart(w http.ResponseWriter, r *http.Request) {
	var in qms.SPCChart
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	created, err := h.service.CreateSPCChart(r.Context(), in, currentUser(r))
	if err != nil {
		jsonServiceError(w, err)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) recordSPCDataPoint(w http.ResponseWriter, r *http.Request) {
	var in qms.SPCSample
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.OperatorID = currentUser(r)
	created, err := h.service.RecordSPCSample(r.Context(), currentCompany(r), in)
	if err != nil {
		jsonServiceError(w, err, qms.ErrSPCChartNotFound)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) processATEResult(w http.ResponseWriter, r *http.Request) {
	var in qms.ATETestResult
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	created, err := h.service.RecordATETestResult(r.Context(), in, currentUser(r))
	if err != nil {
		jsonServiceError(w, err, qms.ErrATENotFound)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) createLIMSSample(w http.ResponseWriter, r *http.Request) {
	var in qms.LabSample
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.CompanyID = currentCompany(r)
	in.CollectedBy = currentUser(r)
	created, err := h.service.LogLabSample(r.Context(), in)
	if err != nil {
		jsonServiceError(w, err)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}

func (h *Handler) recordLIMSResult(w http.ResponseWriter, r *http.Request) {
	var in qms.LabTest
	if err := shared.DecodeJSON(r, &in); err != nil {
		shared.JSONErrorFrom(w, http.StatusBadRequest, err)
		return
	}
	in.TestedBy = currentUser(r)
	created, err := h.service.RecordLabTest(r.Context(), currentCompany(r), in)
	if err != nil {
		jsonServiceError(w, err, qms.ErrLabSampleNotFound)
		return
	}
	shared.JSONResponse(w, http.StatusCreated, created)
}
