package distribution

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// LoadHandler serves the pages of loads and of the rules for them.
type LoadHandler struct {
	desk
	service  *Loads
	bookings Bookings
}

// Bookings is what carriers are asked for through their interfaces. The page of a load shows it.
type Bookings interface {
	// OfLoad returns what the page shows, or nil if there is nothing and nothing can be booked. changes says whether the
	// person may book.
	OfLoad(ctx context.Context, company int64, l Load, changes bool) (any, error)
}

// SetBookings adds them.
func (h *LoadHandler) SetBookings(bookings Bookings) { h.bookings = bookings }

// NewLoadHandler builds the handler.
func NewLoadHandler(logger *slog.Logger, service *Loads, middleware rbac.Middleware, templates *view.Engine, csrf *shared.CSRFManager) *LoadHandler {
	return &LoadHandler{desk: desk{logger, middleware, templates, csrf}, service: service}
}

const (
	loadsPath = "/distribution/loads"
	rulesPath = "/distribution/planning/rules"
)

func loadPath(id int64) string { return loadsPath + "/" + strconv.FormatInt(id, 10) }

// MountRoutes registers the routes below /distribution.
func (h *LoadHandler) MountRoutes(r chi.Router) {
	r.With(h.rbac.RequireAny(shared.PermDistributionPlanningView, shared.PermDistributionPlanningManage)).Get("/planning/rules", h.rules)
	manage := r.With(h.rbac.RequireAny(shared.PermDistributionPlanningManage))
	manage.Post("/planning/rules", h.addRule)
	manage.Post("/planning/rules/{id}/active", func(w http.ResponseWriter, r *http.Request) {
		on := r.PostFormValue("active") == "true"
		done := map[bool]string{true: "Aturan berlaku lagi / The rule counts again", false: "Aturan dimatikan / The rule is switched off"}[on]
		h.outcome(w, r, rulesPath, done, h.service.SwitchRule(r.Context(), actorOf(r), pathNumber(r), on))
	})

	view := r.With(h.rbac.RequireAny(shared.LoadReaders()...))
	create := r.With(h.rbac.RequireAny(shared.PermDistributionLoadsCreate))
	view.Get("/loads", h.list)
	create.Get("/loads/new", func(w http.ResponseWriter, r *http.Request) { h.draft(w, r, r.URL.Query(), nil) })
	create.Post("/loads", h.create)
	view.Get("/loads/{id}", h.show)
	step := func(path, done string, do func(r *http.Request, by Actor, id int64, seen string) error, permissions ...string) {
		view.With(h.rbac.RequireAny(permissions...)).Post("/loads/{id}/"+path, func(w http.ResponseWriter, r *http.Request) {
			id := pathNumber(r)
			h.outcome(w, r, loadPath(id), done, do(r, actorOf(r), id, r.PostFormValue("version")))
		})
	}
	document := func(r *http.Request) int64 { return shared.FormID(chi.URLParam(r, "documentID")) }
	step("documents", "Muatan ditambah / The load has grown", func(r *http.Request, by Actor, id int64, _ string) error {
		_ = r.PostFormValue("") // parses the form
		return h.service.Add(r.Context(), by, id, r.PostForm["document"])
	}, shared.PermDistributionLoadsCreate)
	step("documents/{documentID}/remove", "Dihapus dari muatan / Taken off the load", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.service.Remove(r.Context(), by, id, document(r))
	}, shared.PermDistributionLoadsCreate)
	step("documents/{documentID}/earlier", "Urutan diubah / The order was changed", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.service.Earlier(r.Context(), by, id, document(r))
	}, shared.PermDistributionRoutesCreate)
	step("suggest", "Urutan disarankan / An order was suggested", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.service.Suggest(r.Context(), by, id)
	}, shared.PermDistributionRoutesOptimize)
	step("places", "Koordinat disimpan / The coordinates were saved", func(r *http.Request, by Actor, id int64, _ string) error {
		_ = r.PostFormValue("") // parses the form
		where := map[string]string{}
		for i, place := range r.PostForm["place"] {
			if given := r.PostForm["coordinates"]; i < len(given) {
				where[place] = given[i]
			}
		}
		return h.service.SayWhere(r.Context(), by, id, where)
	}, shared.PermDistributionRoutesCreate)
	step("carrier", "Ekspedisi disimpan / The carrier was saved", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.service.HandOver(r.Context(), by, id, seen, Handed{CarrierID: shared.FormID(r.PostFormValue("carrier_id")), Service: r.PostFormValue("service"), Tracking: strings.TrimSpace(r.PostFormValue("tracking_number"))})
	}, shared.PermDistributionLoadsCreate, shared.PermDistributionLoadsDispatch)
	step("trip", "Muatan ikut perjalanan ini / The load goes with this trip", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.service.PutOnTrip(r.Context(), by, id, shared.FormID(r.PostFormValue("trip_id")))
	}, shared.PermLogisticsPlanManage)
	step("dispatch", "Muatan berangkat / The load has left", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.service.Dispatch(shared.OnceOnly(r, "load dispatch"), by, id, seen, h.kinds(r, "Ship", "Send"))
	}, shared.PermDistributionLoadsDispatch)
	step("documents/{documentID}/arrive", "Kedatangan dicatat / The arrival was recorded", func(r *http.Request, by Actor, id int64, _ string) error {
		at, err := momentOf(r.PostFormValue("at"))
		if err != nil {
			return err
		}
		return h.service.Arrive(shared.OnceOnly(r, "load arrival"), by, id, document(r), at, h.kinds(r, "Complete", "Receive"))
	}, shared.PermDeliveryOrderComplete, shared.PermDistributionTransfersReceive)
	step("documents/{documentID}/fail", "Dicatat / Recorded", func(r *http.Request, by Actor, id int64, _ string) error {
		back, kinds := r.PostFormValue("back") == "true", []string(nil)
		if back {
			kinds = h.kinds(r, "Ship", "Receive")
		} else {
			kinds = h.kinds(r, "Dispatch", "Dispatch")
		}
		return h.service.Fail(shared.OnceOnly(r, "load failure"), by, id, document(r), r.PostFormValue("reason"), back, kinds)
	}, shared.PermDistributionLoadsDispatch, shared.PermDeliveryOrderShip, shared.PermDistributionTransfersReceive)
	step("cancel", "Muatan dibatalkan; isinya menunggu lagi / The load is cancelled; what was on it waits again", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.service.Cancel(r.Context(), by, id, seen, r.PostFormValue("reason"))
	}, shared.PermDistributionLoadsCreate, shared.PermDistributionLoadsDispatch)
	step("finish", "Muatan selesai / The load is finished", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.service.Finish(shared.OnceOnly(r, "load finish"), by, id, seen, r.PostFormValue("arrived") == "true", r.PostFormValue("reason"))
	}, shared.PermDistributionLoadsDispatch)
}

func (h *LoadHandler) may(r *http.Request) map[string]bool {
	return h.granted(r, map[string][]string{"Create": {shared.PermDistributionLoadsCreate}, "Dispatch": {shared.PermDistributionLoadsDispatch}, "Route": {shared.PermDistributionRoutesCreate}, "Suggest": {shared.PermDistributionRoutesOptimize},
		"Rules": {shared.PermDistributionPlanningView, shared.PermDistributionPlanningManage}, "Manage": {shared.PermDistributionPlanningManage},
		"Ship": {shared.PermDeliveryOrderShip}, "Complete": {shared.PermDeliveryOrderComplete}, "Send": {shared.PermDistributionTransfersDispatch}, "Receive": {shared.PermDistributionTransfersReceive},
		"PlanTrip": {shared.PermLogisticsPlanManage}, "Trip": shared.TripReaders(), "Deliveries": {shared.PermDeliveryOrderView}, "Transfers": shared.TransferReaders(), "Carrier": {shared.PermLogisticsCarrierView, shared.PermLogisticsCarrierManage},
		"Freight": {shared.PermLogisticsFreightView, shared.PermLogisticsFreightManage}, "Charge": {shared.PermLogisticsFreightManage}})
}

// kinds lists the kinds of documents for which the person has a right: one for deliveries and one for transfers.
func (h *LoadHandler) kinds(r *http.Request, deliveries, transfers string) (kinds []string) {
	can := h.may(r)
	if can[deliveries] {
		kinds = append(kinds, KindDelivery)
	}
	if can[transfers] {
		kinds = append(kinds, KindTransfer)
	}
	return kinds
}

// momentOf reads the time of a form; empty is now. A form has minutes, and the goods may have been sent within the same one,
// so a minute stands for its end, or for now.
func momentOf(text string) (time.Time, error) {
	if text = strings.TrimSpace(text); text == "" {
		return time.Now(), nil
	}
	at, err := time.ParseInLocation("2006-01-02T15:04", text, shared.BusinessLocation)
	if err != nil {
		return at, shared.NewValidationError("", "Tulis waktu sebagai 2026-12-31T08:30 / Write the time as 2026-12-31T08:30")
	}
	now := time.Now()
	if at.After(now) {
		return at, shared.NewValidationError("", "Waktu itu belum terjadi / That time is still to come")
	}
	if at = at.Add(time.Minute - time.Microsecond); at.After(now) {
		at = now
	}
	return at, nil
}

func (h *LoadHandler) list(w http.ResponseWriter, r *http.Request) {
	query, company := r.URL.Query(), actorOf(r).CompanyID
	statuses := []string{LoadPlanned, LoadInTransit, "FAILED", LoadUnfinished, LoadDelivered, LoadCancelled}
	status := query.Get("status")
	if !slices.Contains(statuses, status) {
		status = ""
	}
	page, _ := strconv.Atoi(query.Get("page"))
	page = min(max(page, 1), 100000)
	loads, more, err := h.service.List(r.Context(), company, status, query.Get("q"), page)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data := map[string]any{"Loads": loads, "Status": status, "Statuses": statuses, "Search": query.Get("q"), "Can": h.may(r)}
	if data["Unfinished"], err = h.service.Unfinished(r.Context(), company); err != nil {
		h.fail(w, r, err)
		return
	}
	if page > 1 {
		data["Before"] = page - 1
	}
	if more {
		data["After"] = page + 1
	}
	h.render(w, r, http.StatusOK, "pages/distribution/loads.html", "Muatan / Loads", data)
}

// offered is a document to choose in a form.
type offered struct {
	Waiting
	Chosen bool
}

func offer(waiting []Waiting, chosen []string) []offered {
	list := make([]offered, len(waiting))
	for i, w := range waiting {
		list[i] = offered{w, slices.Contains(chosen, w.Label())}
	}
	return list
}

// draft shows what waits in a warehouse. values are those of the address, or of the form that somebody has sent: then the
// page says what the chosen documents come to, or what is wrong with them.
func (h *LoadHandler) draft(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	ctx, company := r.Context(), actorOf(r).CompanyID
	places, err := h.service.Warehouses(ctx, company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	can, warehouse, status := h.may(r), shared.FormID(values.Get("warehouse_id")), http.StatusOK
	if warehouse == 0 { // the one where most waits
		most := 0
		for _, place := range places {
			if place.Count > most {
				warehouse, most = place.ID, place.Count
			}
		}
	}
	data := map[string]any{"Places": places, "Warehouse": warehouse, "Search": values.Get("q"), "Can": can, "Notes": values.Get("notes"), "Leaves": values.Get("leaves")}
	waiting, more, err := h.service.Waiting(ctx, company, warehouse, values.Get("q"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	data["Waiting"], data["More"] = offer(waiting, values["document"]), more
	var by Carriage
	if can["PlanTrip"] {
		trips, err := h.service.PlannedTrips(ctx, company)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		trip := shared.FormID(values.Get("trip_id"))
		data["Trips"], data["Trip"] = trips, trip
		if i := slices.IndexFunc(trips, func(t PlannedTrip) bool { return t.ID == trip }); i >= 0 {
			by = Carriage{Vehicle: trips[i].Vehicle, Type: trips[i].Type, MaxWeight: trips[i].MaxWeight, MaxVolume: trips[i].MaxVolume, OtherWeight: trips[i].Weight}
		}
	}
	if chosen := values["document"]; len(chosen) > 0 {
		var total Total
		for _, document := range waiting {
			if slices.Contains(chosen, document.Label()) {
				total.add(document)
			}
		}
		rules, err := rulesOf(ctx, h.service.pool, company, warehouse)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data["Total"], data["Findings"] = total, judge(total, by, rules, time.Now())
	}
	if problem != nil {
		h.logger.WarnContext(ctx, "load form", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, refusal(problem)
	}
	h.render(w, r, status, "pages/distribution/load_new.html", "Muatan baru / New load", data)
}

func (h *LoadHandler) create(w http.ResponseWriter, r *http.Request) {
	_ = r.PostFormValue("") // parses the form
	if r.PostFormValue("step") == "add_up" {
		h.draft(w, r, r.PostForm, nil)
		return
	}
	leaves, err := optionalDay(r.PostFormValue("leaves"))
	id, by := int64(0), actorOf(r)
	if err == nil {
		id, err = h.service.Create(shared.OnceOnly(r, "load"), by, LoadDraft{WarehouseID: shared.FormID(r.PostFormValue("warehouse_id")), Leaves: leaves, Notes: strings.TrimSpace(r.PostFormValue("notes")), Documents: r.PostForm["document"]})
	}
	if err != nil {
		if errors.Is(err, shared.ErrSentTwice) {
			h.outcome(w, r, loadsPath, "", err)
			return
		}
		h.draft(w, r, r.PostForm, err)
		return
	}
	if trip := shared.FormID(r.PostFormValue("trip_id")); trip > 0 && h.may(r)["PlanTrip"] {
		err = h.service.PutOnTrip(r.Context(), by, id, trip) // the load is there, whatever becomes of this
	}
	h.outcome(w, r, loadPath(id), "Muatan dibuat / The load was made", err)
}

func (h *LoadHandler) show(w http.ResponseWriter, r *http.Request) {
	ctx, company := r.Context(), actorOf(r).CompanyID
	l, err := h.service.Get(ctx, company, pathNumber(r))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	can := h.may(r)
	data := map[string]any{"L": l, "Can": can, "Stops": l.Stops(), "Total": l.Total(), "Now": time.Now().In(shared.BusinessLocation).Format("2006-01-02T15:04"), "Services": CarrierServices()}
	if data["History"], err = h.service.History(ctx, company, l.ID); err != nil {
		h.fail(w, r, err)
		return
	}
	if data["Old"], err = h.service.OldItems(ctx, company, l.ID); err != nil {
		h.fail(w, r, err)
		return
	}
	if can["Freight"] {
		if data["Freight"], err = h.service.Freight(ctx, company, l.ID); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	if h.bookings != nil {
		if data["Bookings"], err = h.bookings.OfLoad(ctx, company, l, can["Create"] || can["Dispatch"]); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	if l.Is(LoadPlanned) {
		if data["Where"], err = h.service.Places(ctx, company, l); err != nil {
			h.fail(w, r, err)
			return
		}
		if data["Findings"], err = h.service.Findings(ctx, company, l); err != nil {
			h.fail(w, r, err)
			return
		}
	}
	if l.Is(LoadPlanned) && can["Create"] {
		search := r.URL.Query().Get("q")
		waiting, more, err := h.service.Waiting(ctx, company, l.FromID, search)
		if err != nil {
			h.fail(w, r, err)
			return
		}
		data["Waiting"], data["More"], data["Search"] = offer(waiting, nil), more, search
	}
	if l.Is(LoadPlanned, LoadInTransit) {
		if can["PlanTrip"] && !l.Riding() {
			if data["Trips"], err = h.service.PlannedTrips(ctx, company); err != nil {
				h.fail(w, r, err)
				return
			}
		}
		if can["Create"] || can["Dispatch"] {
			if data["Carriers"], _, _, err = h.service.transfers.transports(ctx, company); err != nil {
				h.fail(w, r, err)
				return
			}
		}
	}
	h.render(w, r, http.StatusOK, "pages/distribution/load.html", l.Number, data)
}

func (h *LoadHandler) rules(w http.ResponseWriter, r *http.Request) {
	h.ruleForm(w, r, url.Values{"effect": {RuleBlocks}}, nil)
}

func (h *LoadHandler) ruleForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	company := actorOf(r).CompanyID
	rules, err := h.service.Rules(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	warehouses, err := choices.NewService(h.service.pool).Warehouses(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	status, data := http.StatusOK, map[string]any{"Rules": rules, "Warehouses": warehouses, "Kinds": RuleKinds(), "Vehicles": vehicleTypes(), "Form": values, "Can": h.may(r)}
	if problem != nil {
		h.logger.WarnContext(r.Context(), "rule form", slog.Any("error", problem))
		status, data["Problem"] = http.StatusBadRequest, refusal(problem)
	}
	h.render(w, r, status, "pages/distribution/rules.html", "Aturan muatan / Rules for loads", data)
}

func (h *LoadHandler) addRule(w http.ResponseWriter, r *http.Request) {
	text := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	limit, err := quantityOf(text("limit"))
	if err == nil {
		err = h.service.AddRule(shared.OnceOnly(r, "planning rule"), actorOf(r), NewRule{WarehouseID: shared.FormID(text("warehouse_id")), Name: text("name"), Kind: text("kind"), Effect: text("effect"), Vehicle: text("vehicle_type"), Limit: limit, From: text("from"), Until: text("until")})
	}
	if err != nil {
		h.ruleForm(w, r, r.PostForm, err)
		return
	}
	h.outcome(w, r, rulesPath, "Aturan dibuat dan langsung berlaku / The rule was made and counts from now on", nil)
}
