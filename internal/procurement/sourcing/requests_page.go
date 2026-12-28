package sourcing

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

const requestList = "/procurement/rfqs"

func requestPage(id int64) string { return requestList + "/" + strconv.FormatInt(id, 10) }

// mountRequests registers the pages of requests for quotation.
func (h *Handler) mountRequests(r chi.Router) {
	const supplier = "/rfqs/{id}/suppliers/{supplierID}"
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermProcurementRFQView, shared.PermProcurementRFQManage, shared.PermProcurementRFQAward))
		r.Get("/rfqs", h.listRequests)
		r.Get("/rfqs/{id}", h.showRequest)
	})
	r.Group(func(r chi.Router) {
		r.Use(h.rbac.RequireAll(shared.PermProcurementRFQManage))
		r.Get("/rfqs/new", h.newRequest)
		r.Post("/rfqs", h.saveRequest)
		r.Get("/rfqs/{id}/edit", h.editRequest)
		r.Post("/rfqs/{id}/edit", h.saveRequest)
		r.Post("/rfqs/{id}/send", h.sendRequest)
		r.Post("/rfqs/{id}/cancel", func(w http.ResponseWriter, r *http.Request) {
			h.outcome(w, r, requestPage(pathID(r)), "Permintaan dibatalkan / The request was called off", h.service.CallOff(r.Context(), actorOf(r), pathID(r), r.PostFormValue("was"), r.PostFormValue("reason")))
		})
		r.Get(supplier, func(w http.ResponseWriter, r *http.Request) { h.answerForm(w, r, nil) })
		r.Post(supplier, h.saveAnswer)
		r.Post(supplier+"/send", h.sendRequest)
	})
	r.With(h.rbac.RequireAll(shared.PermProcurementRFQAward)).Post("/rfqs/{id}/award", h.awardRequest)
}

func supplierOf(r *http.Request) int64 { return shared.FormID(chi.URLParam(r, "supplierID")) }

func (h *Handler) listRequests(w http.ResponseWriter, r *http.Request) {
	query, page := r.URL.Query(), pageOf(r)
	state := query.Get("state")
	if !slices.Contains([]string{RequestDraft, RequestIssued, RequestClosed, RequestAwarded, RequestCancelled}, state) {
		state = ""
	}
	filter := sqlc.ListQuotationRequestsParams{CompanyID: actorOf(r).CompanyID, State: state, Search: strings.TrimSpace(query.Get("q")), RowLimit: requestRows + 1, RowOffset: int32((page - 1) * requestRows)} // #nosec G115 -- bounded by pageOf
	rows, err := h.service.q.ListQuotationRequests(r.Context(), filter)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Requests": rows[:min(len(rows), requestRows)], "State": state, "Search": filter.Search, "Manages": h.may(r)(shared.PermProcurementRFQManage)}
	parts(data, page, len(rows) > requestRows)
	h.render(w, r, http.StatusOK, "rfqs", "Permintaan penawaran / Requests for quotation", data)
}

func (h *Handler) showRequest(w http.ResponseWriter, r *http.Request) { h.requestDetail(w, r, nil) }

// requestDetail shows a request, and after a mistake in the award what was chosen.
func (h *Handler) requestDetail(w http.ResponseWriter, r *http.Request, problem error) {
	by := actorOf(r)
	request, err := h.service.Request(r.Context(), by.CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	may := h.may(r)
	open := request.Status == RequestIssued || request.Status == RequestClosed
	form := typed(r)
	if problem == nil {
		form = map[string]string{"kind": "orders", "until": dayText(shared.BusinessToday().AddDate(1, 0, -1))}
	}
	data := map[string]any{"R": request, "Form": form, "Manages": may(shared.PermProcurementRFQManage), "Orders": may("procurement.view"), "Contracts": may(shared.PermProcurementContractView, shared.PermProcurementContractManage),
		"Awards": open && may(shared.PermProcurementRFQAward) && !request.Wrote(by.UserID), "Mine": open && may(shared.PermProcurementRFQAward) && request.Wrote(by.UserID),
		"Waits": request.Status == RequestIssued && request.Waiting() > 0 && !request.Over()}
	if request.Problem != nil {
		data["Uncompared"] = shared.UserMessage(request.Problem)
	}
	if data["Awards"] == true {
		if data["Warehouses"], err = h.choices.Warehouses(r.Context(), by.CompanyID); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	status := http.StatusOK
	if problem != nil {
		h.logger.WarnContext(r.Context(), "award of a request for quotation", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.render(w, r, status, "rfq", request.Number, data)
}

// requestLine is a line of the form as it was typed.
type requestLine struct{ Product, Quantity, Unit, Note, PRLine string }

func requestLines(r *http.Request) (lines []requestLine) {
	for i := range r.PostForm["product"] {
		line := requestLine{Product: column(r, "product", i), Quantity: column(r, "qty", i), Unit: column(r, "unit", i), Note: column(r, "line_note", i), PRLine: column(r, "pr_line_id", i)}
		if line.Product != "" || line.Quantity != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// newRequest proposes the lines of a purchase request.
func (h *Handler) newRequest(w http.ResponseWriter, r *http.Request) {
	form := map[string]string{"until": dayText(shared.BusinessToday().AddDate(0, 0, 7))}
	id := shared.FormID(r.URL.Query().Get("pr_id"))
	if id == 0 {
		h.requestForm(w, r, nil, form, nil, nil, nil)
		return
	}
	company := actorOf(r).CompanyID
	request, err := h.service.q.GetPR(r.Context(), sqlc.GetPRParams{ID: id, CompanyID: pgtype.Int8{Int64: company, Valid: true}})
	if err != nil {
		h.fail(w, r, noRow(err))
		return
	}
	if request.Status != string(procurement.PRStatusSubmitted) {
		h.outcome(w, r, "/procurement/prs", "", ErrMovedOn)
		return
	}
	rows, err := h.service.q.GetPRLines(r.Context(), id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	names := make([]string, len(rows))
	for i, row := range rows {
		names[i] = "#" + strconv.FormatInt(row.ProductID, 10)
	}
	products, err := h.choices.Find(r.Context(), company, names)
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	written, err2 := units.Of(r.Context(), h.service.pool, units.RequestLines, ids)
	if err := errors.Join(err, err2); err != nil {
		h.fail(w, r, err)
		return
	}
	lines := make([]requestLine, len(rows))
	for i, row := range rows {
		wanted, err := row.Qty.Value()
		if err != nil {
			h.fail(w, r, err)
			return
		}
		lines[i] = requestLine{Product: products[names[i]].Label(), Quantity: short(fmt.Sprint(wanted)), Note: row.Note, PRLine: idText(row.ID)}
		if w := written[row.ID]; !w.Base() {
			lines[i].Quantity, lines[i].Unit = strconv.FormatFloat(w.Quantity, 'f', -1, 64), w.Name
		}
	}
	form["pr"] = request.Number
	h.requestForm(w, r, nil, form, lines, []string{idText(request.SupplierID.Int64)}, nil)
}

func (h *Handler) editRequest(w http.ResponseWriter, r *http.Request) {
	request, err := h.service.Request(r.Context(), actorOf(r).CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if request.Status != RequestDraft {
		h.outcome(w, r, requestPage(request.ID), "", ErrMovedOn)
		return
	}
	lines, suppliers := make([]requestLine, len(request.Lines)), make([]string, len(request.Suppliers))
	for i, line := range request.Lines {
		lines[i] = requestLine{Product: choices.Product{SKU: line.Sku, Name: line.Name}.Label(), Quantity: short(line.Quantity), Note: line.Note, PRLine: idText(line.PrLineID)}
		if !line.furtherUnit().Base() {
			lines[i].Unit = line.Unit
		}
	}
	for i, asked := range request.Suppliers {
		suppliers[i] = idText(asked.SupplierID)
	}
	h.requestForm(w, r, &request, map[string]string{"until": dayText(shared.BusinessDate(request.ResponseDueAt.Time)), "commercial_terms": request.Terms}, lines, suppliers, nil)
}

func (h *Handler) requestForm(w http.ResponseWriter, r *http.Request, request *Request, form map[string]string, lines []requestLine, asked []string, problem error) {
	company := actorOf(r).CompanyID
	products, err := h.choices.Products(r.Context(), company)
	suppliers, err2 := h.choices.Suppliers(r.Context(), company)
	if err := errors.Join(err, err2); err != nil {
		h.fail(w, r, err)
		return
	}
	if len(lines) == 0 {
		lines = []requestLine{{}}
	}
	for len(asked) < 3 { // one supplier alone is hardly a comparison
		asked = append(asked, "")
	}
	status, title := http.StatusOK, "Permintaan penawaran baru / New request for quotation"
	if request != nil {
		title = "Ubah permintaan penawaran / Edit request for quotation"
	}
	used := make([]string, len(lines))
	for i, line := range lines {
		used[i] = line.Unit
	}
	data := map[string]any{"Units": choices.UnitNames(products, choices.Buying, used...), "R": request, "Form": form, "Lines": lines, "Blank": requestLine{}, "Asked": asked, "Products": products, "Suppliers": suppliers}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "request for quotation", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.render(w, r, status, "rfq_form", title, data)
}

func (h *Handler) saveRequest(w http.ResponseWriter, r *http.Request) {
	id, by := pathID(r), actorOf(r)
	var was *Request
	if id != 0 {
		request, err := h.service.Request(r.Context(), by.CompanyID, id)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		was = &request
	}
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	lines := requestLines(r)
	in, err := h.readRequest(r, lines, was)
	if stale := shared.StillAsSeen(r.Context()); stale != nil {
		err = stale
	}
	if err == nil {
		id, err = h.service.SaveRequest(shared.OnceOnly(r, "request for quotation"), by, id, in)
	}
	switch {
	case errors.Is(err, shared.ErrSentTwice):
		h.outcome(w, r, requestList, "", err)
	case errors.Is(err, ErrMovedOn), errors.Is(err, ErrNotFound):
		h.outcome(w, r, requestPage(id), "", err)
	case err != nil:
		asked := slices.DeleteFunc(slices.Clone(r.PostForm["supplier_id"]), func(id string) bool { return shared.FormID(id) == 0 })
		h.requestForm(w, r, was, typed(r), lines, asked, err)
	default:
		h.outcome(w, r, requestPage(id), "Permintaan disimpan sebagai draf / The request was saved as a draft", nil)
	}
}

// readRequest understands the form. The products of a draft may not be active any more.
func (h *Handler) readRequest(r *http.Request, lines []requestLine, was *Request) (in RequestInput, err error) {
	in.Terms = field(r, "commercial_terms")
	if in.Until, err = shared.DayOr(r.PostFormValue("until"), time.Time{}); err != nil {
		return in, err
	}
	for _, supplier := range r.PostForm["supplier_id"] {
		if id := shared.FormID(supplier); id != 0 {
			in.Suppliers = append(in.Suppliers, id)
		}
	}
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = line.Product
	}
	found, err := h.choices.Find(r.Context(), actorOf(r).CompanyID, names)
	if err != nil {
		return in, err
	}
	var before []int64
	if was != nil {
		for _, line := range was.Lines {
			before = append(before, line.UnitID)
		}
	}
	for i, line := range lines {
		product, ok := found[line.Product]
		if !ok {
			return in, choices.Problem(i, fmt.Sprintf("produk %q tidak ditemukan", line.Product), fmt.Sprintf("there is no product %q", line.Product))
		}
		if product.Inactive && (was == nil || !slices.ContainsFunc(was.Lines, func(l Wanted) bool { return l.ProductID == product.ID })) {
			return in, choices.Problem(i, fmt.Sprintf("produk %q tidak aktif lagi", product.SKU), fmt.Sprintf("the product %q is not active any more", product.SKU))
		}
		wanted, err := quantity(line.Quantity)
		if err != nil {
			return in, inLine(i, "jumlah", "quantity", err)
		}
		if wanted.Round(4).IsZero() || wanted.Cmp(largest) >= 0 {
			return in, choices.Problem(i, "isi jumlah di atas nol", "enter a quantity above zero")
		}
		unit, err := product.UnitNamed(line.Unit, choices.Buying, before...)
		if err != nil {
			return in, choices.InLine(i, err)
		}
		base, _, written, err := unit.Write(wanted.Float64(), 0, product.Unit, 4)
		if err != nil {
			return in, choices.InLine(i, err)
		}
		in.Lines = append(in.Lines, RequestLineInput{ProductID: product.ID, PRLineID: shared.FormID(line.PRLine), Quantity: fx.Exact(base), Written: written, Note: line.Note})
	}
	return in, nil
}

// sendRequest issues a draft and mails it to its suppliers, or mails an issued one to one of them again.
func (h *Handler) sendRequest(w http.ResponseWriter, r *http.Request) {
	id, supplier, by := pathID(r), supplierOf(r), actorOf(r)
	if supplier == 0 {
		if err := h.service.Issue(r.Context(), by, id, r.PostFormValue("was")); err != nil {
			h.outcome(w, r, requestPage(id), "", err)
			return
		}
	}
	sent, without, err := h.service.Mail(r.Context(), h.mailer, by, id, supplier, r.PostFormValue("once"))
	done := fmt.Sprintf("Dikirim lewat email ke %d pemasok / Sent by email to %d suppliers", sent, sent)
	if len(without) > 0 {
		names := plain(strings.Join(without, ", "))
		done = fmt.Sprintf("Dikirim lewat email ke %d pemasok; tanpa alamat email: %s / Sent by email to %d suppliers; without an email address: %s", sent, names, sent, names)
	}
	h.outcome(w, r, requestPage(id), done, err)
}

func (h *Handler) answerForm(w http.ResponseWriter, r *http.Request, problem error) {
	request, err := h.service.Request(r.Context(), actorOf(r).CompanyID, pathID(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	at := slices.IndexFunc(request.Suppliers, func(a Asked) bool { return a.SupplierID == supplierOf(r) })
	if at < 0 {
		h.fail(w, r, ErrNotFound)
		return
	}
	if request.Status != RequestIssued {
		h.outcome(w, r, requestPage(request.ID), "", ErrMovedOn)
		return
	}
	asked, form := request.Suppliers[at], typed(r)
	if problem == nil {
		form = map[string]string{"answered_on": dayText(shared.BusinessToday()), "currency": request.Base, "note": asked.AnswerNote}
		if asked.AnsweredOn.Valid {
			form["answered_on"] = dayText(asked.AnsweredOn.Time)
		}
		if asked.Offers {
			form["currency"], form["valid_until"], form["payment_terms"], form["reference"] = asked.Currency, dayText(asked.ValidUntil.Time), asked.PaymentTerms, asked.Reference
			for _, line := range request.Lines {
				if offer := line.Offers[at]; offer.ID != 0 {
					key := idText(line.ID)
					form["price_"+key], form["days_"+key], form["note_"+key] = offer.Price, strconv.Itoa(int(offer.Days)), offer.Note
				}
			}
		}
	}
	status, data := http.StatusOK, map[string]any{"R": request, "A": asked, "Form": form}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "answer to a request for quotation", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.render(w, r, status, "rfq_answer", "Jawaban pemasok / Answer of a supplier", data)
}

func (h *Handler) saveAnswer(w http.ResponseWriter, r *http.Request) {
	id, by := pathID(r), actorOf(r)
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	request, err := h.service.Request(r.Context(), by.CompanyID, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	in, err := readAnswer(r, request)
	if err == nil {
		err = h.service.SaveAnswer(r.Context(), by, id, supplierOf(r), r.PostFormValue("was"), in)
	}
	switch {
	case errors.Is(err, ErrMovedOn), errors.Is(err, ErrNotFound):
		h.outcome(w, r, requestPage(id), "", err)
	case err != nil:
		h.answerForm(w, r, err)
	default:
		h.outcome(w, r, requestPage(id), "Jawaban disimpan / The answer was saved", nil)
	}
}

func readAnswer(r *http.Request, request Request) (in AnswerInput, err error) {
	in = AnswerInput{Declined: r.PostForm.Has("declined"), PaymentTerms: field(r, "payment_terms"), Referred: field(r, "reference"), Note: field(r, "note"), Lines: map[int64]OfferInput{}}
	if in.On, err = shared.DayOr(r.PostFormValue("answered_on"), time.Time{}); err != nil {
		return in, err
	}
	if in.Declined {
		return in, nil
	}
	if in.Currency, err = currencyOf(r.PostFormValue("currency")); err != nil {
		return in, err
	}
	if in.ValidUntil, err = shared.DayOr(r.PostFormValue("valid_until"), time.Time{}); err != nil {
		return in, err
	}
	for i, line := range request.Lines {
		key := idText(line.ID)
		price, days := field(r, "price_"+key), field(r, "days_"+key)
		if price == "" {
			if days != "" && days != "0" {
				return in, choices.Problem(i, "isi harganya", "enter the price")
			}
			continue
		}
		offer := OfferInput{Note: field(r, "note_"+key)}
		if offer.Price, err = amount(price); err != nil {
			return in, inLine(i, "harga", "price", err)
		}
		if offer.Price.Cmp(largest) >= 0 {
			return in, choices.Problem(i, "harganya terlalu besar", "the price is too large")
		}
		if days != "" {
			if offer.Days, err = strconv.Atoi(days); err != nil || offer.Days < 0 || offer.Days > 3650 {
				return in, choices.Problem(i, "isi hari pengiriman antara 0 dan 3650", "enter the days of delivery between 0 and 3650")
			}
		}
		in.Lines[line.ID] = offer
	}
	return in, nil
}

func (h *Handler) awardRequest(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	id := pathID(r)
	in := AwardInput{All: shared.FormID(r.PostFormValue("supplier_id")), Contract: field(r, "kind") == "contracts", Warehouse: shared.FormID(r.PostFormValue("expected_warehouse_id")), Reason: field(r, "reason"), Lines: map[int64]int64{}}
	for name := range r.PostForm {
		if line, found := strings.CutPrefix(name, "offer_"); found {
			in.Lines[shared.FormID(line)] = shared.FormID(r.PostFormValue(name))
		}
	}
	until, err := shared.DayOr(r.PostFormValue("until"), time.Time{})
	if err == nil {
		in.Until = until
		err = h.service.AwardRequest(shared.OnceOnly(r, "award"), actorOf(r), id, r.PostFormValue("was"), in)
	}
	switch {
	case errors.Is(err, ErrMovedOn), errors.Is(err, ErrNotFound), errors.Is(err, ErrOwnAnswers), errors.Is(err, shared.ErrSentTwice):
		h.outcome(w, r, requestPage(id), "", err)
	case err != nil:
		h.requestDetail(w, r, err)
	default:
		h.outcome(w, r, requestPage(id), "Pemenang dipilih; hasilnya draf yang masih disetujui seperti biasa / The request was awarded; what came of it are drafts, which are approved as usual", nil)
	}
}
