package qmshttp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

func (h *Handler) listInspections(w http.ResponseWriter, r *http.Request) {
	status, module := oneOf(r.URL.Query().Get("status"), inspectionStates), oneOf(r.URL.Query().Get("reference_module"), inspectionModules)
	inspections, err := h.service.ListInspections(r.Context(), currentCompany(r), status, module, 200, 0)
	if err != nil {
		h.failed(w, r, err, nil)
		return
	}
	h.render(w, r, "pages/qms/inspections.html", "Pemeriksaan mutu / Quality inspections", map[string]any{"Inspections": inspections, "Status": status, "States": inspectionStates, "Module": module, "Modules": inspectionModules,
		"Plans": h.may(r, shared.PermQMSInspectionExecute, shared.PermQMSAdmin)})
}

func (h *Handler) getInspection(w http.ResponseWriter, r *http.Request) {
	h.inspectionPage(w, r, nil, nil)
}

// inspectionPage shows an inspection, with what somebody typed if it was refused.
func (h *Handler) inspectionPage(w http.ResponseWriter, r *http.Request, answers map[int64]qms.Answer, problem error) {
	company := currentCompany(r)
	inspection, err := h.service.GetInspection(r.Context(), parseInt64(chi.URLParam(r, "id")), company)
	if err != nil {
		h.failed(w, r, err, qms.ErrInspectionNotFound)
		return
	}
	results, err := h.service.ListInspectionResults(r.Context(), inspection.ID, company)
	goods, err2 := h.service.GoodsOf(r.Context(), company, inspection.ID)
	criteria, err3 := h.service.CriteriaOf(r.Context(), inspection)
	decided, err4 := h.service.DecisionsOf(r.Context(), by(r), inspection)
	var further []units.Unit
	var err5 error
	if len(decided.Waiting) > 0 {
		further, _, err5 = h.unitsOf(r.Context(), inspection)
	}
	if err := errors.Join(err, err2, err3, err4, err5); err != nil {
		h.failed(w, r, err, nil)
		return
	}
	data := map[string]any{"Inspection": inspection, "Results": results, "Goods": goods, "Criteria": criteria, "Answers": answers, "Open": inspection.Status == "PLANNED" || inspection.Status == "IN_PROGRESS",
		"ResultRows": make([]struct{}, inspectionResultFormRows), "Decided": decided, "Units": further, "Decides": h.may(r, shared.PermQMSGoodsDecide), "Holds": h.may(r, shared.PermQMSHoldView), "Executes": h.may(r, shared.PermQMSInspectionExecute, shared.PermQMSAdmin)}
	status := http.StatusOK
	if problem != nil {
		h.logger.WarnContext(r.Context(), "inspection", slog.Int64("inspection_id", inspection.ID), slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, qms.UserMessage(problem)
	}
	h.renderStatus(w, r, status, "inspection_detail", inspection.Name, data)
}

// inspectionResultFormRows is the number of blank result rows the detail
// page offers; fully blank rows are skipped on post.
const inspectionResultFormRows = 5

// parseInspectionResults reads the parallel result arrays of the results
// form. Every array must have the same length (a mismatch is an error, the
// caller answers 400); rows whose fields are all blank are skipped, and
// is_conforming[] must parse as a boolean.
func parseInspectionResults(form url.Values) ([]qms.InspectionResultInput, error) {
	names := form["characteristic_name[]"]
	expected := form["expected_value[]"]
	actual := form["actual_value[]"]
	conforming := form["is_conforming[]"]
	notes := form["notes[]"]
	n := len(names)
	if len(expected) != n || len(actual) != n || len(conforming) != n || len(notes) != n {
		return nil, fmt.Errorf("result arrays differ in length: characteristic_name[]=%d expected_value[]=%d actual_value[]=%d is_conforming[]=%d notes[]=%d",
			n, len(expected), len(actual), len(conforming), len(notes))
	}
	results := make([]qms.InspectionResultInput, 0, n)
	for i := 0; i < n; i++ {
		if strings.TrimSpace(names[i]) == "" && strings.TrimSpace(expected[i]) == "" &&
			strings.TrimSpace(actual[i]) == "" && strings.TrimSpace(notes[i]) == "" {
			continue
		}
		ok, err := strconv.ParseBool(strings.TrimSpace(conforming[i]))
		if err != nil {
			return nil, fmt.Errorf("is_conforming[%d]: %q is not a boolean", i, conforming[i])
		}
		results = append(results, qms.InspectionResultInput{
			CharacteristicName: names[i],
			ExpectedValue:      expected[i],
			ActualValue:        actual[i],
			IsConforming:       ok,
			Notes:              notes[i],
		})
	}
	return results, nil
}

// recordInspectionResults posts the results of an inspection of the active
// company (qms.inspection.execute). One with a plan is answered criterion by
// criterion; for any other the inspector writes the characteristics. Malformed
// arrays are a 400; an unknown or foreign inspection a 404.
func (h *Handler) recordInspectionResults(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	id := parseInt64(chi.URLParam(r, "id"))
	if id <= 0 {
		http.NotFound(w, r)
		return
	}
	location := "/qms/inspections/" + strconv.FormatInt(id, 10)
	answers := map[int64]qms.Answer{}
	for name := range r.PostForm {
		if criterion, found := strings.CutPrefix(name, "value-"); found {
			answers[parseInt64(criterion)] = qms.Answer{Value: r.PostForm.Get(name), Note: r.PostForm.Get("note-" + criterion)}
		}
	}
	var inspection qms.Inspection
	var err error
	if len(answers) > 0 {
		inspection, err = h.service.AnswerInspection(r.Context(), by(r), id, answers)
	} else {
		var results []qms.InspectionResultInput
		if results, err = parseInspectionResults(r.PostForm); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		inspection, err = h.service.RecordInspectionResults(r.Context(), id, currentCompany(r), results, currentUser(r))
	}
	switch {
	case errors.Is(err, qms.ErrInspectionNotFound):
		http.NotFound(w, r)
		return
	case err != nil && len(answers) > 0:
		h.inspectionPage(w, r, answers, err)
		return
	case err != nil:
		h.logger.Warn("record inspection results", slog.Any("error", err))
		h.redirectWithFlash(w, r, location, "danger", qms.UserMessage(err))
		return
	}
	switch {
	case inspection.Status == qms.InspectionStatusFailed:
		h.redirectWithFlash(w, r, location, "warning", "Pemeriksaan gagal; barangnya tidak ada lagi di gudang itu, jadi tidak ada yang ditahan / Inspection failed; none of its goods are left in that warehouse, so nothing is on hold")
	case inspection.Status != qms.InspectionStatusHold:
		h.redirectWithFlash(w, r, location, "success", "Pemeriksaan lulus / Inspection passed")
	case inspection.Quantity != "" && h.nothingThere(r, inspection):
		h.redirectWithFlash(w, r, location, "warning", "Pemeriksaan gagal; barangnya tidak ditemukan saat dihitung, dan ditahan begitu ditemukan / Inspection failed; a count did not find its goods, which are on hold as soon as one does")
	case inspection.Quantity != "":
		h.redirectWithFlash(w, r, location, "warning", "Pemeriksaan gagal; barangnya ditahan sampai orang lain memutuskan apa jadinya / Inspection failed; its goods are on hold until somebody else decides what becomes of them")
	default:
		h.redirectWithFlash(w, r, location, "warning", "Pemeriksaan gagal: dibuat penahanan mutu dan laporan ketidaksesuaian / Inspection failed: a quality hold and an NCR were raised")
	}
}

// unitsOf are the further units of the goods of an inspection that somebody can count in, and the base unit.
func (h *Handler) unitsOf(ctx context.Context, inspection qms.Inspection) (further []units.Unit, base string, err error) {
	name := "#" + strconv.FormatInt(inspection.ProductID, 10)
	found, err := choices.NewService(h.pool).Find(ctx, inspection.CompanyID, []string{name})
	for _, u := range found[name].Units {
		if u.Active {
			further = append(further, u.Unit)
		}
	}
	return further, found[name].Unit, err
}

// decide carries out what somebody has decided about goods that failed.
func (h *Handler) decide(ctx context.Context, r *http.Request, id int64) error {
	in := qms.Decision{By: by(r), InspectionID: id, HoldID: parseInt64(r.PostFormValue("goods")), WarehouseID: parseInt64(r.PostFormValue("warehouse_id")), Lot: r.PostFormValue("lot"), What: r.PostFormValue("decision"), Quantity: r.PostFormValue("quantity"), Reason: r.PostFormValue("reason"), ReceiptID: parseInt64(r.PostFormValue("receipt")), Seen: r.PostFormValue("waiting")}
	for _, piece := range r.PostForm["serial"] {
		in.Serials = append(in.Serials, parseInt64(piece))
	}
	if chosen := parseInt64(r.PostFormValue("unit")); chosen > 0 {
		inspection, err := h.service.GetInspection(ctx, id, in.CompanyID)
		if err != nil {
			return err
		}
		further, base, err := h.unitsOf(ctx, inspection)
		if err != nil {
			return err
		}
		at := slices.IndexFunc(further, func(u units.Unit) bool { return u.ID == chosen })
		if at < 0 {
			return shared.NewValidationError("", "Produk ini tidak memiliki satuan itu / This product does not have that unit")
		}
		quantity, err := shared.ParseAmount(in.Quantity)
		if err != nil {
			return err
		}
		if quantity, err = further[at].ToBase(quantity, base); err != nil {
			return err
		}
		in.Quantity = fx.Exact(quantity).String()
	}
	return h.service.Decide(shared.OnceOnly(r, "decision on goods"), in)
}

// nothingThere says that a failed inspection has nothing on hold now.
func (h *Handler) nothingThere(r *http.Request, inspection qms.Inspection) bool {
	goods, err := h.service.GoodsOf(r.Context(), inspection.CompanyID, inspection.ID)
	if err != nil {
		h.logger.WarnContext(r.Context(), "goods of an inspection", slog.Int64("inspection_id", inspection.ID), slog.Any("error", err))
	}
	return err == nil && !goods.Held
}

func (h *Handler) newInspection(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	form := map[string]string{}
	for _, field := range []string{"product", "lot", "warehouse_id"} { // the page of lots leads here
		form[field] = query.Get(field)
	}
	if form["product"] != "" {
		form["reference_module"] = "INVENTORY"
	}
	h.inspectionForm(w, r, form, nil)
}

func (h *Handler) inspectionForm(w http.ResponseWriter, r *http.Request, form map[string]string, problem error) {
	company, lists := currentCompany(r), choices.NewService(h.pool)
	colleagues, err := lists.Colleagues(r.Context(), company)
	documents, err2 := lists.Inspectable(r.Context(), company)
	products, err3 := lists.Products(r.Context(), company)
	warehouses, err4 := lists.Warehouses(r.Context(), company)
	if err := errors.Join(err, err2, err3, err4); err != nil {
		h.failed(w, r, err, nil)
		return
	}
	data := map[string]any{"Form": form, "Modules": inspectionModules, "Colleagues": colleagues, "Documents": documents, "Products": products, "Warehouses": warehouses}
	status := http.StatusOK
	if problem != nil {
		h.logger.WarnContext(r.Context(), "plan an inspection", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, qms.UserMessage(problem)
	}
	h.renderStatus(w, r, status, "inspection_new", "Pemeriksaan baru / New inspection", data)
}

func (h *Handler) createInspection(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	id, err := h.planInspection(r)
	if err != nil {
		form := map[string]string{}
		for name := range r.PostForm {
			form[name] = strings.TrimSpace(r.PostForm.Get(name))
		}
		h.inspectionForm(w, r, form, err)
		return
	}
	h.redirectWithFlash(w, r, "/qms/inspections/"+strconv.FormatInt(id, 10), "success", "Pemeriksaan direncanakan / Inspection planned")
}

// planInspection plans one of a document, of goods in stock, or of anything else.
func (h *Handler) planInspection(r *http.Request) (int64, error) {
	field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	company, lists := currentCompany(r), choices.NewService(h.pool)
	inspector := optionalID(field("inspector_id"))
	if err := lists.CheckColleague(r.Context(), company, inspector); err != nil {
		return 0, err
	}
	var at *time.Time
	if text := field("scheduled_at"); text != "" {
		day, err := time.ParseInLocation("2006-01-02T15:04", text, shared.BusinessLocation)
		if err != nil {
			return 0, errDate
		}
		at = &day
	}
	product, reference, module := field("product"), field("reference"), cmp.Or(oneOf(field("reference_module"), inspectionModules), "OTHER")
	if module != "INVENTORY" && (product != "" || field("lot") != "" || field("quantity") != "") {
		return 0, shared.NewValidationError("", "Produk, lot, dan jumlah hanya untuk barang di gudang / A product, a lot and a quantity are for goods in stock only")
	}
	if module == "INVENTORY" {
		if product == "" {
			return 0, shared.NewValidationError("", "Isi produk, gudang, dan jumlahnya / Enter the product, the warehouse and the quantity")
		}
		found, err := lists.Find(r.Context(), company, []string{product})
		if err != nil {
			return 0, err
		}
		named, ok := found[product]
		if !ok {
			return 0, qms.ErrProductNotFound
		}
		in := qms.StockInspection{By: by(r), Name: field("name"), Description: field("description"), ProductID: named.ID, WarehouseID: parseInt64(field("warehouse_id")), Lot: field("lot"), Quantity: field("quantity"), At: at}
		if inspector != nil {
			in.InspectorID = *inspector
		}
		return h.service.InspectStock(shared.OnceOnly(r, "inspect stock"), in)
	}
	req := qms.CreateInspectionRequest{CompanyID: company, Name: field("name"), Description: field("description"), ReferenceModule: module, InspectorID: inspector, ScheduledAt: at, ActorID: currentUser(r)}
	if req.Name == "" || len(req.Name) > 200 {
		return 0, shared.NewValidationError("", "Beri pemeriksaan ini nama, paling banyak 200 huruf / Give this inspection a name, at most 200 letters")
	}
	if reference != "" {
		kind := map[string]string{qms.HoldModuleGRN: choices.GoodsReceipt, qms.HoldModuleWorkOrder: choices.WorkOrder}[module]
		if kind == "" {
			return 0, shared.NewValidationError("", "Hanya pemeriksaan penerimaan dan produksi yang menyebut dokumen; kosongkan nomornya / Only inspections of receipts and work orders name a document; leave the number empty")
		}
		id, _, _, err := lists.Document(r.Context(), company, reference, kind)
		if err != nil {
			return 0, err
		}
		req.ReferenceID = &id
	}
	made, err := h.service.CreateInspection(r.Context(), req)
	return made.ID, err
}
