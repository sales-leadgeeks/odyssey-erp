package mrp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

func (h *Handler) signControlledRecord(w http.ResponseWriter, r *http.Request) {
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in struct {
		SignatureInput
		Reason string `json:"reason,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	if in.ReauthToken == "" {
		in.ReauthToken = in.ReauthenticationEvidence
	}
	req := submitDecisionRequest{RecordType: strings.TrimSpace(in.RecordType), RecordID: in.RecordID, Meaning: strings.TrimSpace(in.Meaning), Reason: strings.TrimSpace(in.Reason), RecordVersion: strings.TrimSpace(in.RecordVersion), ReauthToken: in.ReauthToken}
	if _, message := req.validate(); message != "" {
		shared.JSONError(w, http.StatusBadRequest, message)
		return
	}
	if err := h.compliance.Sign(r.Context(), c, u, req.signature(in.ChallengeID)); err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	w.WriteHeader(http.StatusCreated)
}
func (h *Handler) complianceAuditExport(w http.ResponseWriter, r *http.Request) {
	_, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT record_type,record_id,event_type,actor_id,created_at,detail::text FROM mrp_audit_events WHERE company_id=$1 ORDER BY created_at`, c)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	defer rows.Close()
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", "attachment; filename=mrp-audit.csv")
	_, _ = w.Write([]byte("record_type,record_id,event_type,actor_id,created_at,detail\n"))
	for rows.Next() {
		var recordType, eventType, detail string
		var recordID, actorID int64
		var at time.Time
		if err := rows.Scan(&recordType, &recordID, &eventType, &actorID, &at, &detail); err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "%q,%d,%q,%d,%q,%q\n", recordType, recordID, eventType, actorID, at.Format(time.RFC3339), detail); err != nil {
			return
		}
	}
}

// governanceAuditPageSize is the fixed page size of the governance audit log.
const governanceAuditPageSize = 50

// governanceRecordTypes are the canonical record type names produced by
// normalizeRecordType, in display order.
var governanceRecordTypes = []string{"BOM", "WORK_ORDER", "OPERATION", "ROUTING", "INSPECTION", "QUALITY_HOLD", "NCR", "CAPA"}

// governanceMeanings are the signature meanings the decision form accepts.
var governanceMeanings = []string{"Approve", "Release", "Complete", "Reject", "Revise"}

// governanceNav carries what the governance tab bar needs on every page.
type governanceNav struct {
	CanSign  bool
	GateType string
}

// decisionFormValues re-populates the decision form. It never holds the
// reauthentication token.
type decisionFormValues struct {
	RecordType    string
	Record        string // what people call it
	Meaning       string
	Reason        string
	RecordVersion string
}

type decisionFormPage struct {
	governanceNav
	Policies []ControlledRecordPolicy
	Meanings []string
	Form     decisionFormValues
	Error    string
}

type auditLogFilters struct {
	RecordType string
	EventType  string
	RecordID   string
	RecordName string // of that id
}

type auditLogPage struct {
	governanceNav
	CanExport   bool
	RecordTypes []string
	Filters     auditLogFilters
	Rows        []AuditEventRow
	Page        int
	From        int
	To          int
	Total       int
	HasPrev     bool
	HasNext     bool
	PrevURL     string
	NextURL     string
}

type gateStatusPage struct {
	governanceNav
	RecordType         string
	HasPolicy          bool
	Policy             ControlledRecordPolicy
	RecordID           int64
	RecordName         string // what people call it, or what somebody has typed
	Status             string
	Signatures         []SignatureRow
	CurrentVersion     string
	HashPrefix         string
	VersionKnown       bool
	RecordNotFound     bool
	VersionUnavailable bool
	// CanSubmit mirrors the preconditions Sign enforces before it looks at
	// the record: a "Submit decision" entry point is shown only when the
	// submission could pass the policy check.
	CanSubmit bool
	// CanSetPolicy shows the form of the policy with the roles to choose from.
	CanSetPolicy bool
	Roles        []policyRole
}

type policyRole struct {
	Name   string
	Chosen bool
}

// governancePageIDs runs the guard shared by the governance pages: 503
// without templates or a governance store, 401 without a session user and
// company. It returns ok=false after writing the response.
func (h *Handler) governancePageIDs(w http.ResponseWriter, r *http.Request) (int64, int64, bool) {
	if h.templates == nil {
		http.Error(w, "governance UI unavailable", http.StatusServiceUnavailable)
		return 0, 0, false
	}
	u, c, ok := ids(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return 0, 0, false
	}
	if h.compliance == nil {
		http.Error(w, "governance service unavailable", http.StatusServiceUnavailable)
		return 0, 0, false
	}
	return u, c, true
}

// popFlash returns the session's oldest flash message, or nil without a
// session.
func popFlash(r *http.Request) *shared.FlashMessage {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		return sess.PopFlash()
	}
	return nil
}

// cappedVersion trims a record version and drops it when it exceeds the
// 200-character cap.
func cappedVersion(raw string) (string, bool) {
	v := strings.TrimSpace(raw)
	if utf8.RuneCountInString(v) > decisionRecordVersionMax {
		return "", false
	}
	return v, true
}

// decisionSubmissionForm renders the governance decision form (GET
// /mrp/decisions/form), pre-filled from record_type, record_id and
// record_version query parameters (the gate page's "Submit decision" link).
func (h *Handler) decisionSubmissionForm(w http.ResponseWriter, r *http.Request) {
	_, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	policies, err := h.compliance.ListControlledRecordPolicies(r.Context(), c)
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	q := r.URL.Query()
	form := decisionFormValues{Meaning: governanceMeanings[0]}
	if rt := strings.TrimSpace(q.Get("record_type")); rt != "" {
		if canonical, err := normalizeRecordType(rt); err == nil {
			form.RecordType = canonical
		}
	}
	if id := number(q.Get("record_id")); id > 0 && form.RecordType != "" {
		form.Record = h.recordName(r.Context(), c, form.RecordType, id)
	}
	if v, ok := cappedVersion(q.Get("record_version")); ok {
		form.RecordVersion = v
	}
	data := decisionFormPage{
		governanceNav: governanceNav{CanSign: h.canSign(r), GateType: form.RecordType},
		Policies:      policies,
		Meanings:      governanceMeanings,
		Form:          form,
	}
	if err := h.templates.Render(w, "pages/mrp/governance/decision_form.html", view.TemplateData{Title: "Submit governance decision", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		http.Error(w, "render decision form", http.StatusInternalServerError)
	}
}

// renderDecisionForm re-renders the decision form after a rejected POST with
// the submitted values (never the token) and an error message.
func (h *Handler) renderDecisionForm(w http.ResponseWriter, r *http.Request, companyID int64, form decisionFormValues, message string) {
	policies, err := h.compliance.ListControlledRecordPolicies(r.Context(), companyID)
	if err != nil {
		policies = nil
	}
	gateType := ""
	if canonical, err := normalizeRecordType(form.RecordType); err == nil {
		gateType = canonical
	}
	data := decisionFormPage{
		governanceNav: governanceNav{CanSign: h.canSign(r), GateType: gateType},
		Policies:      policies,
		Meanings:      governanceMeanings,
		Form:          form,
		Error:         message,
	}
	if err := h.templates.RenderStatus(w, "pages/mrp/governance/decision_form.html", view.TemplateData{Title: "Submit governance decision", CurrentPath: "/mrp/decisions/form", CSRFToken: h.csrfToken(r), Data: data}, http.StatusBadRequest); err != nil {
		http.Error(w, "render decision form", http.StatusInternalServerError)
	}
}

// recordName is what people call a record, or its id when that is not known.
func (h *Handler) recordName(ctx context.Context, companyID int64, recordType string, id int64) string {
	names, err := h.compliance.RecordNames(ctx, companyID, recordType, id)
	if err != nil {
		slog.ErrorContext(ctx, "mrp governance: names of records", slog.Any("error", err))
	}
	return cmp.Or(names[id], "#"+strconv.FormatInt(id, 10))
}

// nameRecords fills in what people call the records of events. A change of a policy names the policy.
func (h *Handler) nameRecords(ctx context.Context, companyID int64, rows []AuditEventRow) error {
	kinds := map[string][]int64{}
	for _, row := range rows {
		if row.EventType != "POLICY_CHANGED" {
			kinds[row.RecordType] = append(kinds[row.RecordType], row.RecordID)
		}
	}
	for kind, ids := range kinds {
		names, err := h.compliance.RecordNames(ctx, companyID, kind, ids...)
		if err != nil {
			return err
		}
		for i := range rows {
			if rows[i].RecordType == kind && rows[i].EventType != "POLICY_CHANGED" {
				rows[i].RecordName = names[rows[i].RecordID]
			}
		}
	}
	return nil
}

// auditLogViewer renders one page of mrp_audit_events (GET
// /mrp/decisions/audit) with record type, event type and record id filters.
func (h *Handler) auditLogViewer(w http.ResponseWriter, r *http.Request) {
	_, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	page := 1
	if parsed, err := strconv.Atoi(q.Get("page")); err == nil && parsed > 0 {
		page = parsed
	}
	filters := auditLogFilters{EventType: strings.TrimSpace(q.Get("event_type"))}
	if utf8.RuneCountInString(filters.EventType) > 100 {
		filters.EventType = ""
	}
	if rt := strings.TrimSpace(q.Get("record_type")); rt != "" {
		if canonical, err := normalizeRecordType(rt); err == nil {
			filters.RecordType = canonical
		}
	}
	var recordID int64
	if id, err := strconv.ParseInt(strings.TrimSpace(q.Get("record_id")), 10, 64); err == nil && id > 0 {
		recordID = id
	}
	unknown := false
	if name := strings.TrimSpace(q.Get("record")); name != "" {
		kinds := governanceRecordTypes
		if filters.RecordType != "" {
			kinds = []string{filters.RecordType}
		}
		filters.RecordName, unknown = name, true
		for _, kind := range kinds {
			id, err := h.compliance.FindRecord(r.Context(), c, kind, name)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			if err != nil {
				shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
				return
			}
			recordID, filters.RecordType, unknown = id, kind, false
			break
		}
	}
	if recordID > 0 {
		filters.RecordID = strconv.FormatInt(recordID, 10)
		if filters.RecordType != "" && filters.RecordName == "" {
			filters.RecordName = h.recordName(r.Context(), c, filters.RecordType, recordID)
		}
	}
	offset := (page - 1) * governanceAuditPageSize
	var rows []AuditEventRow
	var total int
	var err error
	if !unknown {
		if rows, total, err = h.compliance.ListAuditEvents(r.Context(), c, AuditEventFilter{RecordType: filters.RecordType, EventType: filters.EventType, RecordID: recordID, Limit: governanceAuditPageSize, Offset: offset}); err == nil {
			err = h.nameRecords(r.Context(), c, rows)
		}
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	data := auditLogPage{
		governanceNav: governanceNav{CanSign: h.canSign(r)},
		CanExport:     h.hasPermission(r, "mrp.manage"),
		RecordTypes:   governanceRecordTypes,
		Filters:       filters,
		Rows:          rows,
		Page:          page,
		Total:         total,
	}
	if len(rows) > 0 {
		data.From = offset + 1
		data.To = offset + len(rows)
	}
	pageURL := func(p int) string {
		v := url.Values{}
		if filters.RecordType != "" {
			v.Set("record_type", filters.RecordType)
		}
		if filters.EventType != "" {
			v.Set("event_type", filters.EventType)
		}
		if filters.RecordID != "" {
			v.Set("record_id", filters.RecordID)
		}
		v.Set("page", strconv.Itoa(p))
		return "/mrp/decisions/audit?" + v.Encode()
	}
	if page > 1 {
		data.HasPrev = true
		prev := page - 1
		if lastPage := (total + governanceAuditPageSize - 1) / governanceAuditPageSize; lastPage >= 1 && prev > lastPage {
			prev = lastPage
		}
		data.PrevURL = pageURL(prev)
	}
	if offset+len(rows) < total {
		data.HasNext = true
		data.NextURL = pageURL(page + 1)
	}
	if err := h.templates.Render(w, "pages/mrp/governance/audit_log.html", view.TemplateData{Title: "Governance audit log", CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		http.Error(w, "render audit log", http.StatusInternalServerError)
	}
}

// gateStatus derives the gate badge for one record. An inactive policy is
// INACTIVE and a policy that needs no signature is NOT_REQUIRED. With a known
// current version, SIGNED needs a signature over that exact version (a
// signature over an older version leaves the gate PENDING); when the version
// is unknown any signature counts and the page says the check was skipped.
func gateStatus(data gateStatusPage, signatures []SignatureRow) string {
	switch {
	case data.HasPolicy && !data.Policy.Active:
		return "INACTIVE"
	case data.HasPolicy && !data.Policy.RequiresSignature:
		return "NOT_REQUIRED"
	case data.VersionKnown:
		for _, sig := range signatures {
			if sig.RecordVersion == data.CurrentVersion {
				return "SIGNED"
			}
		}
		return "PENDING"
	case slices.ContainsFunc(signatures, func(sig SignatureRow) bool { return !sig.Former }):
		return "SIGNED"
	default:
		return "PENDING"
	}
}

// gateStatusDisplay renders the policy and signatures of one controlled
// record type (GET /mrp/gates/{gateType}/status). The type is normalized to
// its canonical name; only an unknown type is a 404. A missing policy renders
// an empty state while historical signatures stay visible.
func (h *Handler) gateStatusDisplay(w http.ResponseWriter, r *http.Request) {
	canonicalType, err := normalizeRecordType(chi.URLParam(r, "gateType"))
	if err != nil {
		http.Error(w, "unknown gate type", http.StatusNotFound)
		return
	}
	_, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	data := gateStatusPage{
		governanceNav: governanceNav{CanSign: h.canSign(r), GateType: canonicalType},
		RecordType:    canonicalType,
	}
	policy, err := h.compliance.GetControlledRecordPolicy(r.Context(), c, canonicalType)
	switch {
	case err == nil:
		data.HasPolicy, data.Policy = true, policy
	case errors.Is(err, ErrPolicyNotFound):
	default:
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	id := number(r.URL.Query().Get("record_id"))
	if data.RecordName = strings.TrimSpace(r.URL.Query().Get("record")); data.RecordName != "" {
		if id, err = h.compliance.FindRecord(r.Context(), c, canonicalType, data.RecordName); errors.Is(err, ErrNotFound) {
			data.RecordNotFound = true
		} else if err != nil {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
	}
	if id > 0 {
		data.RecordID, data.RecordName = id, h.recordName(r.Context(), c, canonicalType, id)
		signatures, err := h.compliance.ListSignatures(r.Context(), c, canonicalType, id)
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
		data.Signatures = signatures
		version, hash, err := h.compliance.CurrentRecordVersion(r.Context(), c, canonicalType, id)
		var gateErr *ComplianceGateError
		switch {
		case err == nil:
			data.CurrentVersion, data.VersionKnown = version, true
			data.HashPrefix = hash
			if len(hash) > 12 {
				data.HashPrefix = hash[:12]
			}
		case errors.As(err, &gateErr) && gateErr.Code == "RECORD_NOT_FOUND":
			data.RecordNotFound = true
		default:
			code := "UNKNOWN"
			if gateErr != nil {
				code = gateErr.Code
			}
			// err.Error() is "[code] message" for a gate error and never
			// includes Details, which can carry raw database text.
			slog.ErrorContext(r.Context(), "mrp governance: current record version unavailable", slog.String("code", code), slog.String("record_type", canonicalType), slog.Int64("record_id", id), slog.String("error", err.Error()))
			data.VersionUnavailable = true
		}
		data.Status = gateStatus(data, signatures)
	}
	if h.hasPermission(r, permManage) && h.hasPermission(r, shared.PermPermissionsAssign) {
		names, err := h.compliance.RoleNames(r.Context(), c)
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
		data.CanSetPolicy = true
		for _, name := range names {
			data.Roles = append(data.Roles, policyRole{name, slices.Contains(data.Policy.ApproverRoles, name)})
		}
	}
	data.CanSubmit = data.CanSign && data.HasPolicy && data.Policy.Active && data.Policy.RequiresSignature && data.Policy.ReauthenticationRequired
	if err := h.templates.Render(w, "pages/mrp/governance/gate_status.html", view.TemplateData{Title: "Certification gate: " + canonicalType, CurrentPath: r.URL.Path, CSRFToken: h.csrfToken(r), Flash: popFlash(r), Data: data}); err != nil {
		http.Error(w, "render gate status", http.StatusInternalServerError)
	}
}
