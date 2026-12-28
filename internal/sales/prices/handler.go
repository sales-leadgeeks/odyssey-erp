package prices

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const (
	listsPage  = "/sales/price-lists"
	groupsPage = "/sales/customer-groups"
)

// Handler serves the pages of price lists and customer groups, and tells forms what holds.
type Handler struct {
	logger    *slog.Logger
	lists     *Lists
	choices   *choices.Service
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
}

// NewHandler builds a Handler.
func NewHandler(logger *slog.Logger, lists *Lists, templates *view.Engine, csrf *shared.CSRFManager, rights rbac.Middleware) *Handler {
	return &Handler{logger, lists, choices.NewService(lists.pool), templates, csrf, rights}
}

// MountRoutes mounts them below /sales.
func (h *Handler) MountRoutes(r chi.Router) {
	r.With(h.rbac.RequireAny(shared.PermQuotationCreate, shared.PermQuotationEdit, shared.PermSalesOrderCreate, shared.PermSalesOrderEdit, shared.PermCRMConvert)).Get("/prices", h.holds)
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermSalesPriceManage))
		r.Get("/price-lists", h.index)
		r.Post("/price-lists", h.does(func(a act) (string, string, error) {
			from, err := a.day("valid_from")
			if err != nil {
				return listsPage, "", err
			}
			id, period, err := h.lists.Create(a.r.Context(), a.company, a.user, a.text("name"), a.text("currency"), from)
			if err != nil {
				return listsPage, "", err
			}
			return validityPage(id, period), "Daftar dibuat; isi harganya, lalu rilis / The list was made; fill in its prices, then release it", nil
		}))
		r.Get("/price-lists/{id}", h.list)
		r.Post("/price-lists/{id}/edit", h.does(func(a act) (string, string, error) {
			return listPage(a.id("id")), "Perubahan disimpan / The change was saved", h.lists.Change(a.r.Context(), a.company, a.user, a.id("id"), a.text("name"), a.text("is_default") == "1")
		}))
		r.Post("/price-lists/{id}/customers", h.does(func(a act) (string, string, error) {
			return listPage(a.id("id")), "Pelanggan memakai daftar ini / The customer has this list", h.lists.Give(a.r.Context(), a.company, a.user, a.id("id"), number(a.r.PostFormValue("customer_id")), true)
		}))
		r.Post("/price-lists/{id}/customers/{customer}/remove", h.does(func(a act) (string, string, error) {
			return listPage(a.id("id")), "Pelanggan tidak lagi memakai daftar ini / The customer no longer has this list", h.lists.Give(a.r.Context(), a.company, a.user, a.id("id"), a.id("customer"), false)
		}))
		r.Post("/price-lists/{id}/from", h.does(func(a act) (string, string, error) {
			from, to, err := a.days()
			if err != nil {
				return listPage(a.id("id")), "", err
			}
			period, err := h.lists.AddPeriod(a.r.Context(), a.company, a.user, a.id("id"), from, to)
			if err != nil {
				return listPage(a.id("id")), "", err
			}
			return validityPage(a.id("id"), period), "Masa berlaku baru dibuat dengan harga yang ada; ubah, lalu rilis / A new validity was made with the present prices; change them, then release it", nil
		}))
		r.Get("/price-lists/{id}/from/{period}", h.period)
		change := func(action, said string, do func(a act, list, period int64) error) {
			r.Post("/price-lists/{id}/from/{period}"+action, h.does(func(a act) (string, string, error) {
				return validityPage(a.id("id"), a.id("period")), said, do(a, a.id("id"), a.id("period"))
			}))
		}
		change("/days", "Perubahan disimpan / The change was saved", func(a act, list, period int64) error {
			from, to, err := a.days()
			if err != nil {
				return err
			}
			return h.lists.SetDays(a.r.Context(), a.company, a.user, list, period, from, to)
		})
		change("/prices", "Harga disimpan / The price was saved", h.setPrice)
		change("/prices/{line}/remove", "Harga dihapus / The price was removed", func(a act, list, period int64) error {
			return h.lists.RemovePrice(a.r.Context(), a.company, a.user, list, period, a.id("line"))
		})
		r.Get("/price-lists/template", h.template)
		r.Post("/price-lists/{id}/from/{period}/file", h.fill)
		change("/release", "Harga dirilis / The prices are released", func(a act, list, period int64) error {
			return h.lists.Release(a.r.Context(), a.company, a.user, list, period)
		})
		change("/withdraw", "Rilis ditarik; ini draf lagi / The release was taken back; it is a draft again", func(a act, list, period int64) error {
			return h.lists.Withdraw(a.r.Context(), a.company, a.user, list, period)
		})
		change("/end", "Hari terakhir disimpan / The last day was saved", func(a act, list, period int64) error {
			last, err := a.day("valid_to")
			if err != nil {
				return err
			}
			return h.lists.End(a.r.Context(), a.company, a.user, list, period, last)
		})
		r.Post("/price-lists/{id}/from/{period}/remove", h.does(func(a act) (string, string, error) {
			err := h.lists.RemoveDraft(a.r.Context(), a.company, a.user, a.id("id"), a.id("period"))
			if err != nil {
				return validityPage(a.id("id"), a.id("period")), "", err
			}
			return listPage(a.id("id")), "Draf dihapus / The draft was removed", nil
		}))

		r.Get("/customer-groups", h.groups)
		r.Post("/customer-groups", h.does(func(a act) (string, string, error) {
			id, err := h.lists.SaveGroup(a.r.Context(), a.company, a.user, 0, a.text("name"), number(a.r.PostFormValue("price_list_id")))
			if err != nil {
				return groupsPage, "", err
			}
			return groupPage(id), "Kelompok dibuat / The group was made", nil
		}))
		r.Get("/customer-groups/{id}", h.group)
		r.Post("/customer-groups/{id}/edit", h.does(func(a act) (string, string, error) {
			_, err := h.lists.SaveGroup(a.r.Context(), a.company, a.user, a.id("id"), a.text("name"), number(a.r.PostFormValue("price_list_id")))
			return groupPage(a.id("id")), "Perubahan disimpan / The change was saved", err
		}))
		r.Post("/customer-groups/{id}/customers", h.does(func(a act) (string, string, error) {
			return groupPage(a.id("id")), "Pelanggan masuk kelompok ini / The customer is in this group", h.lists.Join(a.r.Context(), a.company, a.user, a.id("id"), number(a.r.PostFormValue("customer_id")), true)
		}))
		r.Post("/customer-groups/{id}/customers/{customer}/remove", h.does(func(a act) (string, string, error) {
			return groupPage(a.id("id")), "Pelanggan keluar dari kelompok ini / The customer has left this group", h.lists.Join(a.r.Context(), a.company, a.user, a.id("id"), a.id("customer"), false)
		}))
	})
}

func listPage(id int64) string  { return listsPage + "/" + strconv.FormatInt(id, 10) }
func groupPage(id int64) string { return groupsPage + "/" + strconv.FormatInt(id, 10) }
func validityPage(list, period int64) string {
	return listPage(list) + "/from/" + strconv.FormatInt(period, 10)
}

// act is a form that somebody has sent.
type act struct {
	r             *http.Request
	company, user int64
}

func (a act) id(name string) int64    { return number(chi.URLParam(a.r, name)) }
func (a act) text(name string) string { return strings.TrimSpace(a.r.PostFormValue(name)) }

func number(text string) int64 {
	n, _ := strconv.ParseInt(text, 10, 64)
	return n
}

func (a act) day(name string) (time.Time, error) {
	day, err := time.Parse(time.DateOnly, a.text(name))
	if err != nil || day.Year() < 2000 || day.Year() > 2199 {
		return day, said("Isi tanggalnya", "Enter the day")
	}
	return day, nil
}

func (a act) days() (from time.Time, to *time.Time, err error) {
	if from, err = a.day("valid_from"); err == nil && a.text("valid_to") != "" {
		var last time.Time
		last, err = a.day("valid_to")
		to = &last
	}
	return from, to, err
}

// does handles a form: do says where to go on and what to say if there is no error. If one of answered has written an
// answer, that is all.
func (h *Handler) does(do func(a act) (next, said string, err error), answered ...func() bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, ok := shared.IdentityFromContext(r.Context())
		if !ok {
			shared.WriteHTTPError(w, http.StatusForbidden, "")
			return
		}
		err := shared.StillAsSeen(r.Context())
		next, message := r.URL.Path, ""
		if err == nil {
			next, message, err = do(act{r, who.CompanyID, who.UserID})
		} else {
			next = strings.TrimSuffix(next, "/edit")
		}
		for _, done := range answered {
			if err == nil && done() {
				return
			}
		}
		flash := shared.FlashMessage{Kind: "success", Message: message}
		if errors.Is(err, shared.ErrNotFound) {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		if err != nil {
			h.logger.WarnContext(r.Context(), "price lists", slog.String("path", r.URL.Path), slog.Any("error", err))
			flash = shared.FlashMessage{Kind: "error", Message: shared.UserMessage(err)}
		}
		shared.SessionFromContext(r.Context()).AddFlash(flash)
		http.Redirect(w, r, next, http.StatusSeeOther)
	}
}

func (h *Handler) setPrice(a act, list, period int64) error {
	found, err := h.choices.Find(a.r.Context(), a.company, []string{a.text("product")})
	if err != nil {
		return err
	}
	product, ok := found[a.text("product")]
	if !ok {
		return said("Produk ini tidak ditemukan", "There is no such product")
	}
	quantity, err := shared.ParseOptionalAmount(a.text("min_quantity"))
	price, err2 := shared.ParseOptionalMoney(a.text("price"))
	if err = cmp.Or(err, err2); err != nil {
		return err
	}
	unit, err := product.UnitNamed(a.text("unit"), choices.Selling)
	if err != nil {
		return err
	}
	return h.lists.SetPrice(a.r.Context(), a.company, a.user, list, period, product.ID, unit, quantity, price)
}

// show renders a page with what read finds.
func (h *Handler) show(w http.ResponseWriter, r *http.Request, page, title, menu string, read func(company int64, data map[string]any) error) {
	h.showStatus(w, r, http.StatusOK, page, title, menu, read)
}

func (h *Handler) showStatus(w http.ResponseWriter, r *http.Request, status int, page, title, menu string, read func(company int64, data map[string]any) error) {
	who, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	data := map[string]any{"Today": today()}
	err := read(who.CompanyID, data)
	if errors.Is(err, shared.ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	if err == nil {
		sess := shared.SessionFromContext(r.Context())
		token, _ := h.csrf.EnsureToken(r.Context(), sess)
		err = h.templates.RenderStatus(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: menu, Data: data}, status)
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "price lists", slog.String("path", r.URL.Path), slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

func (h *Handler) index(w http.ResponseWriter, r *http.Request) {
	h.show(w, r, "pages/sales/price_lists.html", "Daftar harga / Price lists", listsPage, func(company int64, data map[string]any) error {
		lists, err := h.lists.All(r.Context(), company)
		base, err2 := h.choices.BaseCurrency(r.Context(), company)
		data["Lists"], data["Base"] = lists, base
		return errors.Join(err, err2)
	})
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	id := number(chi.URLParam(r, "id"))
	h.show(w, r, "pages/sales/price_list.html", "Daftar harga / Price list", listsPage, func(company int64, data map[string]any) error {
		list, err := h.lists.Get(r.Context(), company, id)
		if err != nil {
			return err
		}
		periods, err := h.lists.Periods(r.Context(), company, id)
		members, err2 := h.lists.Customers(r.Context(), company)
		groups, err3 := h.lists.Groups(r.Context(), company)
		data["List"], data["Periods"] = list, periods
		data["Have"], data["Others"] = split(members, func(m Member) bool { return m.ListID == id })
		data["Groups"] = slices.DeleteFunc(groups, func(g Group) bool { return g.ListID != id })
		return errors.Join(err, err2, err3)
	})
}

func split(all []Member, has func(Member) bool) (with, without []Member) {
	for _, m := range all {
		if has(m) {
			with = append(with, m)
		} else {
			without = append(without, m)
		}
	}
	return with, without
}

func (h *Handler) template(w http.ResponseWriter, r *http.Request) {
	spreadsheet := r.URL.Query().Get("format") != "csv"
	kind, ending := importfile.TypeCSV, ".csv"
	if spreadsheet {
		kind, ending = importfile.TypeXLSX, ".xlsx"
	}
	var out bytes.Buffer
	if err := importfile.WriteTemplate(&out, spreadsheet, fileColumns()); err != nil {
		h.logger.ErrorContext(r.Context(), "template of prices", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Disposition", `attachment; filename="odyssey-prices`+ending+`"`)
	_, _ = w.Write(out.Bytes())
}

// fill takes the prices of a file, or shows the page again with what is wrong in it.
func (h *Handler) fill(w http.ResponseWriter, r *http.Request) {
	file, header, err := r.FormFile("file")
	if err != nil {
		h.does(func(a act) (string, string, error) {
			return validityPage(a.id("id"), a.id("period")), "", said("Pilih berkas CSV atau XLSX", "Choose a CSV or XLSX file")
		})(w, r)
		return
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, importfile.Largest+1))
	var wrong []string
	var count int
	h.does(func(a act) (string, string, error) {
		page := validityPage(a.id("id"), a.id("period"))
		if err != nil {
			return page, "", err
		}
		table, err := h.lists.Fill(r.Context(), a.company, a.user, a.id("id"), a.id("period"), header.Filename, content, a.text("instead") == "1")
		if wrong, count = problems(table, err), table.Wrong(); wrong != nil {
			return "", "", nil
		}
		return page, fmt.Sprintf("%d harga diisi dari berkas / %d prices were filled in from the file", len(table.Rows), len(table.Rows)), err
	}, func() bool {
		if wrong == nil {
			return false
		}
		h.validity(w, r, http.StatusUnprocessableEntity, wrong, count)
		return true
	})(w, r)
}

func (h *Handler) period(w http.ResponseWriter, r *http.Request) {
	h.validity(w, r, http.StatusOK, nil, 0)
}

// validity shows one, with what is wrong in a file that somebody has sent for it.
func (h *Handler) validity(w http.ResponseWriter, r *http.Request, status int, wrong []string, count int) {
	id, period := number(chi.URLParam(r, "id")), number(chi.URLParam(r, "period"))
	search := strings.TrimSpace(r.URL.Query().Get("q"))
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = min(max(page, 1), 1_000_000)
	h.showStatus(w, r, status, "pages/sales/price_validity.html", "Harga / Prices", listsPage, func(company int64, data map[string]any) error {
		list, err := h.lists.Get(r.Context(), company, id)
		if err != nil {
			return err
		}
		validity, lines, matching, err := h.lists.Period(r.Context(), company, id, period, search, page-1)
		if err != nil {
			return err
		}
		data["List"], data["Period"], data["Lines"] = list, validity, lines
		data["Search"], data["Page"], data["Pages"], data["Matching"] = search, page, max(1, (matching+PageSize-1)/PageSize), matching
		data["Before"], data["After"] = page-1, page+1
		data["Wrong"], data["WrongRows"], data["Most"] = wrong, count, mostPrices
		if validity.Released == nil {
			// With more than these the page gets too large, and people know the code or have a file.
			var products []choices.Product
			if products, err = h.choices.Products(r.Context(), company); len(products) <= 1000 {
				data["Products"] = products
			}
			data["Units"] = choices.UnitNames(products, choices.Selling)
		}
		return err
	})
}

func (h *Handler) groups(w http.ResponseWriter, r *http.Request) {
	h.show(w, r, "pages/sales/customer_groups.html", "Kelompok pelanggan / Customer groups", listsPage, func(company int64, data map[string]any) error {
		groups, err := h.lists.Groups(r.Context(), company)
		lists, err2 := h.lists.All(r.Context(), company)
		data["Groups"], data["Lists"] = groups, lists
		return errors.Join(err, err2)
	})
}

func (h *Handler) group(w http.ResponseWriter, r *http.Request) {
	id := number(chi.URLParam(r, "id"))
	h.show(w, r, "pages/sales/customer_group.html", "Kelompok pelanggan / Customer group", listsPage, func(company int64, data map[string]any) error {
		group, err := h.lists.Group(r.Context(), company, id)
		if err != nil {
			return err
		}
		lists, err := h.lists.All(r.Context(), company)
		members, err2 := h.lists.Customers(r.Context(), company)
		data["Group"], data["Lists"] = group, lists
		data["Have"], data["Others"] = split(members, func(m Member) bool { return m.GroupID == id })
		return errors.Join(err, err2)
	})
}

// holds tells the form of a quotation or an order which price holds for each of its lines.
func (h *Handler) holds(w http.ResponseWriter, r *http.Request) {
	who, ok := shared.IdentityFromContext(r.Context())
	if !ok {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	query := r.URL.Query()
	named, typed := query["product"], query["quantity"]
	day, err := time.Parse(time.DateOnly, query.Get("day"))
	if err != nil || len(named) != len(typed) || len(named) > 500 || len(query.Get("currency")) != 3 {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	found, err := h.choices.Find(r.Context(), who.CompanyID, named)
	asked := make([]Asked, len(named))
	for i := range named {
		product := found[named[i]]
		asked[i].ProductID = product.ID
		if in := query["unit"]; len(in) == len(named) {
			asked[i].Unit, _ = product.UnitNamed(in[i], choices.Selling) // or it is not typed yet
		}
		asked[i].Quantity, _ = shared.ParseOptionalAmount(typed[i])
		asked[i].Pieces, _ = asked[i].Unit.ToBase(asked[i].Quantity, product.Unit)
	}
	var held []Held
	if err == nil {
		held, err = Find(r.Context(), h.lists.pool, Terms{CompanyID: who.CompanyID, CustomerID: number(query.Get("customer_id")), Currency: query.Get("currency"), Day: day}, asked)
	}
	if err != nil {
		h.logger.ErrorContext(r.Context(), "prices of a form", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	type answer struct {
		Known  bool   `json:"known"` // the product
		Price  string `json:"price"` // empty: none in this currency
		Source string `json:"source"`
		List   string `json:"list"`
	}
	answers := make([]answer, len(held))
	for i, p := range held {
		answers[i] = answer{Known: asked[i].ProductID != 0, Source: p.Source, List: p.List}
		if p.Source != "" {
			answers[i].Price = strconv.FormatFloat(p.Price, 'f', -1, 64)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(answers)
}
