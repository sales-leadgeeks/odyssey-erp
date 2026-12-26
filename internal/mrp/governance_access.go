package mrp

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/httprate"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	// permissionQualityApprove guards the governance decision form and POST.
	permissionQualityApprove = "mrp.quality.approve"

	decisionRateLimit = 5
	// voteRateLimit is for steps of decisions, of which several may wait for one person. Wrong passwords are counted
	// where they are checked, too.
	voteRateLimit      = 30
	decisionRateWindow = time.Minute

	// decisionReasonMax caps the optional reason (characters, after trim).
	decisionReasonMax = 500
	// decisionRecordVersionMax caps the asserted record version.
	decisionRecordVersionMax = 200
)

// decisionRateLimiter limits signing to so many attempts per minute
// per user (falling back to the client IP), because each attempt verifies a
// password or TOTP code. It is applied after the RBAC middleware, so a
// forbidden request is rejected before it counts.
func decisionRateLimiter(attempts int) func(http.Handler) http.Handler {
	return httprate.Limit(attempts, decisionRateWindow,
		httprate.WithKeyFuncs(decisionRateLimitKey),
		httprate.WithLimitHandler(func(w http.ResponseWriter, _ *http.Request) {
			shared.WriteHTTPError(w, http.StatusTooManyRequests, "Too many signature attempts. Try again in a minute.")
		}),
	)
}

// decisionRateLimitKey keys the limiter by session user, or by client IP when
// the request has no session user. Same shape as internal/audit/http
// rateLimitKey (kept local rather than exported from that package).
func decisionRateLimitKey(r *http.Request) (string, error) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		if user := strings.TrimSpace(sess.User()); user != "" {
			return "user:" + user, nil
		}
	}
	key, err := httprate.KeyByIP(r)
	if err != nil {
		return "", err
	}
	return "ip:" + key, nil
}

// canSign reports whether the request's user holds mrp.quality.approve,
// resolved through rbac.Middleware.Granted so the answer matches the
// RequireAny check on the signing routes (including scoped routes). Any
// error, including rbac.ErrNoRequestUser, yields false. The read pages use it
// to decide whether to render "Submit decision" entry points.
func (h *Handler) canSign(r *http.Request) bool {
	return h.hasPermission(r, permissionQualityApprove)
}

// hasPermission reports whether the request's user holds perm (false on any
// lookup error or when no permission reader is configured).
func (h *Handler) hasPermission(r *http.Request, perm string) bool {
	if h == nil || h.rbac.Service == nil {
		return false
	}
	granted, err := h.rbac.Granted(r)
	if err != nil {
		return false
	}
	for _, p := range granted {
		if strings.EqualFold(strings.TrimSpace(p), perm) {
			return true
		}
	}
	return false
}

// submitDecisionRequest is the decoded POST /mrp/decisions form, or the JSON of
// POST /mrp/compliance/signatures.
type submitDecisionRequest struct {
	RecordType    string
	RecordID      int64
	Record        string // what people call it, on the page instead of the id
	Meaning       string
	Reason        string
	RecordVersion string
	ReauthToken   string
}

// validate checks the request and returns the canonical record type, or a
// user-facing message for the first invalid field.
func (req submitDecisionRequest) validate() (string, string) {
	if req.RecordType == "" {
		return "", "Record type is required"
	}
	canonical, err := normalizeRecordType(req.RecordType)
	if err != nil {
		return "", "Record type is not a supported controlled record type"
	}
	if req.RecordID <= 0 {
		return "", "Record number is required"
	}
	if !containsString(governanceMeanings, req.Meaning) {
		return "", "Choose a valid meaning"
	}
	if utf8.RuneCountInString(req.Reason) > decisionReasonMax {
		return "", "Reason must be 500 characters or fewer"
	}
	if utf8.RuneCountInString(req.RecordVersion) > decisionRecordVersionMax {
		return "", "Record version must be 200 characters or fewer"
	}
	if req.ReauthToken == "" {
		return "", "Enter your current password or authenticator code"
	}
	return canonical, ""
}

// signature is what is signed: the meaning, followed by the reason if there is one.
func (req submitDecisionRequest) signature(challenge string) SignatureInput {
	meaning := req.Meaning
	if req.Reason != "" {
		meaning += ": " + req.Reason
	}
	return SignatureInput{RecordType: req.RecordType, RecordID: req.RecordID, RecordVersion: req.RecordVersion, Meaning: meaning, ReauthToken: req.ReauthToken, ChallengeID: challenge}
}

func containsString(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// submitDecision is the POST /mrp/decisions handler. It validates the form,
// signs through GovernanceStore.Sign with the meaning composed as
// "<meaning>: <reason>" when a reason is given, and redirects (303) to the
// gate page with a success flash. Validation and signing failures re-render
// the form with 400 and a specific message. The reauthentication token is
// never logged, echoed or kept in the form values.
func (h *Handler) submitDecision(w http.ResponseWriter, r *http.Request) {
	u, c, ok := h.governancePageIDs(w, r)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	rawID := strings.TrimSpace(r.PostFormValue("record_id"))
	req := submitDecisionRequest{
		RecordType:    strings.TrimSpace(r.PostFormValue("record_type")),
		Record:        strings.TrimSpace(r.PostFormValue("record")),
		Meaning:       strings.TrimSpace(r.PostFormValue("meaning")),
		Reason:        strings.TrimSpace(r.PostFormValue("reason")),
		RecordVersion: strings.TrimSpace(r.PostFormValue("record_version")),
		ReauthToken:   r.PostFormValue("reauth_token"),
	}
	if id, err := strconv.ParseInt(rawID, 10, 64); err == nil {
		req.RecordID = id
	}
	unknown := false
	if kind, err := normalizeRecordType(req.RecordType); err == nil && req.Record != "" {
		id, err := h.compliance.FindRecord(r.Context(), c, kind, req.Record)
		if err != nil && !errors.Is(err, ErrNotFound) {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
		req.RecordID, unknown = id, err != nil
	} else if err == nil && req.RecordID > 0 { // a program that knows the id
		req.Record = h.recordName(r.Context(), c, kind, req.RecordID)
	}
	form := decisionFormValues{RecordType: req.RecordType, Record: req.Record, Meaning: req.Meaning, Reason: req.Reason, RecordVersion: req.RecordVersion}
	canonical, msg := req.validate()
	if unknown {
		msg = "Nomor ini tidak ditemukan / That number was not found"
	}
	if msg != "" {
		if utf8.RuneCountInString(form.RecordVersion) > decisionRecordVersionMax {
			form.RecordVersion = ""
		}
		h.renderDecisionForm(w, r, c, form, msg)
		return
	}
	err := h.compliance.Sign(r.Context(), c, u, req.signature(""))
	if err != nil {
		var gateErr *ComplianceGateError
		if errors.As(err, &gateErr) {
			msg = gateErr.Message
		} else {
			msg = shared.UserSafeMessage(err)
		}
		h.renderDecisionForm(w, r, c, form, msg)
		return
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "success", Message: fmt.Sprintf("Signature recorded for %s %s", canonical, req.Record)})
	}
	http.Redirect(w, r, "/mrp/gates/"+url.PathEscape(canonical)+"/status?record_id="+strconv.FormatInt(req.RecordID, 10), http.StatusSeeOther)
}
