# Computerized Maintenance Management System (CMMS)

## Current status

**Core implementation with advanced telemetry foundations.** The Horizon foundation
supports maintenance operations in `internal/cmms/`. IoT readings, predictive-model
metadata, and idempotent anomaly alerts are now persisted and exposed through the
service boundary; these are deterministic foundations, not a replacement for a
calibrated ML platform.

## Supported scope

- **Work Orders:** Full lifecycle management (Draft, Planned, Scheduled, In Progress, On Hold, Completed, Cancelled, Closed). Includes prioritization, categorization, assignment, and tracking of estimated vs. actual hours.
- **Assets:** Hierarchical asset management (parent-child relationships) with tracking of asset types, specifications, warranties, manufacturers, and criticality levels.
- **Locations:** Hierarchical physical locations with GPS coordinates.
- **Preventive Maintenance (PM):** Scheduling based on calendar frequency (daily, weekly, monthly, etc.) or meter readings (hours, cycles, distance). A meter-based schedule is due once the latest reading of its meter type reaches `next_due_meter`. Generating a PM work order is a compare-and-set on the schedule's `next_due_date`/`next_due_meter`, so two concurrent runs (the hourly worker scan and "Run due") create one work order per due point.
- **Task Templates:** Reusable task templates with step-by-step instructions and safety notes for standardized maintenance procedures.
- **Spare Parts:** A spare-part catalogue (unit cost, min/max quantity, reorder point, lead time) with optional product/warehouse links, and usage tracking on work orders: parts are added to an open work order and later marked issued. The create form offers the company's products (and shared ones) and the warehouses of the company's branches; a product or warehouse of another company is refused (migration `000146`, `spare_parts.product_id` / `warehouse_id`). The list shows the linked product SKU and warehouse code. Stock movement is not posted: the links are catalogue information only, and adding or issuing a part writes no inventory movement and no journal entry. A completed, closed or cancelled work order refuses new or issued parts.
- **Meter Readings:** Tracking of usage or environmental metrics (e.g., hours, temperature, pressure) against assets.
- **IoT Readings:** Company-checked sensor readings are persisted with their event
  timestamp and update the sensor's latest state.
- **Predictive Models and Alerts:** Active model metadata is stored per company. The
  batch evaluator (`POST /cmms/predictive/evaluate`) selects the latest reading and
  creates at most one open critical alert per sensor/model anomaly. The unique partial
  index `uq_cmms_predictive_alert_open` (migration `000140`) enforces that one open
  alert, and the insert uses `ON CONFLICT DO NOTHING`, so retries and concurrent
  evaluations are safe. The default anomaly threshold is `1000`; callers can inject a
  finite anomaly-specific threshold rule.

## Data rules

- Every by-id read and write is scoped by the active company. Work orders, assets,
  locations and PM schedules refuse references to another company's rows, and
  migration `000138` enforces the same rule with composite company foreign keys.
- Numeric inputs must be finite: NaN or Inf estimated hours, spare-part costs and
  quantities, meter readings and IoT readings are refused, as are negative hours,
  costs and quantities and a maximum quantity below the minimum.
- Work-order, asset, PM-schedule, meter-reading and spare-part writes, IoT sensors,
  IoT readings, predictive models and new predictive alerts are recorded in
  `audit_logs` with the acting user.

## Integrations

- **QMS:** a `qms.calibration.required` outbox event creates a high-priority
  calibration work order for the asset, when the asset belongs to the event's company.
- **Fixed assets:** none. CMMS does not handle `fixed_assets.asset.disposed`; the
  outbox dispatcher acknowledges those events as unhandled.
- **Inventory, procurement and accounting:** a spare part may link to an inventory
  product and warehouse (catalogue links only). Spare-part usage posts no stock
  movement, purchase request or cost entry.

## Gaps

Advanced predictive inference, model training, persisted/configurable per-sensor
threshold policy, real-time streaming dashboards, detailed project-based cost
accounting, and a dedicated mobile offline-first execution app for field technicians
are not currently supported out-of-the-box. The current evaluator is a deliberately
explicit heuristic (`reading > 1000`) unless an application injects a threshold rule.
