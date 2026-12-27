package crm

import (
	"cmp"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	logger    *slog.Logger
	service   *Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	forms     salesshared.Forms
}

// SetForms offers the records of the company to the forms.
func (h *Handler) SetForms(forms salesshared.Forms) { h.forms = forms }

func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, csrf *shared.CSRFManager, middleware rbac.Middleware) *Handler {
	return &Handler{logger: logger, service: service, templates: templates, csrf: csrf, rbac: middleware}
}
func (h *Handler) MountRoutes(r chi.Router) {
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCRMView, shared.PermCRMTeamView, shared.PermCRMManage))
		r.Get("/", h.pipeline)
		r.Get("/leads/{id}", h.lead)
		r.Get("/opportunities/{id}", h.opportunity)
		r.Get("/opportunities/{id}/convert", h.convertForm)
		r.Get("/dashboard", h.dashboard)
		r.Get("/contacts", h.contacts)
		r.Get("/contacts/{id}", h.contact)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCRMCreate, shared.PermCRMManage))
		r.Post("/leads", h.createLead)
		r.Post("/leads/{id}/qualify", h.qualify)
		r.Post("/activities", h.addActivity)
		r.Post("/contacts", h.saveContact)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCRMEdit, shared.PermCRMManage))
		r.Post("/opportunities/{id}/stage", h.move)
		r.Post("/activities/{id}/complete", h.completeActivity)
		r.Post("/leads/{id}/edit", h.changeLead)
		r.Post("/leads/{id}/disqualify", h.disqualify)
		r.Post("/leads/{id}/reopen", h.reopen)
		r.Post("/opportunities/{id}/edit", h.changeOpportunity)
		r.Post("/contacts/{id}", h.saveContact)
		r.Post("/{entity}/{id}/reassign", h.reassign)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCRMConvert, shared.PermCRMManage))
		r.Post("/opportunities/{id}/convert", h.convert)
	})
}
func actor(r *http.Request) int64 {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0
	}
	id, _ := strconv.ParseInt(s.User(), 10, 64)
	return id
}
func company(r *http.Request) int64 {
	s := shared.SessionFromContext(r.Context())
	if s == nil {
		return 0
	}
	id, _ := strconv.ParseInt(s.Get("company_id"), 10, 64)
	return id
}

// scope is what somebody sees: their own records, or all of the company with the permission for it there.
func (h *Handler) scope(r *http.Request) Scope {
	return Scope{CompanyID: company(r), UserID: actor(r), ViewAll: h.may(r, shared.PermCRMTeamView, shared.PermCRMManage)}
}

// may says whether somebody has one of some permissions in the company.
func (h *Handler) may(r *http.Request, wanted ...string) bool {
	if h.rbac.Service == nil {
		return false
	}
	granted, err := h.rbac.Granted(r)
	if err != nil && h.logger != nil {
		h.logger.Error("crm permissions", slog.Any("error", err))
	}
	return slices.ContainsFunc(granted, func(p string) bool { return slices.Contains(wanted, p) })
}

// page adds to a record what its forms offer.
func (h *Handler) page(w http.ResponseWriter, r *http.Request, name, title string, data map[string]any) {
	data["Currency"], data["Types"] = "IDR", ActivityTypes
	data["Creates"], data["Edits"], data["Converts"] = h.may(r, shared.PermCRMCreate, shared.PermCRMManage), h.may(r, shared.PermCRMEdit, shared.PermCRMManage), h.may(r, shared.PermCRMConvert, shared.PermCRMManage)
	data["Assigns"] = data["Edits"].(bool) && h.may(r, shared.PermCRMTeamView, shared.PermCRMManage)
	if h.forms.Choices != nil {
		people, err := h.forms.Choices.Colleagues(r.Context(), company(r))
		customers, err2 := h.forms.Choices.Customers(r.Context(), company(r))
		currency, err3 := h.forms.Choices.BaseCurrency(r.Context(), company(r))
		if err := errors.Join(err, err2, err3); err != nil && h.logger != nil {
			h.logger.Error("choices of a crm page", slog.Any("error", err))
		}
		data["People"], data["Customers"], data["Currency"] = people, customers, currency
	}
	h.render(w, r, name, title, data)
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, name, title string, data any) {
	h.renderStatus(w, r, name, title, data, http.StatusOK)
}

func (h *Handler) renderStatus(w http.ResponseWriter, r *http.Request, name, title string, data any, status int) {
	var token string
	var flash *shared.FlashMessage
	s := shared.SessionFromContext(r.Context())
	if s != nil {
		flash = s.PopFlash()
		if h.csrf != nil {
			token, _ = h.csrf.EnsureToken(r.Context(), s)
		}
	}
	if err := h.templates.RenderStatus(w, name, view.TemplateData{Title: title, CurrentPath: r.URL.Path, CSRFToken: token, Flash: flash, Data: data}, status); err != nil {
		if h.logger != nil {
			h.logger.Error("render crm", slog.Any("error", err))
		}
		http.Error(w, http.StatusText(500), 500)
	}
}
func (h *Handler) redirect(w http.ResponseWriter, r *http.Request, target string, err error, message string) {
	kind := "success"
	if err != nil {
		if h.logger != nil {
			h.logger.Warn("crm action refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		}
		kind, message = "error", salesshared.UserMessage(err)
	}
	if s := shared.SessionFromContext(r.Context()); s != nil {
		s.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// failed answers what nobody could have avoided, and says in the log what it was.
func (h *Handler) failed(w http.ResponseWriter, r *http.Request, err error) {
	if h.logger != nil {
		h.logger.Error("crm page", slog.String("path", r.URL.Path), slog.Any("error", err))
	}
	shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
}

func routeID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	return id
}

// parseDate reads an optional day.
func parseDate(value string) (*time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	day, err := shared.DayOr(value, time.Time{})
	return &day, err
}

// parseTime reads an optional moment as the clocks of the business show it.
func parseTime(value string) (*time.Time, error) {
	if strings.TrimSpace(value) == "" {
		return nil, nil
	}
	at, err := time.ParseInLocation("2006-01-02T15:04", value, shared.BusinessLocation)
	if err != nil {
		return nil, shared.NewValidationError("", "Isi tanggal dan jam yang benar / Enter a valid date and time")
	}
	return &at, nil
}

func (h *Handler) pipeline(w http.ResponseWriter, r *http.Request) {
	data, err := h.service.Pipeline(r.Context(), h.scope(r))
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.page(w, r, "pages/crm/pipeline.html", "CRM Pipeline", map[string]any{"Stages": data.Stages, "Opportunities": data.Opportunities, "Leads": data.Leads})
}
func (h *Handler) createLead(w http.ResponseWriter, r *http.Request) {
	owner, _ := strconv.ParseInt(r.FormValue("owner_id"), 10, 64)
	_, err := h.service.CreateLead(r.Context(), h.scope(r), CreateLeadInput{OwnerID: owner, Name: r.FormValue("name"), Organization: r.FormValue("organization"), Email: r.FormValue("email"), Phone: r.FormValue("phone"), Source: r.FormValue("source"), Notes: r.FormValue("notes")})
	h.redirect(w, r, "/crm", err, "Prospek dicatat / The lead was recorded")
}
func (h *Handler) lead(w http.ResponseWriter, r *http.Request) {
	lead, activities, events, err := h.service.Lead(r.Context(), h.scope(r), routeID(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h.page(w, r, "pages/crm/lead_detail.html", "CRM Lead", map[string]any{"Lead": lead, "Activities": activities, "Events": events})
}
func (h *Handler) qualify(w http.ResponseWriter, r *http.Request) {
	var opp Opportunity
	value, err := shared.ParseOptionalMoney(r.FormValue("expected_value"))
	closes, err2 := parseDate(r.FormValue("close_date"))
	if err = cmp.Or(err, err2); err == nil {
		opp, err = h.service.Qualify(r.Context(), h.scope(r), QualifyInput{LeadID: routeID(r), OpportunityName: r.FormValue("name"), ExpectedValue: value, CloseDate: closes, UseContact: r.FormValue("use_contact") != ""})
	}
	target := "/crm/leads/" + strconv.FormatInt(routeID(r), 10)
	if err == nil {
		target = "/crm/opportunities/" + strconv.FormatInt(opp.ID, 10)
	}
	h.redirect(w, r, target, err, "Prospek menjadi peluang / The lead became an opportunity")
}

func (h *Handler) leadPage(w http.ResponseWriter, r *http.Request, err error, message string) {
	h.redirect(w, r, "/crm/leads/"+strconv.FormatInt(routeID(r), 10), err, message)
}

func (h *Handler) changeLead(w http.ResponseWriter, r *http.Request) {
	err := shared.StillAsSeen(r.Context())
	if err == nil {
		err = h.service.ChangeLead(r.Context(), h.scope(r), routeID(r), LeadChange{Name: r.FormValue("name"), Organization: r.FormValue("organization"), Email: r.FormValue("email"), Phone: r.FormValue("phone"), Source: r.FormValue("source"), Notes: r.FormValue("notes")})
	}
	h.leadPage(w, r, err, "Perubahan disimpan / The changes were saved")
}

func (h *Handler) disqualify(w http.ResponseWriter, r *http.Request) {
	h.leadPage(w, r, h.service.Disqualify(r.Context(), h.scope(r), routeID(r), r.FormValue("reason")), "Prospek dihentikan / The lead was given up")
}

func (h *Handler) reopen(w http.ResponseWriter, r *http.Request) {
	h.leadPage(w, r, h.service.Reopen(r.Context(), h.scope(r), routeID(r)), "Prospek dibuka kembali / The lead is open again")
}

func (h *Handler) changeOpportunity(w http.ResponseWriter, r *http.Request) {
	value, err := shared.ParseOptionalMoney(r.FormValue("expected_value"))
	closes, err2 := parseDate(r.FormValue("close_date"))
	if err = cmp.Or(shared.StillAsSeen(r.Context()), err, err2); err == nil {
		err = h.service.ChangeOpportunity(r.Context(), h.scope(r), routeID(r), OpportunityChange{Name: r.FormValue("name"), ExpectedValue: value, CloseDate: closes})
	}
	h.redirect(w, r, "/crm/opportunities/"+strconv.FormatInt(routeID(r), 10), err, "Perubahan disimpan / The changes were saved")
}

const contactsPerPage = 100

func (h *Handler) contacts(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 1_000_000)
	contacts, err := h.service.Contacts(r.Context(), h.scope(r), r.URL.Query().Get("q"), contactsPerPage+1, (page-1)*contactsPerPage)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	next := 0
	if len(contacts) > contactsPerPage {
		contacts, next = contacts[:contactsPerPage], page+1
	}
	h.page(w, r, "pages/crm/contacts.html", "CRM Contacts", map[string]any{"Contacts": contacts, "Search": r.URL.Query().Get("q"), "Previous": page - 1, "Next": next})
}

func (h *Handler) contact(w http.ResponseWriter, r *http.Request) {
	contact, opportunities, err := h.service.Contact(r.Context(), h.scope(r), routeID(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	h.page(w, r, "pages/crm/contact.html", "CRM Contact", map[string]any{"Contact": contact, "Opportunities": opportunities})
}

// saveContact adds somebody, or corrects the contact in the path.
func (h *Handler) saveContact(w http.ResponseWriter, r *http.Request) {
	id := routeID(r)
	saved, err := int64(0), shared.StillAsSeen(r.Context())
	if err == nil {
		saved, err = h.service.SaveContact(r.Context(), h.scope(r), Contact{ID: id, Name: r.FormValue("name"), Email: r.FormValue("email"), Phone: r.FormValue("phone"), Title: r.FormValue("title"), CustomerID: nullableID(r.FormValue("customer_id"))})
	}
	target := "/crm/contacts"
	if saved = max(saved, id); saved != 0 {
		target += "/" + strconv.FormatInt(saved, 10)
	}
	h.redirect(w, r, target, err, "Kontak disimpan / The contact was saved")
}
func (h *Handler) opportunity(w http.ResponseWriter, r *http.Request) {
	scope := h.scope(r)
	opp, activities, events, err := h.service.Opportunity(r.Context(), scope, routeID(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	stages, err := h.service.Stages(r.Context(), scope)
	if err != nil && h.logger != nil {
		h.logger.Error("crm stages", slog.Any("error", err))
	}
	// Only what comes after its stage can be chosen.
	at := slices.IndexFunc(stages, func(s Stage) bool { return s.ID == opp.StageID })
	next := slices.DeleteFunc(slices.Clone(stages), func(s Stage) bool { return at >= 0 && s.Position <= stages[at].Position })
	h.page(w, r, "pages/crm/opportunity_detail.html", "CRM Opportunity", map[string]any{"Opportunity": opp, "Next": next, "Activities": activities, "Events": events})
}
func (h *Handler) move(w http.ResponseWriter, r *http.Request) {
	stage, _ := strconv.ParseInt(r.FormValue("stage_id"), 10, 64)
	_, err := h.service.Move(r.Context(), h.scope(r), routeID(r), stage, r.FormValue("reason"))
	h.redirect(w, r, "/crm/opportunities/"+strconv.FormatInt(routeID(r), 10), err, "Tahapnya diubah / The stage was changed")
}
func (h *Handler) addActivity(w http.ResponseWriter, r *http.Request) {
	leadID, oppID, contactID := nullableID(r.FormValue("lead_id")), nullableID(r.FormValue("opportunity_id")), nullableID(r.FormValue("contact_id"))
	owner, _ := strconv.ParseInt(r.FormValue("owner_id"), 10, 64)
	due, err := parseTime(r.FormValue("due_at"))
	remind, err2 := parseTime(r.FormValue("reminder_at"))
	if err = cmp.Or(err, err2); err == nil {
		_, err = h.service.AddActivity(r.Context(), h.scope(r), ActivityInput{OwnerID: owner, LeadID: leadID, OpportunityID: oppID, ContactID: contactID, Type: r.FormValue("type"), Subject: r.FormValue("subject"), Body: r.FormValue("body"), DueAt: due, ReminderAt: remind})
	}
	target := "/crm"
	if oppID != nil {
		target = "/crm/opportunities/" + strconv.FormatInt(*oppID, 10)
	} else if leadID != nil {
		target = "/crm/leads/" + strconv.FormatInt(*leadID, 10)
	}
	h.redirect(w, r, target, err, "Aktivitas dicatat / The activity was recorded")
}
func (h *Handler) completeActivity(w http.ResponseWriter, r *http.Request) {
	err := h.service.CompleteActivity(r.Context(), h.scope(r), routeID(r))
	h.redirect(w, r, behind(r), err, "Aktivitas selesai / The activity is done")
}

// behind is the page of the CRM that a form was on.
func behind(r *http.Request) string {
	if from, err := url.Parse(r.Referer()); err == nil && strings.HasPrefix(from.Path, "/crm/") && !strings.Contains(from.Path, "..") {
		return from.Path
	}
	return "/crm"
}

func nullableID(value string) *int64 {
	id, _ := strconv.ParseInt(value, 10, 64)
	if id <= 0 {
		return nil
	}
	return &id
}
func (h *Handler) reassign(w http.ResponseWriter, r *http.Request) {
	owner, _ := strconv.ParseInt(r.FormValue("owner_id"), 10, 64)
	entity := strings.ToUpper(chi.URLParam(r, "entity"))
	err := h.service.Reassign(r.Context(), h.scope(r), entity, routeID(r), owner)
	h.redirect(w, r, behind(r), err, "Penanggung jawab diganti / The owner was changed")
}
func (h *Handler) convertForm(w http.ResponseWriter, r *http.Request) {
	today := shared.BusinessToday()
	h.conversion(w, r, map[string]string{"country": "ID", "quote_date": today.Format(time.DateOnly), "valid_until": today.AddDate(0, 0, 30).Format(time.DateOnly)}, nil, nil)
}

// conversion shows the form that makes a customer, and a quotation, of an opportunity.
func (h *Handler) conversion(w http.ResponseWriter, r *http.Request, values map[string]string, lines []salesshared.FormLine, problem error) {
	opp, _, _, err := h.service.Opportunity(r.Context(), h.scope(r), routeID(r))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	known, err2 := h.service.KnownCustomer(r.Context(), h.scope(r), opp)
	if known != 0 && values["customer_id"] == "" {
		values["customer_id"] = strconv.FormatInt(known, 10)
	}
	data, err := h.forms.Data(r.Context(), company(r), values, lines)
	if err = errors.Join(err, err2); err != nil && h.logger != nil {
		h.logger.Error("choices of a conversion", slog.Any("error", err))
	}
	status := http.StatusOK
	data["Opportunity"], data["Lines"], data["Known"] = opp, lines, known != 0 // no lines: a customer without a quotation
	if problem != nil {
		status, data["Problem"] = http.StatusBadRequest, salesshared.UserMessage(problem)
	}
	h.renderStatus(w, r, "pages/crm/conversion.html", "Convert Opportunity", data, status)
}

func (h *Handler) convert(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	customer, _ := strconv.ParseInt(r.PostFormValue("customer_id"), 10, 64)
	lines, err := h.quoted(r)
	from, err2 := parseDate(r.PostFormValue("quote_date"))
	until, err3 := parseDate(r.PostFormValue("valid_until"))
	var result Conversion
	if err = cmp.Or(err, err2, err3); err == nil {
		in := ConvertInput{OpportunityID: routeID(r), ExistingCustomerID: customer, CustomerName: r.PostFormValue("customer_name"), Country: r.PostFormValue("country"), Currency: strings.ToUpper(strings.TrimSpace(r.PostFormValue("currency"))), Lines: lines, MayPrice: h.may(r, shared.PermSalesPriceOverride)}
		if from != nil {
			in.QuoteDate = *from
		}
		if until != nil {
			in.ValidUntil = *until
		}
		result, err = h.service.Convert(r.Context(), h.scope(r), in)
	}
	if err != nil && salesshared.Named(r.PostForm) {
		if h.logger != nil {
			h.logger.Warn("crm conversion refused", slog.Any("error", err))
		}
		h.conversion(w, r, salesshared.Typed(r.PostForm), salesshared.FormLines(r.PostForm), err)
		return
	}
	target := "/crm/opportunities/" + strconv.FormatInt(routeID(r), 10)
	if err == nil && result.QuotationID > 0 {
		target = "/sales/quotations/" + strconv.FormatInt(result.QuotationID, 10)
	}
	h.redirect(w, r, target, err, "Peluang menjadi pelanggan / The opportunity became a customer")
}

// quoted reads the lines of the quotation, if there are any. Programs may send one with a product_id.
func (h *Handler) quoted(r *http.Request) ([]quotations.CreateQuotationLineReq, error) {
	if !salesshared.Named(r.PostForm) {
		product, _ := strconv.ParseInt(r.PostFormValue("product_id"), 10, 64)
		quantity, err := shared.ParseOptionalAmount(r.PostFormValue("quantity"))
		price, err2 := shared.ParseOptionalMoney(r.PostFormValue("unit_price"))
		if err = cmp.Or(err, err2); err != nil || product <= 0 || quantity <= 0 {
			return nil, err
		}
		return []quotations.CreateQuotationLineReq{{ProductID: product, Quantity: quantity, UOM: r.PostFormValue("uom"), UnitPrice: price, Basis: prices.Basis{Reason: r.PostFormValue("price_reason")}}}, nil
	}
	typed := salesshared.FormLines(r.PostForm)
	if len(typed) == 0 {
		return nil, nil
	}
	understood, err := h.forms.Understand(r.Context(), company(r), strings.TrimSpace(r.PostFormValue("currency")), typed, false)
	return quotations.LinesOf(understood), err
}

func (h *Handler) dashboard(w http.ResponseWriter, r *http.Request) {
	data, err := h.service.WinLoss(r.Context(), h.scope(r))
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.page(w, r, "pages/crm/dashboard.html", "CRM Win/Loss", map[string]any{"WonCount": data.WonCount, "WonValue": data.WonValue, "LostCount": data.LostCount, "LostValue": data.LostValue, "Reasons": data.Reasons})
}
