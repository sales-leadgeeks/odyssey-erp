package logistics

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

	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Pages serves carriers, vehicles, fleets, drivers, trips and shipments.
type Pages struct {
	logger    *slog.Logger
	transport *Transport
	rbac      rbac.Middleware
	templates *view.Engine
	csrf      *shared.CSRFManager
	offers    func(route string) bool
}

// NewPages builds the handler. offers says which routes the release profile serves.
func NewPages(logger *slog.Logger, transport *Transport, middleware rbac.Middleware, templates *view.Engine, csrf *shared.CSRFManager, offers func(route string) bool) *Pages {
	return &Pages{logger: logger, transport: transport, rbac: middleware, templates: templates, csrf: csrf, offers: offers}
}

// MountRoutes registers the routes. Freight and rate cards have theirs below /logistics as well.
func (h *Pages) MountRoutes(r chi.Router) {
	with := func(permissions ...string) chi.Router { return r.With(h.rbac.RequireAny(permissions...)) }

	view, manage := with(shared.PermLogisticsCarrierView, shared.PermLogisticsCarrierManage), with(shared.PermLogisticsCarrierManage)
	view.Get("/logistics/carriers", h.carriers)
	manage.Get("/logistics/carriers/new", h.carrierForm)
	manage.Post("/logistics/carriers/new", h.saveCarrier)
	view.Get("/logistics/carriers/{id}", h.carrier)
	manage.Get("/logistics/carriers/{id}/edit", h.carrierForm)
	manage.Post("/logistics/carriers/{id}/edit", h.saveCarrier)

	view, manage = with(shared.PermLogisticsFleetView, shared.PermLogisticsFleetManage), with(shared.PermLogisticsFleetManage)
	view.Get("/logistics/fleet", h.vehicles)
	manage.Get("/logistics/fleet/new", h.vehicleForm)
	manage.Post("/logistics/fleet/new", h.saveVehicle)
	view.Get("/logistics/vehicles/{id}", h.vehicle)
	manage.Get("/logistics/vehicles/{id}/edit", h.vehicleForm)
	manage.Post("/logistics/vehicles/{id}/edit", h.saveVehicle)
	view.Get("/logistics/fleets", h.fleets)
	manage.Get("/logistics/fleets/new", h.fleetForm)
	manage.Post("/logistics/fleets/new", h.saveFleet)
	manage.Get("/logistics/fleets/{id}/edit", h.fleetForm)
	manage.Post("/logistics/fleets/{id}/edit", h.saveFleet)
	view.Get("/logistics/drivers", h.drivers)
	manage.Get("/logistics/drivers/new", h.driverForm)
	manage.Post("/logistics/drivers/new", h.saveDriver)
	view.Get("/logistics/drivers/{id}", h.driver)
	manage.Get("/logistics/drivers/{id}/edit", h.driverForm)
	manage.Post("/logistics/drivers/{id}/edit", h.saveDriver)

	// Who manages freight writes costs of trips down, and has to see them.
	view, manage = with(shared.TripReaders()...), with(shared.PermLogisticsPlanManage)
	view.Get("/logistics/trips", h.trips)
	manage.Get("/logistics/trips/new", h.tripForm)
	manage.Post("/logistics/trips/new", h.saveTrip)
	view.Get("/logistics/trips/{id}", h.trip)
	manage.Get("/logistics/trips/{id}/edit", h.tripForm)
	manage.Post("/logistics/trips/{id}/edit", h.saveTrip)
	step := func(r chi.Router, path, done string, do func(r *http.Request, by Actor, id int64, seen string) error) {
		r.Post("/logistics/trips/{id}/"+path, func(w http.ResponseWriter, r *http.Request) {
			id, seen := pathID(r, "id"), r.PostFormValue("version")
			h.outcome(w, r, tripPath(id), done, do(r, actorOf(r), id, seen))
		})
	}
	step(manage, "stops", "Tujuan ditambahkan / The stop was added", h.addStop)
	step(manage, "stops/{stopID}/remove", "Tujuan dihapus / The stop was removed", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.transport.RemoveStop(r.Context(), by, id, pathID(r, "stopID"))
	})
	step(manage, "stops/{stopID}/earlier", "Urutan diubah / The order was changed", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.transport.StopEarlier(r.Context(), by, id, pathID(r, "stopID"))
	})
	step(manage, "cancel", "Perjalanan dibatalkan / The trip is cancelled", func(r *http.Request, by Actor, id int64, seen string) error {
		return h.transport.Cancel(r.Context(), by, id, seen, r.PostFormValue("reason"))
	})
	dispatch := with(shared.PermLogisticsDispatchManage)
	step(dispatch, "start", "Kendaraan berangkat / The vehicle has left", func(r *http.Request, by Actor, id int64, seen string) error {
		at, err := timeOr(r.PostFormValue("at"), time.Now())
		if err != nil {
			return err
		}
		return h.transport.Start(r.Context(), by, id, seen, at)
	})
	step(dispatch, "stops/{stopID}/arrive", "Kedatangan dicatat / The arrival was recorded", func(r *http.Request, by Actor, id int64, _ string) error {
		at, err := timeOr(r.PostFormValue("at"), time.Now())
		if err != nil {
			return err
		}
		return h.transport.Arrive(r.Context(), by, id, pathID(r, "stopID"), at)
	})
	step(dispatch, "finish", "Kendaraan sudah kembali / The vehicle is back", h.finish)
	spends := with(shared.PermLogisticsFreightManage, shared.PermLogisticsDispatchManage)
	step(spends, "costs", "Biaya dicatat / The cost was recorded", h.addCost)
	step(spends, "costs/{costID}/remove", "Biaya dihapus / The cost was removed", func(r *http.Request, by Actor, id int64, _ string) error {
		return h.transport.RemoveCost(r.Context(), by, id, pathID(r, "costID"))
	})
	view.Get("/logistics/shipments", h.shipments)
	view.Get("/logistics/shipments/{id}", h.shipment)
	manage.Post("/logistics/shipments/{id}/order", func(w http.ResponseWriter, r *http.Request) {
		id := pathID(r, "id")
		h.outcome(w, r, "/logistics/shipments/"+strconv.FormatInt(id, 10), "Kiriman disimpan / The shipment was saved", h.transport.LinkShipment(r.Context(), actorOf(r), id, text(r, "order")))
	})
}

func actorOf(r *http.Request) Actor {
	identity, _ := shared.IdentityFromContext(r.Context())
	return Actor{UserID: identity.UserID, CompanyID: identity.CompanyID}
}

func pathID(r *http.Request, name string) int64 { return shared.FormID(chi.URLParam(r, name)) }

func tripPath(id int64) string { return "/logistics/trips/" + strconv.FormatInt(id, 10) }

func text(r *http.Request, name string) string { return strings.TrimSpace(r.PostFormValue(name)) }

func (h *Pages) can(r *http.Request) map[string]bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "logistics permissions", slog.Any("error", err))
	}
	can := map[string]bool{}
	for name, permissions := range map[string][]string{
		"Carriers": {shared.PermLogisticsCarrierManage}, "Fleet": {shared.PermLogisticsFleetManage}, "Plan": {shared.PermLogisticsPlanManage}, "Dispatch": {shared.PermLogisticsDispatchManage},
		"Trips": shared.TripReaders(), "Costs": {shared.PermLogisticsFreightView, shared.PermLogisticsFreightManage, shared.PermLogisticsDispatchManage}, "Spend": {shared.PermLogisticsFreightManage, shared.PermLogisticsDispatchManage},
		"Orders": {"procurement.view"}, "Deliveries": {shared.PermDeliveryOrderView}, "Transfers": shared.TransferReaders(), "Freight": {shared.PermLogisticsFreightManage},
	} {
		can[name] = slices.ContainsFunc(permissions, func(p string) bool { return slices.Contains(granted, p) })
	}
	return can
}

func (h *Pages) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data map[string]any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrf.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	data["Can"] = h.can(r)
	if err := h.templates.RenderStatus(w, "pages/logistics/"+page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.ErrorContext(r.Context(), "render logistics", slog.Any("error", err))
	}
}

func (h *Pages) fail(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	h.logger.ErrorContext(r.Context(), "logistics", slog.String("path", r.URL.Path), slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// outcome goes to a page with what happened.
func (h *Pages) outcome(w http.ResponseWriter, r *http.Request, path, done string, err error) {
	if errors.Is(err, ErrNotFound) {
		shared.WriteHTTPError(w, http.StatusNotFound, "")
		return
	}
	message := shared.FlashMessage{Kind: "success", Message: done}
	if err != nil {
		h.logger.WarnContext(r.Context(), "logistics: refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		message = shared.FlashMessage{Kind: "danger", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// saved goes to the page of a record after its form, or shows the form again with what was typed.
func (h *Pages) saved(w http.ResponseWriter, r *http.Request, id int64, list, record, done string, err error, form func(w http.ResponseWriter, r *http.Request, values url.Values, problem error)) {
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, shared.ErrSentTwice):
		h.outcome(w, r, list, "", err)
	case err != nil:
		h.logger.WarnContext(r.Context(), "logistics: form refused", slog.String("path", r.URL.Path), slog.Any("error", err))
		form(w, r, r.PostForm, err)
	default:
		path := list
		if record != "" && h.offers("GET "+record+"/{id}") {
			path = record + "/" + strconv.FormatInt(id, 10)
		}
		h.outcome(w, r, path, done, nil)
	}
}

// form shows a form with values, and what is wrong with them.
func (h *Pages) form(w http.ResponseWriter, r *http.Request, page, title string, values url.Values, problem error, data map[string]any) {
	status := http.StatusOK
	data["Form"], data["ID"] = values, pathID(r, "id")
	if problem != nil {
		status, data["Problem"] = http.StatusBadRequest, shared.UserMessage(problem)
	}
	h.render(w, r, status, page, title, data)
}

func filterOf(r *http.Request, statuses ...string) Filter {
	query := r.URL.Query()
	page, _ := strconv.Atoi(query.Get("page"))
	f := Filter{Status: query.Get("status"), Search: query.Get("q"), Page: min(max(page, 1), 100000)}
	if !slices.Contains(statuses, f.Status) {
		f.Status = ""
	}
	return f
}

func (h *Pages) list(w http.ResponseWriter, r *http.Request, page, title string, f Filter, statuses []string, more bool, data map[string]any) {
	data["Status"], data["Search"], data["Statuses"] = f.Status, f.Search, statuses
	if f.Page > 1 {
		data["Before"] = f.Page - 1
	}
	if more {
		data["After"] = f.Page + 1
	}
	h.render(w, r, http.StatusOK, page, title, data)
}

// dayField and the others read a field that may be empty.
func dayField(r *http.Request, name string) (*time.Time, error) {
	if text(r, name) == "" {
		return nil, nil
	}
	day, err := shared.DayOr(text(r, name), time.Time{})
	return &day, err
}

var errTime = shared.NewValidationError("", "Tulis waktu sebagai 2026-12-31T08:30 / Write the time as 2026-12-31T08:30")

func timeOr(value string, other time.Time) (time.Time, error) {
	if value = strings.TrimSpace(value); value == "" {
		return other, nil
	}
	at, err := time.ParseInLocation("2006-01-02T15:04", value, shared.BusinessLocation)
	if err != nil {
		return other, errTime
	}
	return at, nil
}

func timeField(r *http.Request, name string) (*time.Time, error) {
	if text(r, name) == "" {
		return nil, nil
	}
	at, err := timeOr(text(r, name), time.Time{})
	return &at, err
}

// numberField reads a number that may be missing. The least is what its column can still tell from nothing.
func numberField(r *http.Request, name, least string) (string, error) {
	value := text(r, name)
	if value == "" {
		return "", nil
	}
	if _, err := shared.ParseAmountText(value); err != nil {
		return "", err
	}
	if number := decimal(value); number.Cmp(decimal(least)) < 0 || number.Cmp(decimal("999999")) > 0 {
		return "", missing("Angka ini terlalu kecil atau terlalu besar: "+shared.CleanText(value, 40), "This number is too small or too large: "+shared.CleanText(value, 40))
	}
	return value, nil
}

func day(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.Format(time.DateOnly)
}

func minute(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.In(shared.BusinessLocation).Format("2006-01-02T15:04")
}

func number(id int64) string {
	if id == 0 {
		return ""
	}
	return strconv.FormatInt(id, 10)
}

func fields(pairs ...string) url.Values {
	values := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		values.Set(pairs[i], pairs[i+1])
	}
	return values
}

// existing gives a form the values of a record, or those of a new one.
func existing[T any](h *Pages, w http.ResponseWriter, r *http.Request, get func(ctx context.Context, company, id int64) (T, error), values func(T) url.Values) (url.Values, bool) {
	id := pathID(r, "id")
	var record T
	if id != 0 {
		var err error
		if record, err = get(r.Context(), actorOf(r).CompanyID, id); err != nil {
			h.fail(w, r, err)
			return nil, false
		}
	}
	return values(record), true
}

// ---------------------------------------------------------------- carriers

func (h *Pages) carriers(w http.ResponseWriter, r *http.Request) {
	f := filterOf(r, CarrierStatuses...)
	list, more, err := h.transport.Carriers(r.Context(), actorOf(r).CompanyID, f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.list(w, r, "carriers.html", "Ekspedisi / Carriers", f, CarrierStatuses, more, map[string]any{"Carriers": list})
}

func (h *Pages) carrier(w http.ResponseWriter, r *http.Request) {
	company, id := actorOf(r).CompanyID, pathID(r, "id")
	carrier, err := h.transport.Carrier(r.Context(), company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	jobs, err := h.transport.CarrierJobs(r.Context(), company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "carrier.html", carrier.Name, map[string]any{"C": carrier, "Jobs": jobs})
}

func (h *Pages) carrierForm(w http.ResponseWriter, r *http.Request) {
	values, ok := existing(h, w, r, h.transport.Carrier, func(c Carrier) url.Values {
		return fields("code", c.Code, "name", c.Name, "status", c.Status, "supplier_id", number(c.SupplierID), "contact_name", c.Contact, "contact_email", c.Email, "contact_phone", c.Phone, "insurance_provider", c.Insurer, "insurance_policy", c.Policy, "insurance_expires", day(c.InsuredUntil))
	})
	if ok {
		h.showCarrierForm(w, r, values, nil)
	}
}

func (h *Pages) showCarrierForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	suppliers, err := h.transport.offers().Suppliers(r.Context(), actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.form(w, r, "carrier_form.html", "Ekspedisi / Carrier", values, problem, map[string]any{"Suppliers": suppliers, "Statuses": CarrierStatuses})
}

func (h *Pages) saveCarrier(w http.ResponseWriter, r *http.Request) {
	c := Carrier{ID: pathID(r, "id"), Code: text(r, "code"), Name: text(r, "name"), Status: text(r, "status"), SupplierID: shared.FormID(text(r, "supplier_id")), Contact: text(r, "contact_name"), Email: text(r, "contact_email"), Phone: text(r, "contact_phone"),
		Insurer: text(r, "insurance_provider"), Policy: text(r, "insurance_policy")}
	until, err := dayField(r, "insurance_expires")
	if err == nil {
		c.InsuredUntil = until
		c.ID, err = h.transport.SaveCarrier(shared.OnceOnly(r, "carrier"), actorOf(r), c)
	}
	h.saved(w, r, c.ID, "/logistics/carriers", "/logistics/carriers", "Ekspedisi disimpan / The carrier was saved", err, h.showCarrierForm)
}

// ---------------------------------------------------------------- vehicles and fleets

func (h *Pages) vehicles(w http.ResponseWriter, r *http.Request) {
	statuses := append([]string{"IN_USE"}, VehicleStatuses...)
	f, company := filterOf(r, statuses...), actorOf(r).CompanyID
	list, more, err := h.transport.Vehicles(r.Context(), company, f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	counts, err := h.transport.CountVehicles(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.list(w, r, "vehicles.html", "Kendaraan / Vehicles", f, statuses, more, map[string]any{"Vehicles": list, "Counts": counts})
}

func (h *Pages) vehicle(w http.ResponseWriter, r *http.Request) {
	company, id := actorOf(r).CompanyID, pathID(r, "id")
	vehicle, err := h.transport.Vehicle(r.Context(), company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	trips, err := h.transport.TripsWith(r.Context(), company, id, 0)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "vehicle.html", vehicle.Plate, map[string]any{"V": vehicle, "Trips": trips})
}

func (h *Pages) vehicleForm(w http.ResponseWriter, r *http.Request) {
	values, ok := existing(h, w, r, h.transport.Vehicle, func(v Vehicle) url.Values {
		return fields("registration", v.Code, "license_plate", v.Plate, "type", v.Type, "status", v.Status, "fleet_id", number(v.FleetID), "make", v.Make, "model", v.Model, "vin", v.VIN, "year", number(int64(v.Year)), "max_weight", v.MaxWeight, "max_volume", v.MaxVolume,
			"serviced_on", day(v.Serviced), "service_due", day(v.ServiceDue), "insurance_expires", day(v.InsuredTill), "tracker", v.Tracker, "notes", v.Notes)
	})
	if ok {
		h.showVehicleForm(w, r, values, nil)
	}
}

func (h *Pages) showVehicleForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	fleets, err := h.transport.Fleets(r.Context(), actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.form(w, r, "vehicle_form.html", "Kendaraan / Vehicle", values, problem, map[string]any{"Fleets": fleets, "Types": VehicleTypes, "Statuses": VehicleStatuses})
}

func (h *Pages) saveVehicle(w http.ResponseWriter, r *http.Request) {
	v := Vehicle{ID: pathID(r, "id"), Code: text(r, "registration"), Plate: text(r, "license_plate"), Type: text(r, "type"), Status: text(r, "status"), FleetID: shared.FormID(text(r, "fleet_id")), Make: text(r, "make"), Model: text(r, "model"), VIN: text(r, "vin"),
		Tracker: text(r, "tracker"), Notes: text(r, "notes")}
	if v.Status == "" {
		v.Status = "AVAILABLE"
	}
	var errs [6]error
	v.MaxWeight, errs[0] = numberField(r, "max_weight", "0.01")
	v.MaxVolume, errs[1] = numberField(r, "max_volume", "0.0001")
	v.Serviced, errs[2] = dayField(r, "serviced_on")
	v.ServiceDue, errs[3] = dayField(r, "service_due")
	v.InsuredTill, errs[4] = dayField(r, "insurance_expires")
	if year := text(r, "year"); year != "" {
		if v.Year, errs[5] = strconv.Atoi(year); errs[5] != nil || v.Year < 1900 || v.Year > shared.BusinessToday().Year()+1 {
			errs[5] = missing("Tahun pembuatan tidak benar", "The year of manufacture is not right")
		}
	}
	err := errors.Join(errs[:]...)
	if err == nil {
		v.ID, err = h.transport.SaveVehicle(shared.OnceOnly(r, "vehicle"), actorOf(r), v, text(r, "fleet_name"))
	}
	h.saved(w, r, v.ID, "/logistics/fleet", "/logistics/vehicles", "Kendaraan disimpan / The vehicle was saved", err, h.showVehicleForm)
}

func (h *Pages) fleets(w http.ResponseWriter, r *http.Request) {
	fleets, err := h.transport.Fleets(r.Context(), actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "fleets.html", "Armada / Fleets", map[string]any{"Fleets": fleets})
}

func (h *Pages) fleetForm(w http.ResponseWriter, r *http.Request) {
	values, ok := existing(h, w, r, h.transport.Fleet, func(f Fleet) url.Values {
		return fields("code", f.Code, "name", f.Name, "type", f.Type, "status", f.Status, "warehouse_id", number(f.WarehouseID), "city", f.City, "notes", f.Notes)
	})
	if ok {
		h.showFleetForm(w, r, values, nil)
	}
}

func (h *Pages) showFleetForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	warehouses, err := h.transport.offers().Warehouses(r.Context(), actorOf(r).CompanyID)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.form(w, r, "fleet_form.html", "Armada / Fleet", values, problem, map[string]any{"Warehouses": warehouses, "Types": FleetTypes, "Statuses": FleetStatuses})
}

func (h *Pages) saveFleet(w http.ResponseWriter, r *http.Request) {
	f := Fleet{ID: pathID(r, "id"), Code: text(r, "code"), Name: text(r, "name"), Type: text(r, "type"), Status: text(r, "status"), WarehouseID: shared.FormID(text(r, "warehouse_id")), City: text(r, "city"), Notes: text(r, "notes")}
	_, err := h.transport.SaveFleet(shared.OnceOnly(r, "fleet"), actorOf(r), f)
	h.saved(w, r, 0, "/logistics/fleets", "", "Armada disimpan / The fleet was saved", err, h.showFleetForm)
}

// ---------------------------------------------------------------- drivers

func (h *Pages) drivers(w http.ResponseWriter, r *http.Request) {
	f := filterOf(r, DriverStatuses...)
	list, more, err := h.transport.Drivers(r.Context(), actorOf(r).CompanyID, f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.list(w, r, "drivers.html", "Pengemudi / Drivers", f, DriverStatuses, more, map[string]any{"Drivers": list})
}

func (h *Pages) driver(w http.ResponseWriter, r *http.Request) {
	company, id := actorOf(r).CompanyID, pathID(r, "id")
	driver, err := h.transport.Driver(r.Context(), company, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	trips, err := h.transport.TripsWith(r.Context(), company, 0, id)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "driver.html", driver.Name, map[string]any{"D": driver, "Trips": trips})
}

func (h *Pages) driverForm(w http.ResponseWriter, r *http.Request) {
	values, ok := existing(h, w, r, h.transport.Driver, func(d Driver) url.Values {
		return fields("code", d.Code, "name", d.Name, "status", d.Status, "email", d.Email, "phone", d.Phone, "licence", d.Licence, "class", d.Class, "licence_expires", day(d.LicenceTill), "emergency_name", d.Emergency, "emergency_phone", d.EmergencyPhone, "notes", d.Notes)
	})
	if ok {
		h.showDriverForm(w, r, values, nil)
	}
}

func (h *Pages) showDriverForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	h.form(w, r, "driver_form.html", "Pengemudi / Driver", values, problem, map[string]any{"Statuses": DriverStatuses, "Classes": LicenceClasses})
}

func (h *Pages) saveDriver(w http.ResponseWriter, r *http.Request) {
	d := Driver{ID: pathID(r, "id"), Code: text(r, "code"), Name: text(r, "name"), Status: text(r, "status"), Email: text(r, "email"), Phone: text(r, "phone"), Licence: text(r, "licence"), Class: text(r, "class"), Emergency: text(r, "emergency_name"), EmergencyPhone: text(r, "emergency_phone"), Notes: text(r, "notes")}
	till, err := dayField(r, "licence_expires")
	if err == nil {
		d.LicenceTill = till
		d.ID, err = h.transport.SaveDriver(shared.OnceOnly(r, "driver"), actorOf(r), d)
	}
	h.saved(w, r, d.ID, "/logistics/drivers", "/logistics/drivers", "Pengemudi disimpan / The driver was saved", err, h.showDriverForm)
}

// ---------------------------------------------------------------- trips

func (h *Pages) trips(w http.ResponseWriter, r *http.Request) {
	statuses := []string{LateTrips, TripPlanned, TripOnTheRoad, TripCompleted, TripCancelled}
	f := filterOf(r, statuses...)
	list, more, err := h.transport.Trips(r.Context(), actorOf(r).CompanyID, f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.list(w, r, "trips.html", "Perjalanan / Trips", f, statuses, more, map[string]any{"Trips": list})
}

func (h *Pages) trip(w http.ResponseWriter, r *http.Request) {
	ctx, company, id := r.Context(), actorOf(r).CompanyID, pathID(r, "id")
	t, err := h.transport.Trip(ctx, company, id)
	now := time.Now()
	data := map[string]any{"T": t, "Now": minute(&now), "Today": shared.BusinessToday(), "CostKinds": CostKinds}
	load := func(name string, get func() (any, error)) {
		if err == nil {
			data[name], err = get()
		}
	}
	load("Stops", func() (any, error) { return h.transport.Stops(ctx, company, id) })
	load("History", func() (any, error) { return h.transport.History(ctx, company, id) })
	load("Currency", func() (any, error) { return h.transport.offers().BaseCurrency(ctx, company) })
	if h.can(r)["Costs"] {
		load("Costs", func() (any, error) { return h.transport.Costs(ctx, company, id) })
	}
	if t.Is(TripPlanned) {
		load("Cargo", func() (any, error) { return h.transport.Cargo(ctx, company) })
	}
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "trip.html", t.Number, data)
}

func (h *Pages) tripForm(w http.ResponseWriter, r *http.Request) {
	if id := pathID(r, "id"); id != 0 {
		if t, err := h.transport.Trip(r.Context(), actorOf(r).CompanyID, id); err == nil && !t.Is(TripPlanned) {
			h.outcome(w, r, tripPath(id), "", errTripMovedOn)
			return
		}
	}
	values, ok := existing(h, w, r, h.transport.Trip, func(t Trip) url.Values {
		return fields("vehicle_id", number(t.VehicleID), "driver_id", number(t.DriverID), "origin_warehouse_id", number(t.FromID), "planned_start", minute(t.Leaves), "planned_end", minute(t.Returns), "notes", t.Notes)
	})
	if ok {
		h.showTripForm(w, r, values, nil)
	}
}

func (h *Pages) showTripForm(w http.ResponseWriter, r *http.Request, values url.Values, problem error) {
	ctx, company := r.Context(), actorOf(r).CompanyID
	vehicles, drivers, err := h.transport.ForTrips(ctx, company, shared.FormID(values.Get("vehicle_id")), shared.FormID(values.Get("driver_id")))
	warehouses, err2 := h.transport.offers().Warehouses(ctx, company)
	if err := errors.Join(err, err2); err != nil {
		h.fail(w, r, err)
		return
	}
	h.form(w, r, "trip_form.html", "Perjalanan / Trip", values, problem, map[string]any{"Vehicles": vehicles, "Drivers": drivers, "Warehouses": warehouses})
}

func (h *Pages) saveTrip(w http.ResponseWriter, r *http.Request) {
	id, by := pathID(r, "id"), actorOf(r)
	p := TripPlan{Number: text(r, "trip_number"), VehicleID: shared.FormID(text(r, "vehicle_id")), DriverID: shared.FormID(text(r, "driver_id")), FromID: shared.FormID(text(r, "origin_warehouse_id")), Notes: text(r, "notes")}
	leaves, err := timeField(r, "planned_start")
	returns, err2 := timeField(r, "planned_end")
	if err = errors.Join(err, err2); err == nil {
		p.Leaves, p.Returns = leaves, returns
		if id == 0 {
			id, err = h.transport.PlanTrip(shared.OnceOnly(r, "trip"), by, p)
		} else {
			err = h.transport.ReplanTrip(r.Context(), by, id, p)
		}
	}
	h.saved(w, r, id, "/logistics/trips", "/logistics/trips", "Perjalanan disimpan / The trip was saved", err, h.showTripForm)
}

func (h *Pages) addStop(r *http.Request, by Actor, id int64, _ string) error {
	stop := NewStop{Document: text(r, "document"), Pickup: text(r, "pickup") != "", Address: text(r, "address"), City: text(r, "city"), Contact: text(r, "contact_name"), Phone: text(r, "contact_phone"), Notes: text(r, "notes")}
	due, err := timeField(r, "due")
	weight, err2 := numberField(r, "weight", "0.0001")
	if err := errors.Join(err, err2); err != nil {
		return err
	}
	stop.Due, stop.Weight = due, weight
	return h.transport.AddStop(shared.OnceOnly(r, "trip stop"), by, id, stop)
}

func (h *Pages) finish(r *http.Request, by Actor, id int64, seen string) error {
	at, err := timeOr(r.PostFormValue("at"), time.Now())
	distance, err2 := numberField(r, "distance", "0.01")
	fuel, err3 := numberField(r, "fuel", "0.0001")
	if err := errors.Join(err, err2, err3); err != nil {
		return err
	}
	return h.transport.Finish(r.Context(), by, id, seen, at, distance, fuel)
}

func (h *Pages) addCost(r *http.Request, by Actor, id int64, _ string) error {
	amount, err := shared.ParseMoneyText(text(r, "amount"))
	if err != nil {
		return err
	}
	spent, err := shared.DayOr(text(r, "spent_on"), shared.BusinessToday())
	if err != nil {
		return err
	}
	return h.transport.AddCost(shared.OnceOnly(r, "trip cost"), by, id, TripCost{Kind: text(r, "kind"), Amount: amount, Day: spent, Note: shared.CleanText(text(r, "note"), 500)})
}

// ---------------------------------------------------------------- shipments

func (h *Pages) shipments(w http.ResponseWriter, r *http.Request) {
	statuses := []string{string(ShipmentStatusDraft), string(ShipmentStatusConfirmed), string(ShipmentStatusDispatched), string(ShipmentStatusInTransit), string(ShipmentStatusDelivered), string(ShipmentStatusCancelled)}
	f := filterOf(r, statuses...)
	list, more, err := h.transport.Shipments(r.Context(), actorOf(r).CompanyID, f)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.list(w, r, "shipments.html", "Kiriman / Shipments", f, statuses, more, map[string]any{"Shipments": list})
}

func (h *Pages) shipment(w http.ResponseWriter, r *http.Request) {
	company := actorOf(r).CompanyID
	shipment, err := h.transport.Shipment(r.Context(), company, pathID(r, "id"))
	if err != nil {
		h.fail(w, r, err)
		return
	}
	orders, err := h.transport.Orders(r.Context(), company)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	h.render(w, r, http.StatusOK, "shipment.html", shipment.Number, map[string]any{"S": shipment, "Orders": orders})
}
