package mrp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/qms"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func number(raw string) int64 { return shared.FormID(raw) }

// amount is a number with decimals, 0 for an empty field.
func amount(raw string) (float64, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	n, err := shared.ParseAmount(raw)
	if err != nil {
		return 0, refuse("Tulis angka seperti 1250.5 / Write numbers like 1250.5")
	}
	return n, nil
}

// amounts reads several numbers at once.
func amounts(raw ...string) ([]float64, error) {
	list := make([]float64, len(raw))
	for i, text := range raw {
		var err error
		if list[i], err = amount(text); err != nil {
			return nil, err
		}
	}
	return list, nil
}

// when reads a day, or a time where the company is; the zero time for an empty field.
func when(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	for _, layout := range []string{time.DateOnly, "2006-01-02T15:04", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, raw, shared.BusinessLocation); err == nil {
			return t, nil
		}
	}
	return time.Time{}, refuse("Tanggal ini tidak dapat dibaca / This date cannot be read")
}

// day is when without a time.
func dayOf(raw string) (*time.Time, error) {
	t, err := when(raw)
	if err != nil || t.IsZero() {
		return nil, err
	}
	date := planningDay(t)
	return &date, nil
}

func yes(raw string) bool {
	is, _ := strconv.ParseBool(strings.TrimSpace(raw))
	return is || raw == "on"
}

// row is the value of a field of a list in one of its rows.
func (q *request) row(name string, i int) string {
	if values := q.PostForm[name]; i < len(values) {
		return strings.TrimSpace(values[i])
	}
	return ""
}

// products finds what is named by id or, on a page, by code or label. Empty rows are 0.
func (h *Handler) products(ctx context.Context, q *request, idField, textField string) ([]int64, error) {
	n := max(len(q.PostForm[idField]), len(q.PostForm[textField]))
	list, texts := make([]int64, n), make([]string, 0, n)
	for i := range list {
		if list[i] = number(q.row(idField, i)); list[i] == 0 && q.row(textField, i) != "" {
			texts = append(texts, q.row(textField, i))
		}
	}
	if len(texts) == 0 {
		return list, nil
	}
	found, err := choices.NewService(h.pool).Find(ctx, q.company, texts)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if text := q.row(textField, i); list[i] == 0 && text != "" {
			product, ok := found[text]
			if !ok {
				return nil, refuse(fmt.Sprintf("Produk %q tidak ditemukan; pilih dari daftar / Product %q was not found; choose from the list", text, text))
			}
			list[i] = product.ID
		}
	}
	return list, nil
}

func (h *Handler) product(ctx context.Context, q *request) (int64, error) {
	list, err := h.products(ctx, q, "product_id", "product")
	if err != nil || len(list) == 0 {
		return 0, err
	}
	return list[0], nil
}

// materials reads the lines of a recipe; rows without a material are left out.
func (h *Handler) materials(ctx context.Context, q *request) ([]BOMLine, error) {
	products, err := h.products(ctx, q, "line_product_id", "line_product")
	if err != nil {
		return nil, err
	}
	var lines []BOMLine
	for i, product := range products {
		numbers, err := amounts(q.row("line_quantity", i), q.row("line_scrap_pct", i))
		if err != nil {
			return nil, err
		}
		if product != 0 || numbers[0] != 0 {
			lines = append(lines, BOMLine{ProductID: product, Quantity: numbers[0], ScrapPct: numbers[1]})
		}
	}
	return lines, nil
}

func recipePage(product int64) string { return fmt.Sprintf("/mrp/boms?product_id=%d", product) }

func (h *Handler) createBOM(ctx context.Context, q *request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	lines, err := h.materials(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	scrap, err := amount(q.PostFormValue("scrap_pct"))
	if err != nil {
		return 0, nil, err
	}
	from, err := when(q.PostFormValue("effective_from"))
	if err != nil {
		return 0, nil, err
	}
	bom, err := h.service.CreateBOM(ctx, BOM{CompanyID: q.company, CreatedBy: q.user, ProductID: product, Version: q.PostFormValue("version"), EffectiveFrom: planningDay(from), ChangeReason: q.PostFormValue("change_reason"), ScrapPct: scrap, Lines: lines})
	q.next = recipePage(product)
	return bom.ID, bom, err
}

func (h *Handler) createBOMRevision(ctx context.Context, q *request) (int64, any, error) {
	in := BOMRevisionInput{Version: q.PostFormValue("version"), ChangeReason: q.PostFormValue("change_reason")}
	var err error
	if in.EffectiveFrom, err = when(q.PostFormValue("effective_from")); err != nil {
		return 0, nil, err
	}
	if in.Lines, err = h.materials(ctx, q); err != nil {
		return 0, nil, err
	}
	if raw := strings.TrimSpace(q.PostFormValue("scrap_pct")); raw != "" {
		scrap, err := amount(raw)
		if err != nil {
			return 0, nil, err
		}
		in.ScrapPct = &scrap
	}
	bom, err := h.service.CreateBOMRevision(ctx, q.company, q.id, q.user, in)
	return bom.ID, bom, err
}

func (h *Handler) approveBOM(ctx context.Context, q *request) (int64, any, error) {
	bom, err := h.service.ApproveBOM(ctx, q.company, q.id, q.user, q.PostFormValue("change_reason"))
	return bom.ID, bom, err
}

func (h *Handler) createRouting(ctx context.Context, q *request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	routing := Routing{CompanyID: q.company, CreatedBy: q.user, ProductID: product, Code: strings.TrimSpace(q.PostFormValue("code")), Version: strings.TrimSpace(q.PostFormValue("version"))}
	for i := range q.PostForm["step_name"] {
		numbers, err := amounts(q.row("step_setup_minutes", i), q.row("step_run_minutes", i), q.row("step_yield_pct", i))
		if err != nil {
			return 0, nil, err
		}
		if numbers[2] == 0 && q.row("step_yield_pct", i) == "" {
			numbers[2] = 100
		}
		step := RoutingOperation{WorkCenterID: number(q.row("step_work_center_id", i)), Sequence: int(number(q.row("step_sequence", i))), Code: q.row("step_code", i), Name: q.row("step_name", i), SetupMinutes: numbers[0], RunMinutes: numbers[1], YieldPct: numbers[2], PerPiece: yes(q.row("step_per_piece", i))}
		if step.WorkCenterID == 0 && step.Name == "" {
			continue
		}
		if step.Sequence == 0 { // the page does not ask for it
			step.Sequence = (i + 1) * 10
		}
		if step.Code == "" {
			step.Code = fmt.Sprintf("%s%d", "OP", step.Sequence)
		}
		routing.Operations = append(routing.Operations, step)
	}
	if routing.Code == "" && product != 0 {
		routing.Code = fmt.Sprintf("R%d", product)
	}
	routing, err = h.service.CreateRouting(ctx, routing)
	return routing.ID, routing, err
}

func (h *Handler) createWorkCenter(ctx context.Context, q *request) (int64, any, error) {
	hours, err := amount(q.PostFormValue("capacity_hours_per_day"))
	if err != nil {
		return 0, nil, err
	}
	rate, err := amount(q.PostFormValue("hourly_rate"))
	if err != nil {
		return 0, nil, err
	}
	if rate < 0 {
		return 0, nil, refuse("Biaya per jam tidak boleh kurang dari nol / The cost of an hour cannot be below zero")
	}
	center := WorkCenter{CompanyID: q.company, CreatedBy: q.user, Code: strings.TrimSpace(q.PostFormValue("code")), Name: strings.TrimSpace(q.PostFormValue("name")), CapacityHoursPerDay: hours}
	if !yes(q.PostFormValue("change")) {
		if center, err = h.service.CreateWorkCenter(ctx, center); err != nil {
			return 0, nil, err
		}
	} else {
		if center.Name == "" || hours <= 0 {
			return 0, nil, refuse("Isi nama dan jam kerja per hari / Enter a name and the hours of a day")
		}
		err = h.pool.QueryRow(ctx, `UPDATE mrp_work_centers SET name=$3,capacity_hours_per_day=$4,active=$5,updated_at=NOW() WHERE company_id=$1 AND code=$2 RETURNING id,active`, q.company, center.Code, center.Name, hours, yes(q.PostFormValue("active"))).Scan(&center.ID, &center.Active)
		if err != nil {
			return center.ID, center, missing(err)
		}
	}
	if q.PostForm.Has("hourly_rate") { // a program that does not know of it leaves it as it is
		_, err = h.pool.Exec(ctx, `UPDATE mrp_work_centers SET hourly_rate=CASE WHEN $3 THEN $4::numeric END WHERE id=$1 AND company_id=$2`, center.ID, q.company, strings.TrimSpace(q.PostFormValue("hourly_rate")) != "", rate)
	}
	return center.ID, center, err
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// timeOfDay reads a time such as 8:00 or 08:00:00; 24:00 is midnight.
func timeOfDay(text string) (time.Time, error) {
	if text == "24:00" || text == "24:00:00" {
		text = "00:00"
	}
	if at, err := time.Parse("15:04", text); err == nil {
		return at, nil
	}
	return time.Parse("15:04:05", text)
}

func (h *Handler) createWorkCenterShift(ctx context.Context, q *request) (int64, any, error) {
	weekday, err := strconv.Atoi(strings.TrimSpace(q.PostFormValue("weekday")))
	if err != nil || weekday < 0 || weekday > 6 {
		return 0, nil, refuse("Pilih harinya / Choose the day of the week")
	}
	start := strings.TrimSpace(q.PostFormValue("start"))
	if yes(q.PostFormValue("remove")) {
		_, err := h.pool.Exec(ctx, `DELETE FROM mrp_work_center_shifts WHERE work_center_id=$1 AND company_id=$2 AND weekday=$3 AND start_time=$4::time`, q.id, q.company, weekday, start)
		return q.id, nil, err
	}
	hours, err := amount(q.PostFormValue("capacity_hours"))
	if err != nil {
		return 0, nil, err
	}
	end := strings.TrimSpace(q.PostFormValue("end"))
	if start == "" || end == "" || hours <= 0 {
		return 0, nil, refuse("Isi jam mulai, jam selesai, dan jam kerja / Enter when the shift begins and ends, and its hours of work")
	}
	opens, errOpens := timeOfDay(start)
	closes, errCloses := timeOfDay(end)
	if errOpens != nil || errCloses != nil {
		return 0, nil, refuse("Tulis jam seperti 08:00 / Write a time like 08:00")
	}
	if closes.Hour()+closes.Minute()+closes.Second() == 0 { // midnight ends the day
		closes, end = closes.AddDate(0, 0, 1), "24:00"
	}
	if !closes.After(opens) {
		return 0, nil, refuse("Jam selesai harus setelah jam mulai; bagi giliran malam menjadi dua / A shift ends after it begins; enter a night shift in two parts")
	}
	tag, err := h.pool.Exec(ctx, `INSERT INTO mrp_work_center_shifts(company_id,work_center_id,weekday,start_time,end_time,capacity_hours) SELECT $1,id,$3,$4::time,$5::time,$6 FROM mrp_work_centers WHERE id=$2 AND company_id=$1
		ON CONFLICT (work_center_id,weekday,start_time) DO UPDATE SET end_time=EXCLUDED.end_time,capacity_hours=EXCLUDED.capacity_hours,active=TRUE`, q.company, q.id, weekday, start, end, hours)
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrNotFound
	}
	return q.id, nil, err
}

func (h *Handler) createCalendarException(ctx context.Context, q *request) (int64, any, error) {
	date, err := dayOf(q.PostFormValue("date"))
	if err != nil {
		return 0, nil, err
	}
	if date == nil {
		return 0, nil, refuse("Isi tanggalnya / Enter the date")
	}
	if yes(q.PostFormValue("remove")) {
		_, err := h.pool.Exec(ctx, `DELETE FROM mrp_work_center_calendar_exceptions WHERE work_center_id=$1 AND company_id=$2 AND exception_date=$3`, q.id, q.company, date)
		return q.id, nil, err
	}
	hours, err := amount(q.PostFormValue("capacity_hours"))
	if err != nil {
		return 0, nil, err
	}
	kind := strings.TrimSpace(q.PostFormValue("type"))
	if kind == "" {
		kind = map[bool]string{true: "HOLIDAY", false: "CAPACITY_OVERRIDE"}[hours == 0]
	}
	tag, err := h.pool.Exec(ctx, `INSERT INTO mrp_work_center_calendar_exceptions(company_id,work_center_id,exception_date,exception_type,capacity_hours,note) SELECT $1,id,$3,$4,$5,$6 FROM mrp_work_centers WHERE id=$2 AND company_id=$1
		ON CONFLICT(work_center_id,exception_date) DO UPDATE SET exception_type=EXCLUDED.exception_type,capacity_hours=EXCLUDED.capacity_hours,note=EXCLUDED.note`, q.company, q.id, date, kind, hours, strings.TrimSpace(q.PostFormValue("note")))
	if err == nil && tag.RowsAffected() == 0 {
		err = ErrNotFound
	}
	return q.id, nil, err
}

func (h *Handler) createWIPLocation(ctx context.Context, q *request) (int64, any, error) {
	location := WIPLocation{CompanyID: q.company, CreatedBy: q.user, WarehouseID: number(q.PostFormValue("warehouse_id")), WIPWarehouseID: number(q.PostFormValue("wip_warehouse_id")), Name: strings.TrimSpace(q.PostFormValue("name"))}
	if center := number(q.PostFormValue("work_center_id")); center != 0 {
		location.WorkCenterID = &center
	}
	if location.Name == "" {
		location.Name = "WIP"
	}
	location, err := h.service.CreateWIPLocation(ctx, location)
	return location.ID, location, err
}

func (h *Handler) deactivateWIPLocation(ctx context.Context, q *request) (int64, any, error) {
	return q.id, nil, h.service.DeactivateWIPLocation(ctx, q.company, q.id)
}

func (h *Handler) createWorkOrder(ctx context.Context, q *request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	order := WorkOrder{CompanyID: q.company, CreatedBy: q.user, ProductID: product, BOMID: number(q.PostFormValue("bom_id")), WarehouseID: number(q.PostFormValue("warehouse_id"))}
	if order.PlannedQty, err = amount(q.PostFormValue("planned_qty")); err != nil {
		return 0, nil, err
	}
	if order.PlannedStart, err = dayOf(q.PostFormValue("planned_start")); err != nil {
		return 0, nil, err
	}
	if order.PlannedDue, err = dayOf(q.PostFormValue("planned_due")); err != nil {
		return 0, nil, err
	}
	order, err = h.service.CreateWorkOrder(ctx, order)
	q.next = fmt.Sprintf("/mrp/work-orders/%d/dispatch", order.ID)
	return order.ID, order, err
}

func (h *Handler) release(ctx context.Context, q *request) (int64, any, error) {
	order, err := h.executor.Release(ctx, q.company, q.user, q.id)
	return order.ID, order, err
}

func (h *Handler) start(ctx context.Context, q *request) (int64, any, error) {
	order, err := h.executor.Start(ctx, q.company, q.id)
	return order.ID, order, err
}

// complete receives finished goods, or with close ends the order. That decides what became of its material, so it takes
// the permission to manage production.
func (h *Handler) complete(ctx context.Context, q *request) (int64, any, error) {
	if yes(q.PostFormValue("close")) {
		if !h.hasPermission(q.Request, permManage) {
			return 0, nil, errForbidden
		}
		order, err := h.executor.Close(ctx, q.company, q.user, q.id, strings.TrimSpace(q.PostFormValue("leftover")))
		return order.ID, order, err
	}
	quantity, err := amount(q.PostFormValue("quantity"))
	if err != nil {
		return 0, nil, err
	}
	if units(quantity) <= 0 {
		return 0, nil, refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	expiry, err := dayOf(q.PostFormValue("expiry_date"))
	if err != nil {
		return 0, nil, err
	}
	order, err := h.executor.Complete(ctx, CompletionInput{CompanyID: q.company, ActorID: q.user, WorkOrderID: q.id, Quantity: quantity, ProducedLotID: number(q.PostFormValue("produced_lot_id")), ProducedSerialID: number(q.PostFormValue("produced_serial_id")),
		LotNumber: q.PostFormValue("lot_number"), ExpiryDate: expiry, IdempotencyKey: q.PostFormValue("idempotency_key")})
	return order.ID, order, err
}

func (h *Handler) reportOperation(ctx context.Context, q *request) (int64, any, error) {
	operation := number(chi.URLParam(q.Request, "operationID"))
	if operation <= 0 {
		return 0, nil, ErrNotFound
	}
	numbers, err := amounts(q.PostFormValue("setup_minutes"), q.PostFormValue("run_minutes"), q.PostFormValue("good_quantity"), q.PostFormValue("scrap_quantity"))
	if err != nil {
		return 0, nil, err
	}
	step, err := h.executor.ReportOperation(ctx, OperationReportInput{CompanyID: q.company, ActorID: q.user, WorkOrderID: q.id, OperationID: operation, SetupMinutes: numbers[0], RunMinutes: numbers[1], GoodQuantity: numbers[2], ScrapQuantity: numbers[3], Complete: yes(q.PostFormValue("complete")), Seen: strings.TrimSpace(q.PostFormValue("seen")), IdempotencyKey: q.PostFormValue("idempotency_key")})
	return q.id, step, err
}

// moveMaterial takes one material, or those of a list. Rows of a list without a quantity are left out.
func (h *Handler) moveMaterial(returning bool) func(context.Context, *request) (int64, any, error) {
	return func(ctx context.Context, q *request) (int64, any, error) {
		key := strings.TrimSpace(q.PostFormValue("idempotency_key"))
		if key == "" {
			return 0, nil, ErrIdempotencyKeyRequired
		}
		var lines []MaterialMovementInput
		if raw := q.PostFormValue("quantity"); raw != "" || number(q.PostFormValue("product_id")) != 0 {
			quantity, err := amount(raw)
			if err != nil {
				return 0, nil, err
			}
			lines = append(lines, MaterialMovementInput{OperationID: number(q.PostFormValue("operation_id")), ProductID: number(q.PostFormValue("product_id")), Quantity: quantity, LotID: number(q.PostFormValue("lot_id")), SerialID: number(q.PostFormValue("serial_id")), IdempotencyKey: key, Return: returning})
		}
		products, err := h.products(ctx, q, "line_product_id", "line_product")
		if err != nil {
			return 0, nil, err
		}
		for i, product := range products {
			quantity, err := amount(q.row("line_quantity", i))
			if err != nil {
				return 0, nil, err
			}
			if quantity != 0 {
				lines = append(lines, MaterialMovementInput{OperationID: number(q.row("line_operation_id", i)), ProductID: product, Quantity: quantity, LotID: number(q.row("line_lot_id", i)), LotNumber: q.row("line_lot", i), IdempotencyKey: fmt.Sprintf("%s:%d", key, i), Return: returning})
			}
		}
		if len(lines) == 0 {
			return 0, nil, refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
		}
		return q.id, nil, h.executor.MoveMaterials(ctx, q.company, q.user, q.id, lines)
	}
}

func (h *Handler) createPlanningPolicy(ctx context.Context, q *request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	numbers, err := amounts(q.PostFormValue("lead_days"), q.PostFormValue("safety_stock"), q.PostFormValue("lot_quantity"))
	if err != nil {
		return 0, nil, err
	}
	if numbers[0] != float64(int(numbers[0])) || numbers[0] > 3650 {
		return 0, nil, refuse("Waktu tunggu adalah jumlah hari / The lead time is a number of days")
	}
	policy, err := h.planner.CreatePolicy(ctx, q.company, q.user, PlanningPolicyInput{ProductID: product, WarehouseID: number(q.PostFormValue("warehouse_id")), OrderType: PlanningOrderType(q.PostFormValue("order_type")), LeadDays: int(numbers[0]), SafetyStock: numbers[1], LotSizing: LotSizingRule(q.PostFormValue("lot_sizing")), LotQuantity: numbers[2], Inactive: yes(q.PostFormValue("inactive"))})
	return product, policy, err
}

func (h *Handler) runPlanning(ctx context.Context, q *request) (int64, any, error) {
	asOf, err := when(q.PostFormValue("as_of_date"))
	if err != nil {
		return 0, nil, err
	}
	if asOf.IsZero() {
		asOf = shared.BusinessToday()
	}
	run, err := h.planner.Run(ctx, q.company, q.user, asOf)
	return run.ID, run, err
}

func (h *Handler) savePlanningTimetable(ctx context.Context, q *request) (int64, any, error) {
	at, err := timeOfDay(strings.TrimSpace(q.PostFormValue("start")))
	if err != nil {
		return 0, nil, refuse("Tulis jam seperti 08:00 / Write a time like 08:00")
	}
	table := PlanningTimetable{Active: yes(q.PostFormValue("active")), At: at}
	for _, raw := range q.PostForm["weekday"] {
		day, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return 0, nil, refuse("Pilih harinya / Choose the day of the week")
		}
		table.Weekdays = append(table.Weekdays, day)
	}
	return q.company, nil, h.planner.SaveTimetable(ctx, q.company, q.user, table)
}

func (h *Handler) firmPlanningRecommendation(ctx context.Context, q *request) (int64, any, error) {
	firmed, err := h.planner.FirmRecommendation(ctx, q.company, q.user, q.id)
	return q.id, firmed, err
}

func (h *Handler) exceptionAction(ctx context.Context, q *request) (int64, any, error) {
	var owner *int64
	if id := number(q.PostFormValue("owner_id")); id != 0 {
		owner = &id
	}
	if err := choices.NewService(h.pool).CheckColleague(ctx, q.company, owner); err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrInvalidState, err)
	}
	return q.id, nil, h.exceptions.Act(ctx, q.company, q.user, q.id, strings.TrimSpace(q.PostFormValue("action")), strings.TrimSpace(q.PostFormValue("comment")), owner)
}

func (h *Handler) runScheduling(ctx context.Context, q *request) (int64, any, error) {
	asOf, err := when(q.PostFormValue("as_of"))
	if err != nil {
		return 0, nil, err
	}
	issues, err := h.scheduler.Run(ctx, q.company, q.user, asOf)
	if issues == nil {
		issues = []ScheduleException{}
	}
	return q.company, issues, err
}

func (h *Handler) rescheduleOperation(ctx context.Context, q *request) (int64, any, error) {
	start, err := when(q.PostFormValue("start"))
	if err != nil {
		return 0, nil, err
	}
	end, err := when(q.PostFormValue("end"))
	if err != nil {
		return 0, nil, err
	}
	return q.id, nil, h.scheduler.Reschedule(ctx, q.company, q.user, q.id, start, end)
}

func (h *Handler) splitOperation(ctx context.Context, q *request) (int64, any, error) {
	minutes, err := amount(q.PostFormValue("run_minutes"))
	if err != nil {
		return 0, nil, err
	}
	part, err := h.scheduler.Split(ctx, q.company, q.id, number(q.PostFormValue("work_center_id")), minutes)
	return q.id, map[string]int64{"operation_id": part}, err
}

func (h *Handler) createSubcontractOperation(ctx context.Context, q *request) (int64, any, error) {
	numbers, err := amounts(q.PostFormValue("quantity"), q.PostFormValue("cost"))
	if err != nil {
		return 0, nil, err
	}
	in := SendInput{CompanyID: q.company, ActorID: q.user, OperationID: number(q.PostFormValue("operation_id")), SupplierID: number(q.PostFormValue("supplier_id")), Quantity: numbers[0], ServiceOrder: q.PostFormValue("service_order"), IdempotencyKey: q.PostFormValue("idempotency_key")}
	if strings.TrimSpace(q.PostFormValue("cost")) != "" || strings.TrimSpace(in.ServiceOrder) == "" {
		in.Cost = &numbers[1]
	}
	id, err := h.executor.Send(ctx, in)
	return id, map[string]int64{"id": id}, err
}

// receiveSubcontractOperation adds goods that a supplier has sent back. It is done when all of them have come.
func (h *Handler) receiveSubcontractOperation(ctx context.Context, q *request) (int64, any, error) {
	quantity, err := amount(q.PostFormValue("quantity"))
	if err != nil {
		return 0, nil, err
	}
	if quantity <= 0 {
		return 0, nil, refuse("Isi jumlah lebih dari nol / Enter a quantity above zero")
	}
	return q.id, nil, h.executor.ReceiveFromSupplier(ctx, ReceiveInput{CompanyID: q.company, ActorID: q.user, ID: q.id, Quantity: quantity, Inspect: yes(q.PostFormValue("inspect")), InspectionID: number(q.PostFormValue("inspection_id")), IdempotencyKey: q.PostFormValue("idempotency_key")})
}

func outcomeOf(q *request) (OutcomeInput, error) {
	numbers, err := amounts(q.PostFormValue("accepted"), q.PostFormValue("back"), q.PostFormValue("refused"))
	if err != nil {
		return OutcomeInput{}, err
	}
	return OutcomeInput{CompanyID: q.company, ActorID: q.user, ID: q.id, DeliveryID: number(q.PostFormValue("delivery_id")), Accepted: numbers[0], Back: numbers[1], Refused: numbers[2], Reason: q.PostFormValue("reason"), IdempotencyKey: q.PostFormValue("idempotency_key")}, nil
}

func (h *Handler) judgeSubcontractOperation(ctx context.Context, q *request) (int64, any, error) {
	in, err := outcomeOf(q)
	if err != nil {
		return 0, nil, err
	}
	return q.id, nil, h.executor.JudgeSupplierGoods(ctx, in)
}

func (h *Handler) takeBackSubcontractGoods(ctx context.Context, q *request) (int64, any, error) {
	in, err := outcomeOf(q)
	if err != nil {
		return 0, nil, err
	}
	return q.id, nil, h.executor.TakeBackSupplierGoods(ctx, in)
}

func (h *Handler) takeBackReport(ctx context.Context, q *request) (int64, any, error) {
	report := number(chi.URLParam(q.Request, "reportID"))
	if report <= 0 {
		return 0, nil, ErrNotFound
	}
	order, err := h.executor.TakeBackReport(ctx, q.company, q.user, q.id, report, q.PostFormValue("reason"), h.hasPermission(q.Request, permManage))
	return order.ID, order, err
}

// tell hands something to quality. It takes effect when the worker has read it.
func (h *Handler) tell(ctx context.Context, company int64, event, aggregate string, aggregateID int64, payload any) error {
	return pgx.BeginFunc(ctx, h.pool, func(tx pgx.Tx) error {
		_, err := h.outbox.InsertEventTx(ctx, tx, outbox.PublishRequest{CompanyID: company, CorrelationID: uuid.New(), EventType: event, AggregateType: aggregate, AggregateID: aggregateID, Payload: payload})
		return err
	})
}

// orderAndStep names a production order of the company and one of its operations, for the text of a record of quality.
func (h *Handler) orderAndStep(ctx context.Context, q *request, order, operation int64) (string, error) {
	var name, step string
	err := h.pool.QueryRow(ctx, `SELECT o.number||' · '||p.sku,COALESCE((SELECT x.code||' '||x.name FROM mrp_work_order_operations x WHERE x.id=$3 AND x.work_order_id=o.id),'') FROM mrp_work_orders o JOIN products p ON p.id=o.product_id WHERE o.id=$1 AND o.company_id=$2`, order, q.company, operation).Scan(&name, &step)
	if err != nil {
		return "", missing(err)
	}
	if operation != 0 && step == "" {
		return "", refuse("Langkah ini bukan dari perintah produksi tersebut / That step is not one of the order")
	}
	if step != "" {
		name += " · " + step
	}
	return name, nil
}

// createInspection asks quality for an inspection of a production order. All that was sent with it is in its description,
// and an outcome is recorded as its result: goods that failed are put on hold.
func (h *Handler) createInspection(ctx context.Context, q *request) (int64, any, error) {
	order := number(q.PostFormValue("work_order_id"))
	if order == 0 {
		return 0, nil, refuse("Pilih perintah produksi / Choose the production order")
	}
	name, err := h.orderAndStep(ctx, q, order, number(q.PostFormValue("operation_id")))
	if err != nil {
		return 0, nil, err
	}
	var notes []string
	for _, field := range [][2]string{{"plan_id", "Plan"}, {"defect_code", "Defect"}, {"disposition", "Disposition"}, {"result", "Result"}} {
		if text := strings.TrimSpace(q.PostFormValue(field[0])); text != "" && text != "0" && text != "{}" {
			notes = append(notes, field[1]+": "+text)
		}
	}
	about := strings.Join(notes, "\n")
	event := qms.InspectionRequested{CreateInspectionRequest: qms.CreateInspectionRequest{CompanyID: q.company, Name: shared.CleanText("Produksi / Production "+name, 200), Description: strings.TrimSpace(name + "\n" + about), ReferenceModule: qms.HoldModuleWorkOrder, ReferenceID: &order, ActorID: q.user}}
	switch status := strings.ToUpper(strings.TrimSpace(q.PostFormValue("status"))); status {
	case "", "PENDING":
	case "PASSED", "FAILED", "HOLD":
		event.Results = []qms.InspectionResultInput{{CharacteristicName: "Hasil / Outcome", ExpectedValue: "PASSED", ActualValue: status, IsConforming: status == "PASSED", Notes: about}}
	default:
		return 0, nil, refuse("Hasilnya PASSED, FAILED, HOLD, atau PENDING / The outcome is PASSED, FAILED, HOLD or PENDING")
	}
	return order, map[string]string{"message": "inspection requested"}, h.tell(ctx, q.company, "mrp.inspection.requested", "WorkOrder", order, event)
}

func (h *Handler) createInspectionPlan(ctx context.Context, q *request) (int64, any, error) {
	product, err := h.product(ctx, q)
	if err != nil {
		return 0, nil, err
	}
	name := strings.TrimSpace(q.PostFormValue("name"))
	if product == 0 || name == "" {
		return 0, nil, refuse("Isi produk dan nama rencana / Enter the product and a name for the plan")
	}
	var about string
	if step := number(q.PostFormValue("routing_operation_id")); step != 0 {
		if err := h.pool.QueryRow(ctx, `SELECT 'Step: '||s.code||' '||s.name FROM mrp_routing_operations s JOIN mrp_routings r ON r.id=s.routing_id WHERE s.id=$1 AND r.company_id=$2`, step, q.company).Scan(&about); err != nil {
			return 0, nil, missing(err)
		}
	}
	if raw := q.PostFormValue("required"); raw != "" {
		about = strings.TrimSpace(about + "\n" + map[bool]string{true: "Required", false: "Optional"}[yes(raw)])
	}
	req := qms.CreateInspectionPlanRequest{CompanyID: q.company, Name: name, Description: about, ReferenceModule: qms.HoldModuleProduct, ReferenceID: product, ActorID: q.user}
	return product, map[string]string{"message": "inspection plan requested"}, h.tell(ctx, q.company, "mrp.inspection_plan.requested", "Product", product, req)
}

func (h *Handler) createNCR(ctx context.Context, q *request) (int64, any, error) {
	title, description := strings.TrimSpace(q.PostFormValue("number")), strings.TrimSpace(q.PostFormValue("description"))
	if title == "" || description == "" {
		return 0, nil, refuse("Isi judul dan uraian / Enter a title and a description")
	}
	var source *int64
	if id := number(q.PostFormValue("inspection_id")); id > 0 {
		source = &id
	}
	req := qms.CreateNCRRequest{CompanyID: q.company, Title: title, Description: description, SourceType: "INSPECTION", SourceID: source, DetectedBy: q.user, ActorID: q.user}
	return 0, map[string]string{"message": "ncr requested"}, h.tell(ctx, q.company, "mrp.ncr.requested", "WorkOrder", number(q.PostFormValue("inspection_id")), req)
}

func (h *Handler) createCAPA(ctx context.Context, q *request) (int64, any, error) {
	ncr, action := number(q.PostFormValue("ncr_id")), strings.TrimSpace(q.PostFormValue("action"))
	if ncr <= 0 || action == "" {
		return 0, nil, refuse("Isi ketidaksesuaian dan tindakannya / Enter the nonconformity and the action")
	}
	due, err := dayOf(q.PostFormValue("due_date"))
	if err != nil {
		return 0, nil, err
	}
	req := qms.CreateCAPARequest{CompanyID: q.company, Title: fmt.Sprintf("CAPA for NCR %d", ncr), Description: action, SourceType: "NCR", SourceID: &ncr, TargetDate: due, ActorID: q.user, OwnerID: q.user}
	return ncr, map[string]string{"message": "capa requested"}, h.tell(ctx, q.company, "mrp.capa.requested", "WorkOrder", ncr, req)
}

func (h *Handler) createQualityHold(ctx context.Context, q *request) (int64, any, error) {
	order, reason := number(q.PostFormValue("work_order_id")), strings.TrimSpace(q.PostFormValue("reason"))
	if order <= 0 || reason == "" {
		return 0, nil, refuse("Isi perintah produksi dan alasannya / Enter the production order and the reason")
	}
	operation := number(q.PostFormValue("operation_id"))
	name, err := h.orderAndStep(ctx, q, order, operation)
	if err != nil {
		return 0, nil, err
	}
	if operation != 0 {
		reason += " (" + name + ")"
	}
	if inspection := number(q.PostFormValue("inspection_id")); inspection != 0 {
		reason += fmt.Sprintf(" (inspection %d)", inspection)
	}
	req := qms.CreateQualityHoldRequest{CompanyID: q.company, ReferenceModule: qms.HoldModuleWorkOrder, ReferenceID: order, Reason: reason, ActorID: q.user}
	return order, map[string]string{"message": "quality hold requested"}, h.tell(ctx, q.company, "mrp.quality_hold.requested", "WorkOrder", order, req)
}

func (h *Handler) releaseQualityHold(ctx context.Context, q *request) (int64, any, error) {
	var order int64
	err := h.pool.QueryRow(ctx, `SELECT reference_id FROM qms_holds WHERE id=$1 AND company_id=$2 AND reference_module=$3 AND status='ACTIVE'`, q.id, q.company, qms.HoldModuleWorkOrder).Scan(&order)
	if err != nil {
		return 0, nil, missing(err)
	}
	// Quality answers later; whoever asks hears at once that it will not.
	if h.quality != nil {
		if err := h.quality.MayRelease(ctx, q.id, q.company, q.user); errors.Is(err, qms.ErrHoldOfInspection) || errors.Is(err, qms.ErrOwnInspection) || errors.Is(err, qms.ErrGoodsToDecide) {
			return 0, nil, fmt.Errorf("%w: %w", ErrInvalidState, err)
		} else if err != nil {
			return 0, nil, err
		}
	}
	payload, err := json.Marshal(map[string]int64{"hold_id": q.id, "actor_id": q.user})
	if err != nil {
		return 0, nil, err
	}
	return q.id, nil, h.tell(ctx, q.company, "mrp.quality_hold.release_requested", "WorkOrder", order, json.RawMessage(payload))
}

func (h *Handler) savePolicy(ctx context.Context, q *request) (int64, any, error) {
	if h.compliance == nil {
		return 0, nil, errComplianceUnavailable
	}
	policy := ControlledRecordPolicy{RecordType: q.PostFormValue("record_type"), RequiresSignature: yes(q.PostFormValue("requires_signature")), Active: yes(q.PostFormValue("active")), RetentionDays: int(number(q.PostFormValue("retention_days"))), ApproverRoles: q.PostForm["approver_role"]}
	return 0, nil, h.compliance.SavePolicy(ctx, q.company, q.user, policy)
}
