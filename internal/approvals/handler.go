package approvals

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	pool      *pgxpool.Pool
}

func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, rbacMW rbac.Middleware, pool *pgxpool.Pool) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, rbac: rbacMW, pool: pool}
}
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermApprovalsInbox))
		r.Get("/", h.inbox)
		r.Post("/{id}/approve", h.approve)
		r.Post("/{id}/reject", h.reject)
	})
	r.Route("/policies", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermApprovalsPolicyAdmin))
		r.Get("/", h.policies)
		r.Post("/", h.createPolicy)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermApprovalsDelegate))
		r.Post("/delegations", h.createDelegation)
	})
}
func userID(r *http.Request) int64 {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0
	}
	id, _ := strconv.ParseInt(s.User(), 10, 64)
	return id
}
func (h *Handler) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	s := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), s)
	var flash *shared.FlashMessage
	if s != nil {
		flash = s.PopFlash()
	}
	if err := h.templates.Render(w, name, view.TemplateData{Title: title, CurrentPath: r.URL.Path, CSRFToken: token, Flash: flash, Data: data}); err != nil {
		http.Error(w, http.StatusText(500), 500)
	}
}
func flashRedirect(w http.ResponseWriter, r *http.Request, path, kind, msg string) {
	if s := shared.SessionFromContext(r.Context()); s != nil {
		s.AddFlash(shared.FlashMessage{Kind: kind, Message: msg})
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}
func (h *Handler) inbox(w http.ResponseWriter, r *http.Request) {
	items, err := h.service.Inbox(r.Context(), userID(r))
	if err != nil {
		h.logger.Error("list approvals", slog.Any("error", err))
	}
	data := map[string]any{"Assignments": items, "Failed": err != nil}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("approval permissions", slog.Any("error", err))
	}
	data["SeesPolicies"] = slices.Contains(granted, shared.PermApprovalsPolicyAdmin)
	if slices.Contains(granted, shared.PermApprovalsDelegate) {
		delegations, err := h.service.Delegations(r.Context(), userID(r))
		users, _, err2 := h.loadOptions(r)
		if err := errors.Join(err, err2); err != nil {
			h.logger.Error("list delegations", slog.Any("error", err))
		} else {
			me := userID(r)
			data["Delegates"], data["Delegations"] = true, delegations
			data["Users"], data["Modules"] = slices.DeleteFunc(users, func(o option) bool { return o.ID == me }), h.service.Modules()
		}
	}
	h.render(w, r, "pages/approvals/inbox.html", "Persetujuan saya / My approvals", data)
}
func (h *Handler) decide(w http.ResponseWriter, r *http.Request, decision string) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err == nil {
		_, err = h.service.Decide(r.Context(), id, userID(r), decision, r.PostFormValue("note"))
	}
	if err != nil {
		var finErr *FinalizeError
		if errors.As(err, &finErr) {
			// The decision is committed; only applying the result failed.
			if h.logger != nil {
				h.logger.Error("approval finalizer failed after decision", slog.Any("error", finErr.Err))
			}
			flashRedirect(w, r, "/approvals", "error", finalizeFailureMessage(decision, finErr.Err))
			return
		}
		flashRedirect(w, r, "/approvals", "error", h.decisionErrorMessage(err))
		return
	}
	flashRedirect(w, r, "/approvals", "success", "Approval decision recorded")
}

// decisionErrorMessage tells users what they can cause themselves, such as a
// double click or a late second approver; the cause of anything else is logged.
func (h *Handler) decisionErrorMessage(err error) string {
	if errors.Is(err, pgx.ErrNoRows) {
		return "Permintaan tidak ditemukan / The request was not found"
	}
	if h.logger != nil {
		h.logger.Warn("approval decision refused", slog.Any("error", err))
	}
	return shared.UserSafeMessage(err)
}

const genericFinalizeReason = "an unexpected error occurred"

// finalizeFailureMessage builds the flash shown when the decision committed
// but the module finalizer failed. The finalizer's text is shown only when it
// is a plain "hr: " or registered user-safe error; wrapped errors (which may carry database
// or internal detail) and everything else get a generic reason.
func finalizeFailureMessage(decision string, err error) string {
	verb := "Approved"
	if decision == DecisionReject {
		verb = "Rejected"
	}
	return verb + ", but applying the result failed: " + safeFinalizeReason(err) + ". Repeat it from your approvals, or from the request page of HR."
}

// safeFinalizeReason walks the wrap chain and returns the first plain
// "hr: " sentinel message, so a sentinel wrapped with extra context (for
// example ErrPayrollAwaitingApproval) is still shown.
func safeFinalizeReason(err error) string {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if reason, ok := plainHRReason(e); ok {
			return reason
		}
	}
	if known := shared.UserSafeMessage(err); known != shared.UserSafeMessage(errUnknown) {
		return known
	}
	return genericFinalizeReason
}

var errUnknown = errors.New("approvals: unknown")

func plainHRReason(err error) (string, bool) {
	msg := strings.TrimSpace(err.Error())
	const prefix = "hr: "
	if !strings.HasPrefix(msg, prefix) || len(msg) > 200 || strings.ContainsAny(msg, "\r\n") {
		return "", false
	}
	reason := strings.TrimRight(strings.TrimPrefix(msg, prefix), ". ")
	if reason == "" || strings.Contains(reason, ": ") {
		return "", false
	}
	return reason, true
}
func (h *Handler) approve(w http.ResponseWriter, r *http.Request) { h.decide(w, r, DecisionApprove) }
func (h *Handler) reject(w http.ResponseWriter, r *http.Request)  { h.decide(w, r, DecisionReject) }

type option = Person

// loadOptions lists the people and roles a policy of the company can name.
func (h *Handler) loadOptions(r *http.Request) (users, roles []option, err error) {
	if h.pool == nil {
		return nil, nil, nil
	}
	if users, err = h.service.Staff(r.Context(), companyID(r)); err != nil {
		return nil, nil, err
	}
	rows, err := h.pool.Query(r.Context(), `SELECT id,name FROM roles ORDER BY name,id`)
	if err != nil {
		return nil, nil, err
	}
	roles, err = pgx.CollectRows(rows, pgx.RowToStructByPos[option])
	return users, roles, err
}

func (h *Handler) policies(w http.ResponseWriter, r *http.Request) {
	items, err := h.service.Policies(r.Context(), companyID(r))
	var users, roles []option
	if err == nil {
		users, roles, err = h.loadOptions(r)
	}
	var stuck []Request
	if err == nil {
		stuck, err = h.service.Stuck(r.Context(), companyID(r))
	}
	if err != nil {
		h.logger.Error("list approval policies", slog.Any("error", err))
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/approvals/policies.html", "Kebijakan persetujuan / Approval policies", map[string]any{"Stuck": stuck, "Me": userID(r), "Policies": items, "Users": users, "Roles": roles, "Modules": h.service.Modules(), "Shared": mdshared.ScopeFrom(r.Context()).Shared})
}
func companyID(r *http.Request) int64 {
	id, _ := shared.CompanyIDFromContext(r.Context())
	return id
}
func parseOptionalInt(v string) *int64 {
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil || id <= 0 {
		return nil
	}
	return &id
}

// createPolicy stores a new policy, or switches the one named by policy_id. Its
// steps are not edited: requests refer to those they were made under. With request_id it names who decides a request
// that nobody can decide any more.
func (h *Handler) createPolicy(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	company := companyID(r)
	if request := parseOptionalInt(r.PostFormValue("request_id")); request != nil {
		standIn, _ := strconv.ParseInt(r.PostFormValue("stand_in"), 10, 64)
		if err := h.service.NameStandIn(r.Context(), company, *request, standIn, userID(r), r.PostFormValue("reason")); err != nil {
			h.logger.Warn("name a stand-in", slog.Int64("request_id", *request), slog.Any("error", err))
			flashRedirect(w, r, "/approvals/policies", "error", shared.UserMessage(err))
			return
		}
		flashRedirect(w, r, "/approvals/policies", "success", "Permintaan itu menunggu keputusannya sekarang / The request waits for their decision now")
		return
	}
	if policy := parseOptionalInt(r.PostFormValue("policy_id")); policy != nil {
		change := PolicyChange{PolicyID: *policy, Active: formSwitch(r, "active"), AllowRequester: formSwitch(r, "allow_requester")}
		if err := h.service.SetPolicy(r.Context(), company, mdshared.ScopeFrom(r.Context()).Shared, change); err != nil {
			flashRedirect(w, r, "/approvals/policies", "error", shared.UserSafeMessage(err))
			return
		}
		flashRedirect(w, r, "/approvals/policies", "success", "Kebijakan disimpan / Policy saved")
		return
	}
	in, err := policyFromForm(r, company)
	if err == nil {
		_, err = h.service.CreatePolicy(r.Context(), in)
	}
	if err != nil {
		h.logger.Warn("create approval policy", slog.Any("error", err))
		flashRedirect(w, r, "/approvals/policies", "error", shared.UserSafeMessage(err))
		return
	}
	flashRedirect(w, r, "/approvals/policies", "success", "Kebijakan dibuat / Policy created")
}

// formSwitch reads a field that is true, false or left out.
func formSwitch(r *http.Request, name string) *bool {
	value, err := strconv.ParseBool(r.PostFormValue(name))
	if err != nil {
		return nil
	}
	return &value
}

func policyFromForm(r *http.Request, company int64) (CreatePolicyInput, error) {
	in := CreatePolicyInput{Name: r.PostFormValue("name"), Module: r.PostFormValue("module"), CompanyID: &company, CreatedBy: userID(r), AllowRequester: r.PostFormValue("allow_requester") == "true"}
	var err error
	if in.MinAmount, err = shared.ParseOptionalMoney(r.PostFormValue("min_amount")); err != nil {
		return in, err
	}
	if text := r.PostFormValue("max_amount"); strings.TrimSpace(text) != "" {
		limit, err := shared.ParseMoney(text)
		if err != nil {
			return in, err
		}
		in.MaxAmount = &limit
	}
	field := func(name string, i int) string {
		if values := r.PostForm[name]; i < len(values) {
			return strings.TrimSpace(values[i])
		}
		return ""
	}
	for i, name := range r.PostForm["step_name"] {
		if strings.TrimSpace(name) == "" {
			continue
		}
		step := PolicyStep{Order: len(in.Steps) + 1, Name: strings.TrimSpace(name), RequiredApprovals: 1}
		switch field("approver_kind", i) {
		case "manager":
			step.ApproverManager = true
		case "role":
			step.ApproverRoleID = parseOptionalInt(field("approver_role_id", i))
		default:
			step.ApproverUserID = parseOptionalInt(field("approver_user_id", i))
		}
		for name, target := range map[string]func(int){
			"required_approvals": func(n int) { step.RequiredApprovals = n },
			"escalation_hours":   func(n int) { step.EscalationHours = &n },
		} {
			text := field(name, i)
			if text == "" {
				continue
			}
			n, err := strconv.Atoi(text)
			if err != nil || n < 1 || n > 10000 {
				return in, ErrInvalid
			}
			target(n)
		}
		in.Steps = append(in.Steps, step)
	}
	return in, nil
}

// createDelegation lets somebody else decide for a while, or ends the delegation that
// delegation_id names.
func (h *Handler) createDelegation(w http.ResponseWriter, r *http.Request) {
	if id := parseOptionalInt(r.PostFormValue("delegation_id")); id != nil {
		if err := h.service.EndDelegation(r.Context(), userID(r), companyID(r), *id); err != nil {
			h.logger.Error("end delegation", slog.Any("error", err))
			flashRedirect(w, r, "/approvals", "error", shared.UserSafeMessage(err))
			return
		}
		flashRedirect(w, r, "/approvals", "success", "Delegasi diakhiri / The delegation was ended")
		return
	}
	start := time.Now()
	end, err := time.ParseInLocation("2006-01-02", r.FormValue("ends_at"), shared.BusinessLocation)
	delegate := parseOptionalInt(r.FormValue("delegate_id"))
	if err == nil && delegate != nil {
		err = h.service.Delegate(r.Context(), DelegationInput{DelegatorID: userID(r), DelegateID: *delegate, Module: r.FormValue("module"), StartsAt: start, EndsAt: end.Add(24*time.Hour - time.Nanosecond), CompanyID: companyID(r)})
	} else if err == nil {
		err = ErrInvalid
	}
	if err != nil {
		h.logger.Warn("create delegation", slog.Any("error", err))
		flashRedirect(w, r, "/approvals", "error", "Pilih orang lain dan tanggal mulai hari ini / Choose another person and a date from today on")
		return
	}
	flashRedirect(w, r, "/approvals", "success", "Delegasi dibuat / Delegation created")
}
