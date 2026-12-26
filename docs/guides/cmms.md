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
- **Spare Parts:** A catalogue (unit cost, minimum and maximum quantity, reorder point, delivery time) and what
  each work order uses of it, see below.
- **Changing records:** Assets, spare parts and schedules are changed on their pages. A schedule can be paused and
  goes on later; what fell due in between is made up for once. When an asset is retired or scrapped, its schedules
  are paused, and it takes no new one.
- **Meter Readings:** Tracking of usage or environmental metrics (e.g., hours, temperature, pressure) against assets.
- **Sensors:** Devices send readings with an API key, each of them once, see [Devices](integrations.md#devices). A
  sensor that is out of use takes none.
- **Predictive Models and Alerts:** Active model metadata is stored per company. The
  batch evaluator (`POST /cmms/predictive/evaluate`) selects the latest reading and
  creates at most one open critical alert per sensor/model anomaly. The unique partial
  index `uq_cmms_predictive_alert_open` (migration `000140`) enforces that one open
  alert, and the insert uses `ON CONFLICT DO NOTHING`, so retries and concurrent
  evaluations are safe. The default anomaly threshold is `1000`; callers can inject a
  finite anomaly-specific threshold rule.

## Spare parts and the stock

A spare part can be linked to a product and a warehouse, both of the company (or a product that all companies share).

- **With both**, the part comes from the stock. Issuing it to a work order takes the quantity out of that warehouse, in
  the unit of the product, at the average cost of the stock; the cost that somebody types does not count. The journal
  debits the account that is chosen for spare parts of maintenance and credits the stock (`inventory.maintenance.expense`
  and `inventory.adjustment.inventory` in the [account mapping](../reference/account-mapping.md)). Without the first
  account, with too little stock, in a closed period or under a quality hold nothing is issued, and the page says why.
- **What comes back** is entered on the page of the work order, as a whole or in parts, until the order is closed, so
  also after the work is done or was cancelled. It goes back to the warehouse that it left, at the cost at which it
  left, also if the part is linked to something else by then.
- **Without a link**, or with one half of it, the typed cost stays and no stock moves.
- What was issued before migration `000230` moved no stock. When some of that comes back, none moves either.
- `v0.10-core` was certified with links that move nothing, and keeps it so: there, issuing sets the date only, nothing
  comes back, and records are not changed on pages (`cmms.Service.MoveStock` is not called).

Issuing and taking back need `cmms.work_order.execute`. The movements are called `CMMS-PART-<n>`, and
`CMMS-PART-<n>-BACK-<q>` for what comes back.

## Hourly scan of schedules

The worker makes the work orders that are due every hour, in the name of `CMMS_SYSTEM_USER_ID`, or of
`WORKER_SYSTEM_USER_ID` when that is `0`. Under `v0.10-core` the scan does nothing without the first.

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
- **Inventory and accounting:** a spare part that is linked to a product and a
  warehouse leaves the stock when it is issued, with its journal. No purchase
  request is made.

## Gaps

Advanced predictive inference, model training, persisted/configurable per-sensor
threshold policy, real-time streaming dashboards, detailed project-based cost
accounting, and a dedicated mobile offline-first execution app for field technicians
are not currently supported out-of-the-box. The current evaluator is a deliberately
explicit heuristic (`reading > 1000`) unless an application injects a threshold rule.
