package cmmshttp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/cmms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var errNumbers = shared.NewValidationError("", "Isi angka yang benar, dengan titik desimal / Enter proper numbers, with a decimal point")

// The pages for changing a record fill their fields from a form: that of the record, or what somebody typed when it
// was refused.

func (h *Handler) edit(w http.ResponseWriter, r *http.Request, page, title string, form url.Values, data map[string]any) {
	data["ID"], data["Form"] = parseInt64(chi.URLParam(r, "id")), form
	status := http.StatusOK
	if r.Method == http.MethodPost { // it was refused
		status = http.StatusBadRequest
	}
	h.renderStatus(w, r, "pages/cmms/"+page, title, data, status)
}

// saved goes back to where the record is shown, or shows the form again with the reason.
func (h *Handler) saved(w http.ResponseWriter, r *http.Request, back string, err error, again http.HandlerFunc) {
	if err == nil {
		h.redirectWithFlash(w, r, back, "success", "Tersimpan / Saved")
		return
	}
	if notFound(err) {
		http.NotFound(w, r)
		return
	}
	h.logger.Warn("change a record of maintenance", slog.String("path", r.URL.Path), slog.Any("error", err))
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: "danger", Message: cmmsErrorMessage(err)})
	}
	again(w, r)
}

func notFound(err error) bool {
	return errors.Is(err, cmms.ErrAssetNotFound) || errors.Is(err, cmms.ErrSparePartNotFound) || errors.Is(err, cmms.ErrPMScheduleNotFound) || errors.Is(err, cmms.ErrIoTSensorNotFound)
}

func (h *Handler) missing(w http.ResponseWriter, r *http.Request, err error) {
	if notFound(err) {
		http.NotFound(w, r)
		return
	}
	h.failed(w, r, err)
}

// among adds what a record has to the choices of a form, which would change it otherwise.
func among(choices []string, now string) []string {
	if now == "" || slices.Contains(choices, now) {
		return choices
	}
	return append(slices.Clone(choices), now)
}

func idText(id *int64) string {
	if id == nil {
		return ""
	}
	return strconv.FormatInt(*id, 10)
}

func numberText(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

func (h *Handler) editAsset(w http.ResponseWriter, r *http.Request) {
	company, id := currentCompany(r), parseInt64(chi.URLParam(r, "id"))
	asset, err := h.service.AssetForCompany(r.Context(), id, company)
	if err != nil {
		h.missing(w, r, err)
		return
	}
	form := r.PostForm
	if r.Method == http.MethodGet {
		form = url.Values{"code": {asset.Code}, "name": {asset.Name}, "description": {asset.Description}, "asset_type": {asset.AssetType}, "manufacturer": {asset.Manufacturer}, "model": {asset.Model}, "serial_number": {asset.SerialNumber},
			"location_id": {idText(asset.LocationID)}, "parent_id": {idText(asset.ParentID)}, "criticality": {asset.Criticality}, "status": {asset.Status}}
		if asset.InstallDate != nil {
			form.Set("install_date", asset.InstallDate.Format("2006-01-02"))
		}
		if asset.WarrantyExpiry != nil {
			form.Set("warranty_expiry", asset.WarrantyExpiry.Format("2006-01-02"))
		}
	}
	locations, err := h.service.ListLocations(r.Context(), company)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	assets, err := h.service.ListAssets(r.Context(), cmms.ListAssetsFilter{CompanyID: company, Limit: 500})
	if err != nil {
		h.failed(w, r, err)
		return
	}
	// The list is not complete, and saving would take the asset out of one that is missing.
	if parent := parseInt64(form.Get("parent_id")); parent > 0 && !slices.ContainsFunc(assets, func(a cmms.Asset) bool { return a.ID == parent }) {
		chosen, err := h.service.AssetForCompany(r.Context(), parent, company)
		if err == nil {
			assets = append(assets, chosen)
		} else if !errors.Is(err, cmms.ErrAssetNotFound) {
			h.failed(w, r, err)
			return
		}
	}
	h.edit(w, r, "asset_edit.html", "Ubah aset / Change asset", form, map[string]any{"Asset": asset, "Locations": locations, "Assets": assets, "AssetTypes": among(assetTypes, asset.AssetType), "Criticalities": []string{"A", "B", "C", "D"}, "Statuses": cmms.AssetStatuses})
}

func (h *Handler) saveAsset(w http.ResponseWriter, r *http.Request) {
	id, in := parseInt64(chi.URLParam(r, "id")), assetForm(r)
	installed, first := optionalDate(r.PostFormValue("install_date"))
	expires, second := optionalDate(r.PostFormValue("warranty_expiry"))
	err := errors.Join(first, second)
	if err == nil {
		in.InstallDate, in.WarrantyExpiry = installed, expires
		err = h.service.UpdateAsset(r.Context(), id, r.PostFormValue("status"), in)
	}
	h.saved(w, r, fmt.Sprintf("/cmms/assets/%d", id), err, h.editAsset)
}

func (h *Handler) editSparePart(w http.ResponseWriter, r *http.Request) {
	company, id := currentCompany(r), parseInt64(chi.URLParam(r, "id"))
	part, err := h.service.GetSparePart(r.Context(), id, company)
	if err != nil {
		h.missing(w, r, err)
		return
	}
	form := r.PostForm
	if r.Method == http.MethodGet {
		form = url.Values{"code": {part.Code}, "name": {part.Name}, "description": {part.Description}, "category": {part.Category}, "unit_of_measure": {part.UnitOfMeasure}, "unit_cost": {numberText(part.UnitCost)},
			"min_quantity": {numberText(part.MinQuantity)}, "max_quantity": {numberText(part.MaxQuantity)}, "reorder_point": {numberText(part.ReorderPoint)}, "lead_time_days": {strconv.Itoa(part.LeadTimeDays)},
			"critical_spare": {strconv.FormatBool(part.CriticalSpare)}, "product_id": {idText(part.ProductID)}, "warehouse_id": {idText(part.WarehouseID)}}
	}
	products, warehouses, err := h.service.SparePartFormOptions(r.Context(), company, part.ProductID)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	h.edit(w, r, "spare_part_edit.html", "Ubah suku cadang / Change spare part", form, map[string]any{"Part": part, "UOMs": among(unitsOfMeasure, part.UnitOfMeasure), "Products": products, "Warehouses": warehouses})
}

func (h *Handler) saveSparePart(w http.ResponseWriter, r *http.Request) {
	id := parseInt64(chi.URLParam(r, "id"))
	in, err := sparePartForm(r)
	if err == nil {
		in.MaxQuantity, err = parseFloatField(r, "max_quantity")
	}
	if err != nil {
		err = errNumbers
	} else {
		in.LeadTimeDays = int(parseInt64(r.PostFormValue("lead_time_days")))
		err = h.service.UpdateSparePart(r.Context(), id, in)
	}
	h.saved(w, r, fmt.Sprintf("/cmms/spare-parts#part-%d", id), err, h.editSparePart)
}

func (h *Handler) editPMSchedule(w http.ResponseWriter, r *http.Request) {
	company, id := currentCompany(r), parseInt64(chi.URLParam(r, "id"))
	schedule, err := h.service.GetPMSchedule(r.Context(), id, company)
	if err != nil {
		h.missing(w, r, err)
		return
	}
	asset, err := h.service.AssetForCompany(r.Context(), schedule.AssetID, company)
	if err != nil {
		h.missing(w, r, err)
		return
	}
	form := r.PostForm
	if r.Method == http.MethodGet {
		steps, err := h.service.ScheduleSteps(r.Context(), company, id)
		if err != nil {
			h.failed(w, r, err)
			return
		}
		form = url.Values{"name": {schedule.Name}, "description": {schedule.Description}, "frequency_type": {schedule.FrequencyType}, "frequency_value": {strconv.Itoa(schedule.FrequencyValue)},
			"meter_reading_type": {schedule.MeterReadingType}, "active": {strconv.FormatBool(schedule.Active)}, "steps": {strings.Join(steps, "\n")}}
		if schedule.NextDueDate != nil {
			form.Set("next_due_date", schedule.NextDueDate.Format("2006-01-02"))
		}
		if schedule.NextDueMeter != nil {
			form.Set("next_due_meter", numberText(*schedule.NextDueMeter))
		}
	}
	h.edit(w, r, "pm_schedule_edit.html", "Ubah jadwal / Change schedule", form, map[string]any{"Schedule": schedule, "Asset": asset, "FrequencyTypes": cmms.FrequencyTypes, "MeterTypes": meterTypes})
}

func (h *Handler) savePMSchedule(w http.ResponseWriter, r *http.Request) {
	id, in := parseInt64(chi.URLParam(r, "id")), scheduleForm(r)
	due, err := optionalDate(r.PostFormValue("next_due_date"))
	in.NextDueDate = due
	if raw := strings.TrimSpace(r.PostFormValue("next_due_meter")); err == nil && raw != "" {
		var meter float64
		if meter, err = shared.ParseAmount(raw); err != nil {
			err = errNumbers
		}
		in.NextDueMeter = &meter
	}
	if err == nil {
		err = h.service.UpdatePMSchedule(r.Context(), id, in)
	}
	h.saved(w, r, fmt.Sprintf("/cmms/pm-schedules/%d", id), err, h.editPMSchedule)
}

func (h *Handler) pausePMSchedule() http.HandlerFunc {
	return h.form("/cmms/pm-schedules/{id}", "Tersimpan / Saved", func(ctx context.Context, r *http.Request, id int64) error {
		return h.service.PausePMSchedule(ctx, currentCompany(r), id, currentUser(r), r.PostFormValue("active") == "true")
	})
}
