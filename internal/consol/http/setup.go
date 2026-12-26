package http

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/consol"
	mdshared "github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const groupsPath = "/finance/consol/groups"

// SetSetup adds the pages on which groups, their accounts and the rates of a month are kept.
func (h *Handler) SetSetup(setup *consol.Setup) { h.setup = setup }

func (h *Handler) mountSetup(r chi.Router) {
	r.Use(h.rbac.RequireAny(shared.PermFinanceConsolManage), h.asEditor)
	r.Get(groupsPath, h.listGroups)
	r.Post(groupsPath, h.createGroup)
	r.Get(groupsPath+"/{id}", h.showGroup)
	r.Post(groupsPath+"/{id}", h.saveGroup)
	r.Post(groupsPath+"/{id}/accounts", h.addGroupAccount)
	r.Post(groupsPath+"/{id}/accounts/{account_id}", h.renameGroupAccount)
	r.Post(groupsPath+"/{id}/copy", h.takeAccounts)
	r.Post(groupsPath+"/{id}/match", h.takeAccounts)
	r.Post(groupsPath+"/{id}/map", h.mapAccounts)
	r.Get("/finance/consol/rates", h.showRates)
	r.Post("/finance/consol/rates", h.saveRates)
}

type editorKey struct{}

// asEditor finds the companies in which the user may set up groups: a group opens the books of its companies.
func (h *Handler) asEditor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scope := mdshared.ScopeFrom(r.Context())
		companies, err := h.rbac.CompaniesWith(r, shared.PermFinanceConsolManage, scope.Companies)
		if err != nil {
			h.failed(w, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), editorKey{}, consol.Editor{UserID: scope.UserID, CompanyID: scope.CompanyID, Companies: companies})))
	})
}

func editor(r *http.Request) consol.Editor {
	by, _ := r.Context().Value(editorKey{}).(consol.Editor)
	return by
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request, template, title string, data any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	if err := h.templates.Render(w, template, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}); err != nil {
		h.logger.Error("render consolidation setup", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

// done goes back to a page with what was done, or why it was not. Somebody else's group is not there.
func (h *Handler) done(w http.ResponseWriter, r *http.Request, to, said string, err error) {
	kind := "success"
	switch {
	case errors.Is(err, consol.ErrGroupNotFound):
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	case errors.Is(err, consol.ErrNotMember): // the page of that company is not there either
		to, _, _ = strings.Cut(to, "?")
		fallthrough
	case err != nil:
		h.logger.Warn("consolidation setup", slog.String("path", r.URL.Path), slog.Any("error", err))
		kind, said = "error", shared.UserMessage(err)
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: said})
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (h *Handler) failed(w http.ResponseWriter, err error) {
	if errors.Is(err, consol.ErrGroupNotFound) || errors.Is(err, consol.ErrNotMember) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.Error("consolidation setup", slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func pathID(r *http.Request, name string) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, name), 10, 64)
	return id
}

func ids(values []string) []int64 {
	var out []int64
	for _, value := range values {
		if id, err := strconv.ParseInt(value, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

func (h *Handler) listGroups(w http.ResponseWriter, r *http.Request) {
	by := editor(r)
	groups, err := h.setup.Groups(r.Context(), by)
	if err != nil {
		h.failed(w, err)
		return
	}
	companies, err := h.setup.Companies(r.Context(), by)
	if err != nil {
		h.failed(w, err)
		return
	}
	currency := ""
	for _, c := range companies {
		if c.CompanyID == by.CompanyID {
			currency = c.Currency
		}
	}
	h.page(w, r, "pages/finance/consol_groups.html", "Grup / Groups", map[string]any{"Groups": groups, "Companies": companies, "Currency": currency})
}

func (h *Handler) createGroup(w http.ResponseWriter, r *http.Request) {
	name, currency := r.PostFormValue("name"), r.PostFormValue("currency")
	id, err := h.setup.Create(r.Context(), editor(r), name, currency, ids(r.PostForm["company_id"]))
	to := groupsPath
	if err == nil {
		to = fmt.Sprintf("%s/%d", groupsPath, id)
	}
	h.done(w, r, to, "Grup dibuat; ambil daftar akunnya dari salah satu perusahaan / The group is made; take its accounts from one of the companies", err)
}

func (h *Handler) showGroup(w http.ResponseWriter, r *http.Request) {
	by, id, query := editor(r), pathID(r, "id"), r.URL.Query()
	group, err := h.setup.Group(r.Context(), by, id)
	if err != nil {
		h.failed(w, err)
		return
	}
	company, _ := strconv.ParseInt(query.Get("member"), 10, 64)
	if company == 0 {
		company = by.CompanyID
	}
	search, all := strings.TrimSpace(query.Get("search")), query.Get("all") != ""
	locals, err := h.setup.Locals(r.Context(), by, id, company, !all, search)
	if err != nil {
		h.failed(w, err)
		return
	}
	h.page(w, r, "pages/finance/consol_group.html", group.Name, map[string]any{"Group": group, "Company": company, "Search": search, "All": all, "Locals": locals[:min(len(locals), 500)], "More": len(locals) > 500, "Types": consol.AccountTypes})
}

func (h *Handler) saveGroup(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	if err := shared.StillAsSeen(r.Context()); err != nil {
		h.done(w, r, fmt.Sprintf("%s/%d", groupsPath, id), "", err)
		return
	}
	name, currency := r.PostFormValue("name"), r.PostFormValue("currency")
	h.done(w, r, fmt.Sprintf("%s/%d", groupsPath, id), "Disimpan / Saved", h.setup.Save(r.Context(), editor(r), id, name, currency, ids(r.PostForm["company_id"])))
}

func (h *Handler) addGroupAccount(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	h.done(w, r, fmt.Sprintf("%s/%d#accounts", groupsPath, id), "Akun ditambahkan / The account is added", h.setup.AddAccount(r.Context(), editor(r), id, r.PostFormValue("code"), r.PostFormValue("name"), r.PostFormValue("type")))
}

func (h *Handler) renameGroupAccount(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	name, said := strings.TrimSpace(r.PostFormValue("name")), "Disimpan / Saved"
	switch {
	case r.PostForm.Has("remove"):
		name, said = "", "Akun dihapus / The account is removed"
	case name == "":
		h.done(w, r, fmt.Sprintf("%s/%d#accounts", groupsPath, id), "", shared.NewValidationError("", "Isi nama akun / Enter the name of the account"))
		return
	}
	h.done(w, r, fmt.Sprintf("%s/%d#accounts", groupsPath, id), said, h.setup.RenameAccount(r.Context(), editor(r), id, pathID(r, "account_id"), name))
}

// mapping is the page of a group that shows the accounts of a company.
func mapping(id, company int64, r *http.Request) string {
	query := url.Values{"member": {strconv.FormatInt(company, 10)}}
	for _, name := range []string{"search", "all"} {
		if value := r.PostFormValue(name); value != "" {
			query.Set(name, value)
		}
	}
	return fmt.Sprintf("%s/%d?%s#mapping", groupsPath, id, query.Encode())
}

// takeAccounts copies the accounts of a company into the group, or only maps those that have the same code.
func (h *Handler) takeAccounts(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	company, _ := strconv.ParseInt(r.PostFormValue("company_id"), 10, 64)
	if strings.HasSuffix(r.URL.Path, "/copy") {
		added, mapped, err := h.setup.CopyAccounts(r.Context(), editor(r), id, company)
		h.done(w, r, mapping(id, company, r), fmt.Sprintf("%d akun ditambahkan, %d dipetakan / %d accounts added, %d mapped", added, mapped, added, mapped), err)
		return
	}
	mapped, err := h.setup.Match(r.Context(), editor(r), id, company)
	h.done(w, r, mapping(id, company, r), fmt.Sprintf("%d akun dipetakan / %d accounts mapped", mapped, mapped), err)
}

func (h *Handler) mapAccounts(w http.ResponseWriter, r *http.Request) {
	id := pathID(r, "id")
	company, _ := strconv.ParseInt(r.PostFormValue("company_id"), 10, 64)
	chosen := map[int64]string{}
	for name, values := range r.PostForm {
		local, found := strings.CutPrefix(name, "local_")
		if !found || len(values) == 0 || values[0] == r.PostForm.Get("was_"+local) { // somebody else may have mapped the others meanwhile
			continue
		}
		account, err := strconv.ParseInt(local, 10, 64)
		if err != nil {
			continue
		}
		chosen[account] = shared.CleanText(values[0], 20)
	}
	wrong, err := h.setup.Map(r.Context(), editor(r), id, company, chosen)
	if err == nil && len(wrong) > 0 {
		names := strings.Join(wrong[:min(len(wrong), 10)], ", ")
		err = shared.NewValidationError("", fmt.Sprintf("%d disimpan, %d tidak: grup tidak punya akun dengan kode itu dan jenis yang sama. %s / %d saved, %d not: the group has no account with that code and of the same type. %s", len(chosen)-len(wrong), len(wrong), names, len(chosen)-len(wrong), len(wrong), names))
	}
	h.done(w, r, mapping(id, company, r), "Pemetaan disimpan / The mapping is saved", err)
}

// ratesMonth is the month of a request, or the last one that is over.
func ratesMonth(text string) time.Time {
	if month, err := time.Parse("2006-01", text); err == nil {
		return month
	}
	today := shared.BusinessToday()
	return time.Date(today.Year(), today.Month()-1, 1, 0, 0, 0, 0, time.UTC)
}

func (h *Handler) showRates(w http.ResponseWriter, r *http.Request) {
	month := ratesMonth(r.URL.Query().Get("month"))
	rates, err := h.setup.Rates(r.Context(), editor(r), month)
	if err != nil {
		h.failed(w, err)
		return
	}
	h.page(w, r, "pages/finance/consol_rates.html", "Kurs bulanan / Monthly rates", map[string]any{"Month": month.Format("2006-01"), "Rates": rates, "MayEnter": mdshared.ScopeFrom(r.Context()).Shared})
}

// saveRates is for those who may change what all companies share, as are the daily rates.
func (h *Handler) saveRates(w http.ResponseWriter, r *http.Request) {
	if !mdshared.ScopeFrom(r.Context()).Shared {
		shared.WriteHTTPError(w, http.StatusForbidden, shared.UserSafeMessage(mdshared.ErrSharedRecord))
		return
	}
	month, err := time.Parse("2006-01", r.PostFormValue("month"))
	to := "/finance/consol/rates?month=" + month.Format("2006-01")
	if err != nil {
		h.done(w, r, "/finance/consol/rates", "", shared.NewValidationError("", "Pilih bulan / Choose a month"))
		return
	}
	pairs, averages, closings := r.PostForm["pair"], r.PostForm["average"], r.PostForm["closing"]
	if len(pairs) != len(averages) || len(pairs) != len(closings) {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	var rates []consol.MonthRate
	for i, pair := range pairs {
		rate := consol.MonthRate{Pair: pair, Average: strings.TrimSpace(averages[i]), Closing: strings.TrimSpace(closings[i])}
		if r.PostForm.Get("was_"+pair) != rate.Average+" "+rate.Closing { // somebody else may have changed the others meanwhile
			rates = append(rates, rate)
		}
	}
	h.done(w, r, to, "Kurs disimpan / The rates are saved", h.setup.SaveRates(r.Context(), editor(r), month, rates))
}
