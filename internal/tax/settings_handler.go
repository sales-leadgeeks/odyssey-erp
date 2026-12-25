package tax

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// SettingsHandler shows and changes what a company needs for tax.
type SettingsHandler struct {
	repo *Repository
	h    *Handler
}

// OfferSettings adds the pages for the settings.
func (h *Handler) OfferSettings(repo *Repository) { h.settings = &SettingsHandler{repo: repo, h: h} }

func (s *SettingsHandler) mountRoutes(r chi.Router) {
	s.mountCoretax(r)
	r.With(s.h.rbac.RequireAny(shared.PermTaxView, shared.PermTaxConfigManage)).Get("/settings", func(w http.ResponseWriter, r *http.Request) { s.page(w, r, nil) })
	r.Group(func(r chi.Router) {
		r.Use(s.h.rbac.RequireAny(shared.PermTaxConfigManage))
		r.Post("/settings/identity", s.change("Identitas disimpan / The identity was saved", s.setIdentity))
		r.Post("/settings/accounts", s.change("Akun disimpan / The account was saved", s.setAccount))
		for _, kind := range []string{"identity", "account"} {
			r.Post("/settings/"+kind+"/{id}/remove", s.change("Pengaturan dihapus / The setting was removed", func(r *http.Request, company, actor int64) error {
				return s.repo.RemoveSetting(r.Context(), company, actor, kind, pathID(r))
			}))
		}
		r.Post("/settings/ranges", s.change("Nomor didaftarkan / The numbers were registered", s.addRange))
		r.Post("/settings/ranges/{id}/end", s.change("Nomor tidak dipakai lagi / The numbers are used no more", func(r *http.Request, company, actor int64) error {
			return s.repo.EndRange(r.Context(), company, actor, pathID(r))
		}))
		r.Post("/settings/rules", s.change("Aturan disimpan; orang lain harus meninjaunya / The rule was saved; somebody else has to review it", shareable(s.addRule)))
		r.Post("/settings/rules/{id}/review", s.change("Aturan berlaku / The rule holds now", shareable(func(r *http.Request, company, actor int64) error {
			return s.repo.ReviewRule(r.Context(), company, actor, pathID(r))
		})))
		r.Post("/settings/rules/{id}/delete", s.change("Aturan dihapus / The rule was deleted", shareable(func(r *http.Request, company, actor int64) error {
			return s.repo.DeleteRule(r.Context(), company, actor, pathID(r))
		})))
	})
}

type settingChange func(r *http.Request, company, actor int64) error

// shareable refuses a change to rules, which every company uses, by somebody who may only change
// a company.
func shareable(change settingChange) settingChange {
	return func(r *http.Request, company, actor int64) error {
		if !mdshared.ScopeFrom(r.Context()).Shared {
			return mdshared.ErrSharedRecord
		}
		return change(r, company, actor)
	}
}

func pathID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

func (s *SettingsHandler) change(done string, change settingChange) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := change(r, taxCompanyID(r), taxActorID(r))
		if err != nil {
			s.page(w, r, err)
			return
		}
		if session := shared.SessionFromContext(r.Context()); session != nil {
			session.AddFlash(shared.FlashMessage{Kind: "success", Message: done})
		}
		http.Redirect(w, r, "/tax/settings", http.StatusSeeOther)
	}
}

// page shows the settings, and after a mistake what was typed.
func (s *SettingsHandler) page(w http.ResponseWriter, r *http.Request, problem error) {
	ctx, company := r.Context(), taxCompanyID(r)
	settings, err := s.repo.Settings(ctx, company)
	accounts, err2 := s.repo.AccountChoices(ctx, company)
	granted, err3 := s.h.rbac.Granted(r)
	if err := errors.Join(err, err2, err3); err != nil {
		s.h.logger.Error("tax settings", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	manages := false
	for _, permission := range granted {
		manages = manages || permission == shared.PermTaxConfigManage
	}
	data := map[string]any{"Settings": settings, "AccountChoices": accounts, "Categories": Categories, "TransactionCodes": TransactionCodes, "Manages": manages, "Shares": manages && mdshared.ScopeFrom(ctx).Shared,
		"User": taxActorID(r), "Today": time.Now().Format(time.DateOnly), "Form": url.Values{}, "Lines": []RuleLine{{}}, "Blank": RuleLine{}}
	if len(settings.Identities) > 0 { // what is there now, so that a new address keeps the rest
		now := settings.Identities[0]
		form := url.Values{"legal_name": {now.LegalName}, "npwp": {now.NPWP}, "nitku": {now.NITKU}, "pkp": {now.PKP}, "address": {now.Address}}
		if now.Retail {
			form.Set("retail_in_total", "1")
		}
		if now.Coretax {
			form.Set("coretax_numbers", "1")
		}
		form.Set("transaction_code", now.TransactionCode)
		data["Form"] = form
	}
	status := http.StatusOK
	if problem != nil {
		s.h.logger.Warn("change tax settings", slog.Any("error", problem))
		status = http.StatusBadRequest
		data["Problem"], data["Form"] = shared.UserSafeMessage(problem), r.PostForm
		var invalid *shared.ValidationError
		if errors.As(problem, &invalid) {
			data["Problem"] = invalid.Error()
		}
		if lines := ruleLines(r); len(lines) > 0 {
			data["Lines"] = lines
		}
	}
	var token string
	var flash *shared.FlashMessage
	if session := shared.SessionFromContext(ctx); session != nil {
		flash = session.PopFlash()
		if s.h.csrf != nil {
			token, _ = s.h.csrf.EnsureToken(ctx, session)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.h.templates.Render(w, "pages/tax/settings.html", view.TemplateData{Title: "Pengaturan pajak / Tax settings", CurrentPath: r.URL.Path, CSRFToken: token, Flash: flash, Data: data}); err != nil {
		s.h.logger.Error("render tax settings", slog.Any("error", err))
	}
}

// from reads the day from which a setting holds. The zero value is refused by whoever stores it.
func from(r *http.Request, field string) (time.Time, error) {
	if strings.TrimSpace(r.PostFormValue(field)) == "" {
		return time.Time{}, nil
	}
	day, err := shared.DayOr(r.PostFormValue(field), time.Time{})
	if err == nil && (day.Year() < 1990 || day.Year() > 2200) {
		err = invalid("Tanggal ini tidak masuk akal", "This day cannot be right")
	}
	return day, err
}

func (s *SettingsHandler) setIdentity(r *http.Request, company, actor int64) error {
	day, err := from(r, "identity_from")
	if err != nil {
		return err
	}
	return s.repo.SetIdentity(r.Context(), company, actor, Identity{LegalName: r.PostFormValue("legal_name"), NPWP: r.PostFormValue("npwp"), NITKU: r.PostFormValue("nitku"), PKP: r.PostFormValue("pkp"), Address: r.PostFormValue("address"), From: day, Retail: r.PostFormValue("retail_in_total") != "", Coretax: r.PostFormValue("coretax_numbers") != "", TransactionCode: r.PostFormValue("transaction_code")})
}

func (s *SettingsHandler) setAccount(r *http.Request, company, actor int64) error {
	day, err := from(r, "account_from")
	if err != nil {
		return err
	}
	account, _ := strconv.ParseInt(r.PostFormValue("account_id"), 10, 64)
	return s.repo.SetAccount(r.Context(), company, actor, r.PostFormValue("category"), account, day)
}

func (s *SettingsHandler) addRange(r *http.Request, company, actor int64) error {
	day, err := from(r, "range_from")
	if err != nil {
		return err
	}
	first, err := strconv.ParseInt(strings.TrimSpace(r.PostFormValue("range_start")), 10, 64)
	last, err2 := strconv.ParseInt(strings.TrimSpace(r.PostFormValue("range_end")), 10, 64)
	if err != nil || err2 != nil {
		return invalid("Nomor awal dan akhir ditulis dengan angka saja", "Write the first and the last number with digits only")
	}
	return s.repo.AddRange(r.Context(), company, actor, r.PostFormValue("prefix"), first, last, day)
}

// largestSource is enough for a scanned regulation.
const largestSource = 20 << 20

func ruleLines(r *http.Request) (lines []RuleLine) {
	names, codes, percents := r.PostForm["line_name"], r.PostForm["line_code"], r.PostForm["line_percent"]
	at := func(values []string, i int) string {
		if i < len(values) {
			return strings.TrimSpace(values[i])
		}
		return ""
	}
	for i := range names {
		line := RuleLine{Code: at(codes, i), Name: at(names, i), Percent: at(percents, i), Article: at(r.PostForm["line_article"], i), ObjectCode: at(r.PostForm["line_object"], i),
			WithoutID: at(r.PostForm["line_percent_without"], i), WithInvoice: at(r.PostForm["line_event"], i) == "INVOICE"}
		if line.Code+line.Name+line.Percent != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func (s *SettingsHandler) addRule(r *http.Request, company, actor int64) error {
	rule := NewRule{Kind: r.PostFormValue("kind"), Version: strings.TrimSpace(r.PostFormValue("version")), SourceURL: strings.TrimSpace(r.PostFormValue("source_url")), Lines: ruleLines(r), ActorID: actor}
	if rule.Kind != RuleVAT && rule.Kind != RuleWithholding {
		return invalid("Pilih jenis aturan", "Choose the kind of rule")
	}
	var err error
	if rule.From, err = from(r, "rule_from"); err != nil {
		return err
	}
	until, err := from(r, "rule_until")
	if err != nil {
		return err
	}
	if !until.IsZero() {
		rule.Until = &until
	}
	if rule.Checksum, err = sourceChecksum(r); err != nil {
		return err
	}
	return s.repo.AddRule(r.Context(), company, rule)
}

// sourceChecksum reads the copy of the regulation and keeps its fingerprint only: it shows later
// which text the rates were taken from.
func sourceChecksum(r *http.Request) (string, error) {
	missing := invalid("Pilih salinan peraturannya, paling besar 20 MB", "Choose a copy of the regulation, at most 20 MB")
	file, _, err := r.FormFile("source")
	if err != nil {
		return "", missing
	}
	defer func() { _ = file.Close() }()
	digest := sha256.New()
	size, err := io.Copy(digest, io.LimitReader(file, largestSource+1))
	if err != nil {
		return "", err
	}
	if size == 0 || size > largestSource {
		return "", missing
	}
	return "sha256:" + hex.EncodeToString(digest.Sum(nil)), nil
}
