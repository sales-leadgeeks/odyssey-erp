package mrp

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// The answers of this file are for other programs; their shape stays.

const operationColumns = `id,company_id,work_order_id,COALESCE(routing_operation_id,0),work_center_id,sequence,code,name,status,planned_setup_minutes::float8,planned_run_minutes::float8,actual_setup_minutes::float8,actual_run_minutes::float8,good_quantity::float8,scrap_quantity::float8,operator_id`

func writeOperations(w http.ResponseWriter, rows pgx.Rows, err error) {
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusBadRequest, err)
		return
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (item WorkOrderOperation, err error) {
		err = row.Scan(&item.ID, &item.CompanyID, &item.WorkOrderID, &item.RoutingOperationID, &item.WorkCenterID, &item.Sequence, &item.Code, &item.Name, &item.Status, &item.PlannedSetupMinutes, &item.PlannedRunMinutes, &item.ActualSetupMinutes, &item.ActualRunMinutes, &item.GoodQuantity, &item.ScrapQuantity, &item.OperatorID)
		return item, err
	})
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	if items == nil {
		items = []WorkOrderOperation{}
	}
	out(w, http.StatusOK, items)
}

// program runs answer for the company of the user.
func program(w http.ResponseWriter, r *http.Request, answer func(company int64)) {
	_, company, ok := ids(r)
	if !ok {
		shared.WriteHTTPError(w, http.StatusUnauthorized, "")
		return
	}
	answer(company)
}

func (h *Handler) listWorkOrderOperations(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		rows, err := h.pool.Query(r.Context(), `SELECT `+operationColumns+` FROM mrp_work_order_operations WHERE company_id=$1 AND work_order_id=$2 ORDER BY sequence`, company, number(chi.URLParam(r, "id")))
		writeOperations(w, rows, err)
	})
}

func (h *Handler) dispatch(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		rows, err := h.pool.Query(r.Context(), `SELECT `+operationColumns+` FROM mrp_work_order_operations WHERE company_id=$1 AND ($2=0 OR work_center_id=$2) AND ($3='' OR status=$3) ORDER BY work_center_id,sequence,id`, company, number(r.URL.Query().Get("work_center_id")), strings.TrimSpace(r.URL.Query().Get("status")))
		writeOperations(w, rows, err)
	})
}

func (h *Handler) workOrderWIP(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		type balance struct {
			ProductID int64   `json:"product_id"`
			Quantity  float64 `json:"quantity"`
		}
		rows, err := h.pool.Query(r.Context(), `SELECT product_id,SUM(quantity)::float8 FROM (
				SELECT product_id,CASE WHEN movement_type='ISSUE' THEN quantity ELSE -quantity END AS quantity FROM mrp_material_movements WHERE company_id=$1 AND work_order_id=$2
				UNION ALL SELECT c.component_product_id,-ROUND(c.quantity,4) FROM mrp_production_receipt_costs c JOIN mrp_production_events e ON e.id=c.production_event_id WHERE e.company_id=$1 AND e.work_order_id=$2) m GROUP BY product_id ORDER BY product_id`, company, number(chi.URLParam(r, "id")))
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
		items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[balance])
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
		if items == nil {
			items = []balance{}
		}
		out(w, http.StatusOK, items)
	})
}

func (h *Handler) listWIPLocations(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		items, err := h.service.ListWIPLocations(r.Context(), company)
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
		out(w, http.StatusOK, items)
	})
}

func (h *Handler) listBOMRevisions(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		product := number(r.URL.Query().Get("product_id"))
		if product <= 0 {
			http.Error(w, "product_id is required", http.StatusBadRequest)
			return
		}
		items, err := h.service.ListBOMRevisions(r.Context(), company, product)
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
		out(w, http.StatusOK, items)
	})
}

func (h *Handler) listExceptions(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		items, err := h.exceptions.List(r.Context(), company, strings.TrimSpace(r.URL.Query().Get("status")), strings.TrimSpace(r.URL.Query().Get("severity")))
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
		out(w, http.StatusOK, items)
	})
}

func (h *Handler) genealogy(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		type link struct {
			ID         int64     `json:"id"`
			Order      int64     `json:"work_order_id"`
			Operation  *int64    `json:"operation_id"`
			Component  *int64    `json:"component_product_id"`
			UsedLot    *int64    `json:"consumed_lot_id"`
			UsedSerial *int64    `json:"consumed_serial_id"`
			MadeLot    *int64    `json:"produced_lot_id"`
			MadeSerial *int64    `json:"produced_serial_id"`
			Quantity   float64   `json:"quantity"`
			At         time.Time `json:"created_at"`
		}
		rows, err := h.pool.Query(r.Context(), `SELECT id,work_order_id,operation_id,component_product_id,consumed_lot_id,consumed_serial_id,produced_lot_id,produced_serial_id,quantity::float8,created_at FROM mrp_genealogy WHERE company_id=$1 AND ($2=0 OR consumed_lot_id=$2 OR produced_lot_id=$2) AND ($3=0 OR consumed_serial_id=$3 OR produced_serial_id=$3) ORDER BY id`,
			company, number(r.URL.Query().Get("lot_id")), number(r.URL.Query().Get("serial_id")))
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
		items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[link])
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
			return
		}
		if len(items) == 0 {
			items = nil // answers null, as it always has
		}
		out(w, http.StatusOK, items)
	})
}

func (h *Handler) analyticsJSON(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		metrics, err := h.analytics.Metrics(r.Context(), company, number(r.URL.Query().Get("work_center_id")), number(r.URL.Query().Get("product_id")), time.Time{}, time.Time{})
		if err != nil {
			shared.WriteErrorStatus(w, http.StatusBadRequest, err)
			return
		}
		out(w, http.StatusOK, metrics)
	})
}

// analyticsExport writes one line of totals, and with ?by=workplace one for each workplace and product.
func (h *Handler) analyticsExport(w http.ResponseWriter, r *http.Request) {
	program(w, r, func(company int64) {
		center, product := number(r.URL.Query().Get("work_center_id")), number(r.URL.Query().Get("product_id"))
		var records [][]string
		if r.URL.Query().Get("by") == "workplace" {
			from, to := period(r)
			lines, err := h.analytics.ByWorkplace(r.Context(), company, center, product, from, to)
			if err != nil {
				shared.WriteErrorStatus(w, http.StatusBadRequest, err)
				return
			}
			records = append(records, []string{"workplace", "sku", "product", "good_quantity", "scrap_quantity", "planned_minutes", "actual_minutes", "finished", "with_date", "on_time"})
			for _, l := range lines {
				records = append(records, []string{shared.CSVSafeCell(l.Workplace), shared.CSVSafeCell(l.SKU), shared.CSVSafeCell(l.Product), fmt.Sprintf("%.4f", l.Good), fmt.Sprintf("%.4f", l.Scrap), fmt.Sprintf("%.2f", l.PlannedMinutes), fmt.Sprintf("%.2f", l.DoneMinutes), fmt.Sprint(l.Finished), fmt.Sprint(l.WithDate), fmt.Sprint(l.OnTime)})
			}
		} else {
			m, err := h.analytics.Metrics(r.Context(), company, center, product, time.Time{}, time.Time{})
			if err != nil {
				shared.WriteErrorStatus(w, http.StatusBadRequest, err)
				return
			}
			records = [][]string{{"good_quantity", "scrap_quantity", "wip_value", "on_time_operations", "completed_operations"}, {fmt.Sprintf("%.4f", m.GoodQuantity), fmt.Sprintf("%.4f", m.ScrapQuantity), fmt.Sprintf("%.4f", m.WIPValue), fmt.Sprint(m.OnTimeOperations), fmt.Sprint(m.CompletedOperations)}}
		}
		w.Header().Set("Content-Type", "text/csv")
		w.Header().Set("Content-Disposition", "attachment; filename=manufacturing-analytics.csv")
		_ = csv.NewWriter(w).WriteAll(records)
	})
}
