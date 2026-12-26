package cmmshttp

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// mountWorkshop registers the pages of locations and sensors.
func (h *Handler) mountWorkshop(r chi.Router) {
	r.Route("/locations", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSAssetView))
		r.Get("/", h.listLocations)
		r.With(h.rbac.RequireAny(shared.PermCMMSAssetManage)).Post("/", h.form("/cmms/locations", "Lokasi disimpan / The location was saved", h.addLocation))
	})
	r.Route("/sensors", func(r chi.Router) {
		r.Use(h.rbac.RequireAny(shared.PermCMMSAssetView))
		r.Get("/", h.listSensors)
		r.Get("/{id}", h.sensor)
		r.With(h.rbac.RequireAny(shared.PermCMMSAdmin)).Post("/keep", h.form("/cmms/sensors", "Tersimpan / Saved", h.keepReadings))
		r.Group(func(r chi.Router) {
			r.Use(h.rbac.RequireAny(shared.PermCMMSAssetManage))
			r.Post("/", h.form("/cmms/sensors", "Sensor didaftarkan / The sensor was registered", h.addSensor))
			r.Post("/{id}", h.saveLimits)
			r.Post("/{id}/status", h.form("/cmms/sensors", "Tersimpan / Saved", func(ctx context.Context, r *http.Request, id int64) error {
				return h.service.SetSensor(ctx, currentCompany(r), id, currentUser(r), r.PostFormValue("active") == "true")
			}))
		})
		r.With(h.rbac.RequireAny(shared.PermCMMSWorkOrderExecute)).Post("/alerts/{id}/resolve", h.resolveAlert)
	})
}

func (h *Handler) addStep() http.HandlerFunc {
	return h.form("/cmms/work-orders/{id}", "Langkah ditambahkan / The step was added", func(ctx context.Context, r *http.Request, id int64) error {
		return h.service.AddStep(ctx, currentCompany(r), id, currentUser(r), r.PostFormValue("title"))
	})
}

func (h *Handler) finishStep() http.HandlerFunc {
	return h.form("/cmms/work-orders/{id}", "Tersimpan / Saved", func(ctx context.Context, r *http.Request, id int64) error {
		return h.service.FinishStep(ctx, currentCompany(r), id, parseInt64(chi.URLParam(r, "taskID")), currentUser(r), r.PostFormValue("done") == "true")
	})
}

// form does something and goes back to a page, whose {id} is that of the address, with a message.
func (h *Handler) form(back, done string, do func(ctx context.Context, r *http.Request, id int64) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			shared.WriteHTTPError(w, http.StatusBadRequest, "")
			return
		}
		id := parseInt64(chi.URLParam(r, "id"))
		page := strings.ReplaceAll(back, "{id}", strconv.FormatInt(id, 10))
		if err := do(r.Context(), r, id); err != nil {
			h.logger.Warn("maintenance", slog.String("path", r.URL.Path), slog.Any("error", err))
			h.redirectWithFlash(w, r, page, "danger", cmmsErrorMessage(err))
			return
		}
		h.redirectWithFlash(w, r, page, "success", done)
	}
}

func (h *Handler) may(r *http.Request, permission string) bool {
	granted, err := h.rbac.Granted(r)
	if err != nil {
		h.logger.Error("maintenance permissions", slog.Any("error", err))
	}
	return slices.Contains(granted, permission)
}

func (h *Handler) failed(w http.ResponseWriter, r *http.Request, err error) {
	h.logger.Error("maintenance page", slog.String("path", r.URL.Path), slog.Any("error", err))
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

// errDate says that a date could not be read; without it, it would be left out without a word.
var errDate = shared.NewValidationError("", "Isi tanggal yang benar / Enter a proper date")

func optionalDate(raw string) (*time.Time, error) {
	if raw = strings.TrimSpace(raw); raw == "" {
		return nil, nil
	}
	day, err := time.Parse(time.DateOnly, raw)
	if err != nil {
		return nil, errDate
	}
	return &day, nil
}

func (h *Handler) listLocations(w http.ResponseWriter, r *http.Request) {
	locations, err := h.service.ListLocations(r.Context(), currentCompany(r))
	if err != nil {
		h.failed(w, r, err)
		return
	}
	within := map[int64]string{} // the name of the location that one is in
	for _, location := range locations {
		for _, outer := range locations {
			if location.ParentID != nil && *location.ParentID == outer.ID {
				within[location.ID] = outer.Code + " · " + outer.Name
			}
		}
	}
	h.render(w, r, "pages/cmms/locations.html", "Lokasi / Locations", map[string]any{"Locations": locations, "Names": within, "Manages": h.may(r, shared.PermCMMSAssetManage)})
}

func (h *Handler) addLocation(ctx context.Context, r *http.Request, _ int64) error {
	in := cmms.CreateLocationRequest{CompanyID: currentCompany(r), Code: strings.TrimSpace(r.PostFormValue("code")), Name: strings.TrimSpace(r.PostFormValue("name")), Address: strings.TrimSpace(r.PostFormValue("address")), Active: true, ActorID: currentUser(r)}
	if in.Code == "" || in.Name == "" {
		return shared.NewValidationError("", "Isi kode dan nama / Enter a code and a name")
	}
	if within := parseInt64(r.PostFormValue("within_location_id")); within > 0 {
		in.ParentID = &within
	}
	_, err := h.service.CreateLocation(ctx, in)
	return err
}

func (h *Handler) listSensors(w http.ResponseWriter, r *http.Request) {
	company := currentCompany(r)
	sensors, alerts, err := h.service.Sensors(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	assets, err := h.service.ListAssets(r.Context(), cmms.ListAssetsFilter{CompanyID: company, Limit: 500})
	if err != nil {
		h.failed(w, r, err)
		return
	}
	keep, err := h.service.KeepReadings(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.render(w, r, "pages/cmms/sensors.html", "Sensor / Sensors", map[string]any{"Keep": keep, "Decides": h.may(r, shared.PermCMMSAdmin), "Sensors": sensors, "Alerts": alerts, "Assets": assets, "Manages": h.may(r, shared.PermCMMSAssetManage), "Works": h.may(r, shared.PermCMMSWorkOrderExecute), "Orders": h.may(r, shared.PermCMMSRequestCreate)})
}

func (h *Handler) addSensor(ctx context.Context, r *http.Request, _ int64) error {
	in := cmms.IoTSensor{CompanyID: currentCompany(r), AssetID: parseInt64(r.PostFormValue("asset_id")), SensorCode: strings.TrimSpace(r.PostFormValue("code")), SensorType: strings.TrimSpace(r.PostFormValue("kind"))}
	if in.AssetID == 0 || in.SensorCode == "" || in.SensorType == "" {
		return shared.NewValidationError("", "Isi aset, kode, dan jenis sensor / Enter the asset, the code and the kind of the sensor")
	}
	_, err := h.service.RegisterIoTSensor(ctx, in, currentUser(r))
	return err
}

func (h *Handler) resolveAlert(w http.ResponseWriter, r *http.Request) {
	wantsOrder := r.PostFormValue("work_order") == "true"
	if wantsOrder && !h.may(r, shared.PermCMMSRequestCreate) {
		shared.WriteHTTPError(w, http.StatusForbidden, "")
		return
	}
	order, err := h.service.ResolveAlert(r.Context(), currentCompany(r), parseInt64(chi.URLParam(r, "id")), currentUser(r), wantsOrder)
	if err != nil {
		h.logger.Warn("resolve alert", slog.Any("error", err))
		h.redirectWithFlash(w, r, "/cmms/sensors", "danger", cmmsErrorMessage(err))
		return
	}
	if order != 0 {
		h.redirectWithFlash(w, r, fmt.Sprintf("/cmms/work-orders/%d", order), "success", "Perintah kerja dibuat / The work order was made")
		return
	}
	h.redirectWithFlash(w, r, "/cmms/sensors", "success", "Peringatan selesai / The alert was dealt with")
}
