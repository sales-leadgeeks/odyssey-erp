package mrp

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// errDecisionFile is for a file that cannot be read.
var errDecisionFile = refuse("Berkas tidak dapat dibaca, atau lebih besar dari 10 MB / The file cannot be read, or is larger than 10 MB")

// evidenceOf reads what a form adds as evidence.
func evidenceOf(r *http.Request) (Evidence, error) {
	e := Evidence{Reference: r.PostFormValue("reference")}
	if r.MultipartForm == nil {
		return e, nil
	}
	file, header, err := r.FormFile("file")
	if errors.Is(err, http.ErrMissingFile) {
		return e, nil
	}
	if err != nil {
		return e, errDecisionFile
	}
	defer func() { _ = file.Close() }()
	e.FileName = shared.CleanText(header.Filename, 200)
	if e.Content, err = io.ReadAll(io.LimitReader(file, MaxEvidence+1)); err != nil {
		return e, errDecisionFile
	}
	return e, nil
}

// decisionRequest reads the form and says who sends it; false if it has been answered.
func (h *Handler) decisionRequest(w http.ResponseWriter, r *http.Request) (user, company, id int64, ok bool) {
	user, company, ok = ids(r)
	if !ok || h.templates == nil || h.pool == nil {
		shared.WriteHTTPError(w, map[bool]int{true: http.StatusServiceUnavailable, false: http.StatusUnauthorized}[ok], "")
		return 0, 0, 0, false
	}
	if r.Method == http.MethodPost {
		if err := r.ParseMultipartForm(MaxEvidence); err != nil && !errors.Is(err, http.ErrNotMultipart) {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return 0, 0, 0, false
		}
	}
	return user, company, number(chi.URLParam(r, "id")), true
}

// show renders a page about decisions, with the reason if something was refused.
func (h *Handler) show(w http.ResponseWriter, r *http.Request, template, title string, data map[string]any, refused error) {
	status := http.StatusOK
	if refused != nil {
		status, data["Error"] = http.StatusBadRequest, decisionMessage(refused)
	}
	if err := h.templates.RenderStatus(w, template, view.TemplateData{Title: title, CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}, status); err != nil {
		slog.ErrorContext(r.Context(), "render mrp page", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
}

// Ask says for which events somebody may ask for the decision: those that they may bring about.
func (c can) Ask() map[string]bool {
	return map[string]bool{EventBOMApprove: c.Manage, EventOrderRelease: c.Plan, EventOrderReceive: c.Produce, EventOrderClose: c.Manage}
}

func decisionMessage(err error) string {
	var gate *ComplianceGateError
	if errors.As(err, &gate) {
		return gate.Message
	}
	return shared.UserMessage(err)
}

// failed answers what is not the fault of whoever asked, or not there; false if err is a refusal to be shown.
func (h *Handler) failed(w http.ResponseWriter, r *http.Request, err error) bool {
	var gate *ComplianceGateError
	switch {
	case errors.Is(err, ErrNotFound):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
	case errors.Is(err, ErrInvalidState), errors.As(err, &gate):
		return false
	default:
		slog.ErrorContext(r.Context(), "mrp decision", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
	return true
}

func (h *Handler) decisionsPage(w http.ResponseWriter, r *http.Request) {
	if _, _, _, ok := h.decisionRequest(w, r); ok {
		q := r.URL.Query()
		h.showDecisions(w, r, AskInput{Event: q.Get("event"), Record: q.Get("record")}, nil)
	}
}

func (h *Handler) showDecisions(w http.ResponseWriter, r *http.Request, typed AskInput, refused error) {
	user, company, _ := ids(r)
	page := max(int(number(r.URL.Query().Get("page"))), 1)
	all := r.URL.Query().Get("all") != ""
	list, more, err := h.decisions.List(r.Context(), company, user, !all, page)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	policies, err := h.decisions.Policies(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	var askable []DecisionPolicy
	may := h.can(r).Ask()
	for _, p := range policies {
		if p.Active && may[p.Code] {
			askable = append(askable, p)
		}
	}
	h.show(w, r, "pages/mrp/governance/decisions.html", "Keputusan / Decisions", map[string]any{"Decisions": list, "More": more, "Page": page, "All": all, "Askable": askable, "Typed": typed,
		"Gated": slices.ContainsFunc(policies, func(p DecisionPolicy) bool { return p.Active }), "CanSetPolicy": h.hasPermission(r, permPolicy)}, refused)
}

func (h *Handler) decisionPage(w http.ResponseWriter, r *http.Request) {
	if user, company, id, ok := h.decisionRequest(w, r); ok {
		h.showDecision(w, r, user, company, id, nil)
	}
}

func (h *Handler) showDecision(w http.ResponseWriter, r *http.Request, user, company, id int64, refused error) {
	d, whyNot, err := h.decisions.Get(r.Context(), company, user, id)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	data := map[string]any{"D": d, "Open": d.Status == "OPEN", "Reason": r.PostFormValue("reason"), "Reference": r.PostFormValue("reference")}
	if whyNot != nil {
		data["WhyNot"] = shared.UserMessage(whyNot)
	}
	may := h.hasPermission(r, permissionQualityApprove)
	data["CanVote"] = whyNot == nil && may
	data["CanAdd"] = d.Status == "OPEN" && (d.AskedBy == user || whyNot == nil && may)
	data["CanWithdraw"] = d.Status == "OPEN" && (d.AskedBy == user || h.hasPermission(r, permManage))
	data["Link"] = "/mrp/work-orders/" + fmt.Sprint(d.RecordID) + "/dispatch"
	if d.Event == EventBOMApprove {
		var product int64
		if err := h.pool.QueryRow(r.Context(), `SELECT product_id FROM mrp_boms WHERE id=$1 AND company_id=$2`, d.RecordID, company).Scan(&product); err != nil {
			h.failed(w, r, missing(err))
			return
		}
		data["Link"] = recipePage(product)
	}
	h.show(w, r, "pages/mrp/governance/decision.html", "Keputusan / Decision", data, refused)
}

// done goes to the page of a decision after something was done with it, or shows it with the reason why not.
func (h *Handler) done(w http.ResponseWriter, r *http.Request, user, company, id int64, message string, err error) {
	switch {
	case err == nil:
		shared.SessionFromContext(r.Context()).AddFlash(shared.FlashMessage{Kind: "success", Message: message})
		http.Redirect(w, r, fmt.Sprintf("/mrp/decisions/%d", id), http.StatusSeeOther)
	case !h.failed(w, r, err):
		h.showDecision(w, r, user, company, id, err)
	}
}

func (h *Handler) askDecision(w http.ResponseWriter, r *http.Request) {
	user, company, _, ok := h.decisionRequest(w, r)
	if !ok {
		return
	}
	in := AskInput{CompanyID: company, UserID: user, Event: r.PostFormValue("event"), Record: r.PostFormValue("record"), Note: r.PostFormValue("note")}
	if _, known := decisionEvent(in.Event); known && !h.can(r).Ask()[in.Event] {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	var id int64
	var err error
	if in.Evidence, err = evidenceOf(r); err == nil {
		id, err = h.decisions.Ask(r.Context(), in)
	}
	if err != nil {
		if !h.failed(w, r, err) {
			in.Evidence.Content = nil
			h.showDecisions(w, r, in, err)
		}
		return
	}
	h.done(w, r, user, company, id, "Keputusan diminta / The decision was asked for", nil)
}

func (h *Handler) addEvidence(w http.ResponseWriter, r *http.Request) {
	user, company, id, ok := h.decisionRequest(w, r)
	if !ok {
		return
	}
	evidence, err := evidenceOf(r)
	if err == nil {
		err = h.decisions.AddEvidence(r.Context(), company, user, id, evidence)
	}
	h.done(w, r, user, company, id, "Bukti disimpan / The evidence was saved", err)
}

func (h *Handler) withdrawDecision(w http.ResponseWriter, r *http.Request) {
	user, company, id, ok := h.decisionRequest(w, r)
	if !ok {
		return
	}
	h.done(w, r, user, company, id, "Permintaan ditarik kembali / The request was taken back", h.decisions.Withdraw(r.Context(), company, user, id, h.hasPermission(r, permManage)))
}

func (h *Handler) vote(w http.ResponseWriter, r *http.Request) {
	user, company, id, ok := h.decisionRequest(w, r)
	if !ok {
		return
	}
	in := VoteInput{CompanyID: company, UserID: user, DecisionID: id, Step: int(number(r.PostFormValue("step"))), Reason: r.PostFormValue("reason"), Token: r.PostFormValue("reauth_token")}
	var err error
	switch r.PostFormValue("outcome") {
	case "approve":
		in.Approve = true
	case "refuse":
	default:
		err = refuse("Pilih setuju atau tolak / Choose to approve or to refuse")
	}
	if err == nil {
		in.Evidence, err = evidenceOf(r)
	}
	message := "Ditolak / It was refused"
	if err == nil {
		var d Decision
		d, err = h.decisions.Vote(r.Context(), in)
		if d.Status == "APPROVED" {
			message = "Disetujui; produksi dapat berlanjut / Approved; production can go on"
		} else if in.Approve {
			message = "Langkah ini disetujui; langkah berikutnya menunggu / This step was approved; the next one waits"
		}
	}
	h.done(w, r, user, company, id, message, err)
}

func (h *Handler) evidenceFile(w http.ResponseWriter, r *http.Request) {
	_, company, id, ok := h.decisionRequest(w, r)
	if !ok {
		return
	}
	file, contentType, err := h.decisions.File(r.Context(), company, id, number(chi.URLParam(r, "evidenceID")))
	if err != nil {
		h.failed(w, r, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": file.FileName}))
	_, _ = w.Write(file.Content)
}

// policyForm is a policy as the page shows it: with room for more steps.
type policyForm struct {
	DecisionPolicy
	Slots  []policySlot
	Others []policyRole
}

type policySlot struct {
	DecisionStep
	Number int
	Offers []policyRole
}

func (h *Handler) decisionPoliciesPage(w http.ResponseWriter, r *http.Request) {
	if _, _, _, ok := h.decisionRequest(w, r); ok {
		h.showDecisionPolicies(w, r, r.URL.Query().Get("event"), nil, nil)
	}
}

func (h *Handler) showDecisionPolicies(w http.ResponseWriter, r *http.Request, event string, typed *DecisionPolicy, refused error) {
	_, company, _ := ids(r)
	policies, err := h.decisions.Policies(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	signatures, err := h.compliance.ListControlledRecordPolicies(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	names, err := h.compliance.RoleNames(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	data := map[string]any{"Policies": policies, "Signatures": signatures, "RecordTypes": governanceRecordTypes}
	if i := slices.IndexFunc(policies, func(p DecisionPolicy) bool { return p.Code == event }); i >= 0 {
		form := policyForm{DecisionPolicy: policies[i]}
		if typed != nil {
			form.DecisionPolicy = *typed
			form.DecisionEvent = policies[i].DecisionEvent
		}
		offer := func(chosen []string) (list []policyRole) {
			for _, name := range names {
				list = append(list, policyRole{name, slices.Contains(chosen, name)})
			}
			return list
		}
		for n := range maxDecisionSteps {
			slot := policySlot{Number: n + 1, DecisionStep: DecisionStep{Evidence: EvidenceNone}}
			if n < len(form.Steps) {
				slot.DecisionStep = form.Steps[n]
			}
			slot.Offers = offer(slot.Roles)
			form.Slots = append(form.Slots, slot)
		}
		form.Others = offer(form.OtherRoles)
		data["Form"] = form
	}
	h.show(w, r, "pages/mrp/governance/decision_policies.html", "Kebijakan keputusan / Decision policies", data, refused)
}

func (h *Handler) saveDecisionPolicy(w http.ResponseWriter, r *http.Request) {
	user, company, _, ok := h.decisionRequest(w, r)
	if !ok {
		return
	}
	policy := DecisionPolicy{DecisionEvent: DecisionEvent{Code: r.PostFormValue("event")}, Active: yes(r.PostFormValue("active")), Seen: r.PostFormValue("seen"),
		DecisionRule: DecisionRule{Name: strings.TrimSpace(r.PostFormValue("name")), OnTimeout: r.PostFormValue("on_timeout"), OtherRoles: r.PostForm["other_role"]}}
	hours, errHours := amount(r.PostFormValue("timeout_hours"))
	days, errDays := amount(r.PostFormValue("retention_days"))
	policy.TimeoutHours, policy.RetentionDays = int(hours), int(days)
	for i, name := range r.PostForm["step_name"] {
		step := DecisionStep{Name: strings.TrimSpace(name), Roles: r.PostForm[fmt.Sprintf("step_role_%d", i+1)]}
		if i < len(r.PostForm["step_evidence"]) {
			step.Evidence = r.PostForm["step_evidence"][i]
		}
		if step.Name != "" || len(step.Roles) > 0 {
			policy.Steps = append(policy.Steps, step)
		}
	}
	err := errors.Join(errHours, errDays)
	if err == nil && (hours != float64(policy.TimeoutHours) || days != float64(policy.RetentionDays)) {
		err = refuse("Tulis jam dan hari sebagai bilangan bulat / Write hours and days as whole numbers")
	}
	if err == nil {
		err = h.decisions.SavePolicy(r.Context(), company, user, policy)
	}
	if err != nil {
		if !h.failed(w, r, err) {
			h.showDecisionPolicies(w, r, policy.Code, &policy, err)
		}
		return
	}
	shared.SessionFromContext(r.Context()).AddFlash(shared.FlashMessage{Kind: "success", Message: "Kebijakan disimpan / The policy was saved"})
	http.Redirect(w, r, "/mrp/decision-policies", http.StatusSeeOther)
}
