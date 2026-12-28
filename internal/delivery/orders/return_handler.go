package orders

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

func (h *Handler) showReturnForm(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid delivery ID", http.StatusBadRequest)
		return
	}
	order, err := h.service.GetByID(r.Context(), id, getCompanyID(r))
	if err != nil {
		http.Error(w, "Delivery order not found", http.StatusNotFound)
		return
	}
	lines, err := h.service.GetLinesWithDetails(r.Context(), id)
	var warehouses []Warehouse
	var of map[int64]Sold
	if err == nil && h.forms != nil {
		if warehouses, err = h.forms.Warehouses(r.Context(), getCompanyID(r)); err == nil {
			of, err = h.unitsOf(r.Context(), order.CompanyID, order.Lines)
		}
	}
	if err != nil {
		h.logger.Error("read what can be returned", "error", err, "id", id)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	h.render(w, r, "pages/delivery/return_form.html", map[string]interface{}{"DeliveryOrder": order, "Lines": lines, "Units": of, "Warehouses": warehouses, "Today": time.Now().Format("2006-01-02")})
}

func (h *Handler) createReturn(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid delivery ID", http.StatusBadRequest)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Invalid form", http.StatusBadRequest)
		return
	}
	returnDate, err := time.Parse("2006-01-02", r.FormValue("return_date"))
	if err != nil {
		http.Error(w, "Invalid return date", http.StatusBadRequest)
		return
	}
	lineIDs := r.Form["delivery_order_line_id[]"]
	productIDs := r.Form["product_id[]"]
	quantities := r.Form["quantity[]"]
	prices := r.Form["unit_price[]"]
	warehouses := r.Form["restock_warehouse_id[]"]
	lines := make([]CreateReturnLineReq, 0, len(lineIDs))
	for i := range lineIDs {
		// A blank quantity skips the line. Anything else must be a finite
		// number the column holds (NaN would pass the quantity checks).
		quantity, err := salesshared.ParseFormNumber("quantity", i+1, valueAt(quantities, i), true)
		if err != nil {
			h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10)+"/returns/new")
			return
		}
		if quantity <= 0 {
			continue
		}
		lineID, _ := strconv.ParseInt(lineIDs[i], 10, 64)
		productID, _ := strconv.ParseInt(valueAt(productIDs, i), 10, 64)
		price, err := salesshared.ParseFormNumber("unit_price", i+1, valueAt(prices, i), true)
		if err != nil {
			h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10)+"/returns/new")
			return
		}
		warehouseID, _ := strconv.ParseInt(valueAt(warehouses, i), 10, 64)
		lines = append(lines, CreateReturnLineReq{DeliveryOrderLineID: lineID, ProductID: productID, QuantityReturned: quantity, UnitPrice: price, RestockWarehouseID: &warehouseID, LineOrder: i, Written: units.Written{Unit: units.Unit{Name: valueAt(r.Form["unit[]"], i)}}})
	}
	if err := h.returnedUnits(r, id, lines); err != nil {
		h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10)+"/returns/new")
		return
	}
	returned, err := h.service.CreateReturnDeliveryOrder(r.Context(), CreateReturnRequest{
		CompanyID: getCompanyID(r), OriginalDeliveryOrderID: id, ReturnDate: returnDate,
		Reason: r.FormValue("reason"), Lines: lines,
	}, getUserID(r))
	if err != nil {
		h.actionFailed(w, r, err, "/delivery/orders/"+strconv.FormatInt(id, 10)+"/returns/new")
		return
	}
	h.redirect(w, r, "/delivery/orders/returns/"+strconv.FormatInt(returned.ID, 10), "Return delivery order created")
}

// unitsOf are the units that the goods of a delivery order can be counted in, by product.
func (h *Handler) unitsOf(ctx context.Context, companyID int64, lines []Line) (map[int64]Sold, error) {
	if h.forms == nil {
		return nil, nil
	}
	return h.forms.Units(ctx, companyID, lineIDs(lines, func(l Line) int64 { return l.SalesOrderLineID }))
}

// returnedUnits finds the units that lines name, and what their quantities are in the base unit.
func (h *Handler) returnedUnits(r *http.Request, delivery int64, lines []CreateReturnLineReq) error {
	order, err := h.service.GetByID(r.Context(), delivery, getCompanyID(r))
	if err != nil {
		return err
	}
	of, err := h.unitsOf(r.Context(), order.CompanyID, order.Lines)
	if err != nil {
		return err
	}
	for i := range lines {
		line := &lines[i]
		sold, known := of[line.ProductID]
		if !known { // which the service says
			line.Written = units.Written{}
			continue
		}
		if line.QuantityReturned, line.Written, err = sold.write(line.LineOrder+1, line.Written.Name, line.QuantityReturned); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) showReturn(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "returnID"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid return ID", http.StatusBadRequest)
		return
	}
	returned, err := h.service.GetReturnByID(r.Context(), id, getCompanyID(r))
	if err != nil {
		http.Error(w, "Return delivery order not found", http.StatusNotFound)
		return
	}
	h.render(w, r, "pages/delivery/return_detail.html", map[string]interface{}{"Return": returned})
}

func (h *Handler) confirmReturn(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "returnID"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid return ID", http.StatusBadRequest)
		return
	}
	if _, err := h.service.ConfirmReturnDeliveryOrder(r.Context(), id, getCompanyID(r), getUserID(r)); err != nil {
		h.actionFailed(w, r, err, returnURL(id))
		return
	}
	h.redirect(w, r, returnURL(id), "Inventory restocked")
}

func (h *Handler) cancelReturn(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(chi.URLParam(r, "returnID"), 10, 64)
	if err != nil {
		http.Error(w, "Invalid return ID", http.StatusBadRequest)
		return
	}
	if _, err := h.service.CancelReturnDeliveryOrder(r.Context(), id, getCompanyID(r), getUserID(r), r.FormValue("reason")); err != nil {
		h.actionFailed(w, r, err, returnURL(id))
		return
	}
	h.redirect(w, r, returnURL(id), "Return delivery order cancelled")
}

func valueAt(values []string, index int) string {
	if index >= len(values) {
		return ""
	}
	return values[index]
}

func returnURL(id int64) string {
	return "/delivery/orders/returns/" + strconv.FormatInt(id, 10)
}
