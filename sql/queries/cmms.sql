-- =============================================================================
-- CMMS WORK ORDERS
-- =============================================================================

-- name: InsertWorkOrder :one
INSERT INTO work_orders (company_id, number, title, description, asset_id, location_id, priority, status, category, requester_id, assignee_id, planned_start, planned_end, estimated_hours, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
RETURNING id;

-- name: GetWorkOrder :one
SELECT wo.id, wo.company_id, wo.number, wo.title, wo.description, wo.asset_id, wo.location_id,
       wo.priority, wo.status, wo.category, wo.requester_id, wo.assignee_id,
       wo.planned_start, wo.planned_end, wo.actual_start, wo.actual_end,
       wo.estimated_hours, wo.actual_hours, wo.created_by, wo.created_at, wo.updated_at,
       a.name AS asset_name, l.name AS location_name
FROM work_orders wo
LEFT JOIN assets a ON wo.asset_id = a.id AND a.company_id = wo.company_id
LEFT JOIN locations l ON wo.location_id = l.id AND l.company_id = wo.company_id
WHERE wo.id = sqlc.arg(id) AND wo.company_id = sqlc.arg(company_id);

-- name: ListWorkOrders :many
SELECT wo.id, wo.company_id, wo.number, wo.title, wo.description, wo.asset_id, wo.location_id,
       wo.priority, wo.status, wo.category, wo.requester_id, wo.assignee_id,
       wo.planned_start, wo.planned_end, wo.actual_start, wo.actual_end,
       wo.estimated_hours, wo.actual_hours, wo.created_by, wo.created_at, wo.updated_at,
       a.name AS asset_name, l.name AS location_name
FROM work_orders wo
LEFT JOIN assets a ON wo.asset_id = a.id
LEFT JOIN locations l ON wo.location_id = l.id
WHERE wo.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(asset_id)::int8 IS NULL OR wo.asset_id = sqlc.narg(asset_id)::int8)
  AND (sqlc.narg(location_id)::int8 IS NULL OR wo.location_id = sqlc.narg(location_id)::int8)
  AND (sqlc.narg(assignee_id)::int8 IS NULL OR wo.assignee_id = sqlc.narg(assignee_id)::int8)
  AND (sqlc.narg(status)::text IS NULL OR wo.status = sqlc.narg(status)::text)
  AND (sqlc.narg(priority)::text IS NULL OR wo.priority = sqlc.narg(priority)::text)
  AND (sqlc.narg(category)::text IS NULL OR wo.category = sqlc.narg(category)::text)
  AND (sqlc.narg(date_from)::timestamptz IS NULL OR wo.planned_start >= sqlc.narg(date_from)::timestamptz)
  AND (sqlc.narg(date_to)::timestamptz IS NULL OR wo.planned_end <= sqlc.narg(date_to)::timestamptz)
ORDER BY wo.planned_start ASC NULLS LAST
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: UpdateWorkOrderStatus :execrows
-- Compare-and-set on the status the caller validated the transition from.
UPDATE work_orders
SET status = sqlc.arg(status), updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id) AND status = sqlc.arg(from_status);

-- name: CompleteWorkOrder :execrows
UPDATE work_orders
SET status = 'COMPLETED', actual_hours = COALESCE(sqlc.narg(actual_hours)::double precision, actual_hours), updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id) AND status IN ('IN_PROGRESS', 'ON_HOLD');

-- name: CloseWorkOrder :execrows
UPDATE work_orders
SET status = 'CLOSED', updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id) AND status = 'COMPLETED';

-- name: NextWorkOrderNumber :one
-- WO-<year>-<number>
SELECT next_document_number('work_orders', 'number', @company_id::bigint, 'WO', TO_CHAR(NOW(), 'YYYY'), 5)::text;

-- =============================================================================
-- WORK ORDER TASKS
-- =============================================================================

-- name: InsertWorkOrderTask :one
INSERT INTO work_order_tasks (work_order_id, sequence, title, description, status, assignee_id, estimated_hours)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id;

-- name: GetWorkOrderTask :one
-- Scoped through the work order's company.
SELECT t.id, t.work_order_id, t.sequence, t.title, t.description, t.status, t.assignee_id,
       t.estimated_hours, t.actual_hours, t.completed_at, t.created_at, t.updated_at
FROM work_order_tasks t
JOIN work_orders wo ON wo.id = t.work_order_id
WHERE t.id = sqlc.arg(id) AND wo.company_id = sqlc.arg(company_id);

-- name: ListWorkOrderTasks :many
-- Scoped through the work order's company.
SELECT t.id, t.work_order_id, t.sequence, t.title, t.description, t.status, t.assignee_id,
       t.estimated_hours, t.actual_hours, t.completed_at, t.created_at, t.updated_at
FROM work_order_tasks t
JOIN work_orders wo ON wo.id = t.work_order_id
WHERE t.work_order_id = sqlc.arg(work_order_id) AND wo.company_id = sqlc.arg(company_id)
ORDER BY t.sequence;

-- =============================================================================
-- ASSETS
-- =============================================================================

-- name: InsertAsset :one
INSERT INTO assets (company_id, code, name, description, asset_type, parent_id, location_id,
                    manufacturer, model, serial_number, install_date, warranty_expiry, status, criticality)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING id;

-- name: GetAsset :one
SELECT id, company_id, code, name, description, asset_type, parent_id, location_id,
       manufacturer, model, serial_number, install_date, warranty_expiry,
       status, criticality, created_at, updated_at
FROM assets
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: ListAssets :many
SELECT id, company_id, code, name, description, asset_type, parent_id, location_id,
       manufacturer, model, serial_number, install_date, warranty_expiry,
       status, criticality, created_at, updated_at
FROM assets
WHERE company_id = sqlc.arg(company_id)
  AND (sqlc.narg(location_id)::int8 IS NULL OR location_id = sqlc.narg(location_id)::int8)
  AND (sqlc.narg(asset_type)::text IS NULL OR asset_type = sqlc.narg(asset_type)::text)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(search)::text IS NULL OR code ILIKE '%' || sqlc.narg(search)::text || '%' OR name ILIKE '%' || sqlc.narg(search)::text || '%')
ORDER BY code
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- =============================================================================
-- LOCATIONS
-- =============================================================================

-- name: InsertLocation :one
INSERT INTO locations (company_id, code, name, description, parent_id, address, gps_lat, gps_lng, active)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
RETURNING id;

-- name: GetLocation :one
SELECT id, company_id, code, name, description, parent_id, address, gps_lat, gps_lng, active, created_at, updated_at
FROM locations
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: ListLocations :many
SELECT id, company_id, code, name, description, parent_id, address, gps_lat, gps_lng, active, created_at, updated_at
FROM locations
WHERE company_id = $1
ORDER BY code;

-- =============================================================================
-- PREVENTIVE MAINTENANCE SCHEDULES
-- =============================================================================

-- name: InsertPMSchedule :one
INSERT INTO pm_schedules (company_id, asset_id, name, description, frequency_type, frequency_value,
                          meter_reading_type, task_template_id, next_due_date, next_due_meter, active)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id;

-- name: GetPMSchedule :one
SELECT id, company_id, asset_id, name, description, frequency_type, frequency_value,
       meter_reading_type, task_template_id, next_due_date, next_due_meter, active, created_at, updated_at
FROM pm_schedules
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: ListPMSchedules :many
SELECT id, company_id, asset_id, name, description, frequency_type, frequency_value,
       meter_reading_type, task_template_id, next_due_date, next_due_meter, active, created_at, updated_at
FROM pm_schedules
WHERE company_id = sqlc.arg(company_id) AND asset_id = sqlc.arg(asset_id)
ORDER BY created_at;

-- name: ListDuePMSchedules :many
-- as_of is the caller's UTC date, so due-ness does not depend on the
-- session time zone.
SELECT id, company_id, asset_id, name, description, frequency_type, frequency_value,
       meter_reading_type, task_template_id, next_due_date, next_due_meter, active, created_at, updated_at
FROM pm_schedules
WHERE company_id = sqlc.arg(company_id)
  AND active = true
  AND (next_due_date IS NOT NULL AND next_due_date <= sqlc.arg(as_of)::date
       OR next_due_meter IS NOT NULL AND next_due_meter <= (
           SELECT value FROM meter_readings WHERE asset_id = pm_schedules.asset_id
           AND reading_type = pm_schedules.meter_reading_type
           ORDER BY reading_date DESC, id DESC LIMIT 1
       ))
ORDER BY next_due_date ASC NULLS LAST;

-- name: ListAllDuePMSchedules :many
-- as_of is the caller's UTC date (see ListDuePMSchedules).
SELECT id, company_id, asset_id, name, description, frequency_type, frequency_value,
       meter_reading_type, task_template_id, next_due_date, next_due_meter, active, created_at, updated_at
FROM pm_schedules
WHERE active = true
  AND (next_due_date IS NOT NULL AND next_due_date <= sqlc.arg(as_of)::date
       OR next_due_meter IS NOT NULL AND next_due_meter <= (
           SELECT value FROM meter_readings WHERE asset_id = pm_schedules.asset_id
           AND reading_type = pm_schedules.meter_reading_type
           ORDER BY reading_date DESC, id DESC LIMIT 1
       ))
ORDER BY company_id ASC, next_due_date ASC NULLS LAST;

-- name: LinkWorkOrderPMSchedule :exec
UPDATE work_orders SET pm_schedule_id = sqlc.arg(pm_schedule_id)
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: UpdatePMScheduleNextDue :execrows
-- Compare-and-set: advances the schedule only while it still has the due
-- values the caller generated from, so overlapping scans advance it once.
UPDATE pm_schedules
SET next_due_date = sqlc.narg(next_due_date), next_due_meter = sqlc.narg(next_due_meter), updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id)
  AND next_due_date IS NOT DISTINCT FROM sqlc.narg(expected_date)::date
  AND next_due_meter IS NOT DISTINCT FROM sqlc.narg(expected_meter)::float8;

-- =============================================================================
-- TASK TEMPLATES
-- =============================================================================

-- name: InsertTaskTemplate :one
INSERT INTO task_templates (company_id, name, description, category, estimated_hours, instructions, safety_notes)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING id;

-- name: GetTaskTemplate :one
SELECT id, company_id, name, description, category, estimated_hours, instructions, safety_notes, created_at, updated_at
FROM task_templates
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: ListTaskTemplates :many
SELECT id, company_id, name, description, category, estimated_hours, instructions, safety_notes, created_at, updated_at
FROM task_templates
WHERE company_id = $1
ORDER BY name;

-- =============================================================================
-- TASK TEMPLATE STEPS
-- =============================================================================

-- name: InsertTaskTemplateStep :exec
INSERT INTO task_template_steps (task_template_id, sequence, title, description, estimated_hours, instructions)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListTaskTemplateSteps :many
-- Scoped through the task template's company.
SELECT s.id, s.task_template_id, s.sequence, s.title, s.description, s.estimated_hours, s.instructions, s.created_at
FROM task_template_steps s
JOIN task_templates tt ON tt.id = s.task_template_id
WHERE s.task_template_id = sqlc.arg(task_template_id) AND tt.company_id = sqlc.arg(company_id)
ORDER BY s.sequence;

-- =============================================================================
-- SPARE PARTS
-- =============================================================================

-- name: InsertSparePart :one
INSERT INTO spare_parts (company_id, code, name, description, category, unit_of_measure,
                         min_quantity, max_quantity, reorder_point, lead_time_days, unit_cost, critical_spare,
                         product_id, warehouse_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING id;

-- name: GetSparePart :one
SELECT id, company_id, code, name, description, category, unit_of_measure,
       min_quantity, max_quantity, reorder_point, lead_time_days, unit_cost, critical_spare, created_at, updated_at,
       product_id, warehouse_id
FROM spare_parts
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: ListSpareParts :many
-- Carries the linked product's SKU and warehouse's code for display; the
-- links were checked against the company on create.
SELECT sp.id, sp.company_id, sp.code, sp.name, sp.description, sp.category, sp.unit_of_measure,
       sp.min_quantity, sp.max_quantity, sp.reorder_point, sp.lead_time_days, sp.unit_cost, sp.critical_spare,
       sp.created_at, sp.updated_at, sp.product_id, sp.warehouse_id,
       p.sku AS product_sku, w.code AS warehouse_code
FROM spare_parts sp
LEFT JOIN products p ON p.id = sp.product_id
LEFT JOIN warehouses w ON w.id = sp.warehouse_id
WHERE sp.company_id = $1
ORDER BY sp.code;

-- name: SparePartProductVisible :one
-- A product links to a spare part when it belongs to the company or is shared
-- (company_id NULL), the sales-plan rule.
SELECT EXISTS (
    SELECT 1 FROM products
    WHERE id = sqlc.arg(product_id)
      AND (company_id IS NULL OR company_id = sqlc.arg(company_id))
      AND deleted_at IS NULL
) AS visible;

-- name: SparePartWarehouseVisible :one
-- A warehouse links to a spare part when its branch belongs to the company.
SELECT EXISTS (
    SELECT 1 FROM warehouses w
    JOIN branches b ON b.id = w.branch_id
    WHERE w.id = sqlc.arg(warehouse_id) AND b.company_id = sqlc.arg(company_id)
) AS visible;

-- name: ListSparePartProductOptions :many
-- Active products of the company plus shared ones, for the spare-part form;
-- the company's own products come first, after the one that is chosen already;
-- the list is capped at 500.
SELECT id, sku, name
FROM products
WHERE (company_id IS NULL OR company_id = sqlc.arg(company_id))
  AND (is_active AND deleted_at IS NULL OR id = sqlc.narg(chosen))
ORDER BY (id = sqlc.narg(chosen)) DESC NULLS LAST, (company_id IS NULL), sku
LIMIT 500;

-- name: ListSparePartWarehouseOptions :many
-- Warehouses whose branch belongs to the company, for the spare-part form.
SELECT w.id, w.code, w.name
FROM warehouses w
JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = sqlc.arg(company_id)
ORDER BY w.code;

-- =============================================================================
-- WORK ORDER SPARE PARTS
-- =============================================================================

-- name: InsertWorkOrderSparePart :one
INSERT INTO work_order_spare_parts (work_order_id, spare_part_id, quantity, unit_cost, total_cost)
VALUES ($1, $2, sqlc.arg(quantity)::float8, sqlc.arg(unit_cost)::float8, sqlc.arg(total_cost)::float8)
RETURNING id;

-- name: GetWorkOrderSparePart :one
-- Scoped through the work order's company.
SELECT u.id, u.work_order_id, u.spare_part_id, u.quantity::float8 AS quantity, u.returned_quantity::float8 AS returned_quantity,
       u.unit_cost::float8 AS unit_cost, u.total_cost::float8 AS total_cost, u.issued_at, u.issued_by, u.created_at,
       u.product_id, u.warehouse_id, p.code, p.name, p.unit_of_measure,
       (p.product_id IS NOT NULL AND p.warehouse_id IS NOT NULL)::boolean AS stocked
FROM work_order_spare_parts u
JOIN work_orders wo ON wo.id = u.work_order_id
JOIN spare_parts p ON p.id = u.spare_part_id
WHERE u.id = sqlc.arg(id) AND wo.company_id = sqlc.arg(company_id);

-- name: ListWorkOrderSpareParts :many
-- Scoped through the work order's company.
SELECT u.id, u.work_order_id, u.spare_part_id, u.quantity::float8 AS quantity, u.returned_quantity::float8 AS returned_quantity,
       u.unit_cost::float8 AS unit_cost, u.total_cost::float8 AS total_cost, u.issued_at, u.issued_by, u.created_at,
       u.product_id, u.warehouse_id, p.code, p.name, p.unit_of_measure,
       (p.product_id IS NOT NULL AND p.warehouse_id IS NOT NULL)::boolean AS stocked
FROM work_order_spare_parts u
JOIN work_orders wo ON wo.id = u.work_order_id
JOIN spare_parts p ON p.id = u.spare_part_id
WHERE u.work_order_id = sqlc.arg(work_order_id) AND wo.company_id = sqlc.arg(company_id)
ORDER BY u.id;

-- =============================================================================
-- METER READINGS
-- =============================================================================

-- name: InsertMeterReading :one
INSERT INTO meter_readings (asset_id, reading_type, value, reading_date, entered_by, notes)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING id;

-- name: GetMeterReading :one
-- Scoped through the asset's company.
SELECT m.id, m.asset_id, m.reading_type, m.value, m.reading_date, m.entered_by, m.notes, m.created_at
FROM meter_readings m
JOIN assets a ON a.id = m.asset_id
WHERE m.id = sqlc.arg(id) AND a.company_id = sqlc.arg(company_id);

-- name: ListMeterReadings :many
-- Scoped through the asset's company.
SELECT m.id, m.asset_id, m.reading_type, m.value, m.reading_date, m.entered_by, m.notes, m.created_at
FROM meter_readings m
JOIN assets a ON a.id = m.asset_id
WHERE m.asset_id = sqlc.arg(asset_id) AND a.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(reading_type)::text IS NULL OR m.reading_type = sqlc.narg(reading_type))
ORDER BY m.reading_date DESC, m.id DESC
LIMIT sqlc.arg(row_limit);


-- name: CreateIoTSensor :one
INSERT INTO cmms_iot_sensors (
    company_id, asset_id, sensor_code, sensor_type, status
) VALUES (
    $1, $2, $3, $4, $5
) RETURNING id;

-- name: GetIoTSensor :one
SELECT id, company_id, asset_id, sensor_code, sensor_type, status,
       last_reading_at, last_reading_value, created_at
FROM cmms_iot_sensors
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: UpdateIoTSensorReading :exec
UPDATE cmms_iot_sensors
SET last_reading_at = sqlc.arg(last_reading_at), last_reading_value = sqlc.arg(last_reading_value)
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id)
  AND (last_reading_at IS NULL OR last_reading_at <= sqlc.arg(last_reading_at));

-- name: InsertIoTReading :one
INSERT INTO cmms_iot_readings (
    sensor_id, value, timestamp
) VALUES (
    $1, $2, NOW()
) RETURNING id;

-- name: InsertIoTReadingAt :one
-- Inserts only for a sensor of the company; no row otherwise.
INSERT INTO cmms_iot_readings (sensor_id, value, timestamp)
SELECT s.id, sqlc.arg(value), sqlc.arg(reading_at)
FROM cmms_iot_sensors s
WHERE s.id = sqlc.arg(sensor_id) AND s.company_id = sqlc.arg(company_id)
RETURNING id;

-- name: CreatePredictiveModel :one
INSERT INTO cmms_predictive_models (
    company_id, asset_type, model_name, version, accuracy, is_active
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING id;

-- name: CreatePredictiveAlert :one
-- Returns no row when an open alert already exists for the same company,
-- asset, sensor and model (uq_cmms_predictive_alert_open, 000140).
INSERT INTO cmms_predictive_alerts (
    company_id, asset_id, sensor_id, model_id, severity, description
) VALUES (
    $1, $2, $3, $4, $5, $6
)
ON CONFLICT (company_id, asset_id, sensor_id, model_id)
    WHERE resolved_at IS NULL AND sensor_id IS NOT NULL AND model_id IS NOT NULL
    DO NOTHING
RETURNING id;

-- name: ResolvePredictiveAlert :exec
UPDATE cmms_predictive_alerts
SET resolved_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id);

-- name: ListPredictiveAnomalies :many
SELECT s.company_id, s.asset_id, s.id AS sensor_id, m.id AS model_id,
       r.value, r.timestamp
FROM cmms_iot_sensors s
JOIN assets a ON a.id = s.asset_id AND a.company_id = s.company_id
JOIN LATERAL (
    SELECT value, timestamp
    FROM cmms_iot_readings r
    WHERE r.sensor_id = s.id
    ORDER BY r.timestamp DESC, r.id DESC
    LIMIT 1
) r ON TRUE
JOIN LATERAL (
    SELECT pm.id
    FROM cmms_predictive_models pm
    WHERE pm.company_id = s.company_id
      AND pm.is_active = TRUE
      AND (pm.asset_type = '' OR pm.asset_type = a.asset_type)
    ORDER BY pm.deployed_at DESC, pm.id DESC
    LIMIT 1
) m ON TRUE
WHERE s.company_id = $1
  AND NOT EXISTS (
      SELECT 1
      FROM cmms_predictive_alerts pa
      WHERE pa.company_id = s.company_id
        AND pa.asset_id = s.asset_id
        AND pa.sensor_id = s.id
        AND pa.model_id = m.id
        AND pa.resolved_at IS NULL
  );
