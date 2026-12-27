# Computerized Maintenance Management System (CMMS)

## Current status

Maintenance is `internal/cmms/`. Work orders, assets, schedules, meters and spare parts are served in every release
profile; sensors, their limits and alerts in `full` only. Limits are compared with what a sensor measures. Nothing
predicts a failure: models are stored as names and versions, and no program evaluates them.

## Supported scope

- **Work Orders:** Full lifecycle management (Draft, Planned, Scheduled, In Progress, On Hold, Completed, Cancelled, Closed). Includes prioritization, categorization, assignment, and tracking of estimated vs. actual hours.
- **Assets:** Hierarchical asset management (parent-child relationships) with tracking of asset types, specifications, warranties, manufacturers, and criticality levels.
- **Locations:** Hierarchical physical locations with GPS coordinates.
- **Preventive Maintenance (PM):** Scheduling based on calendar frequency (daily, weekly, monthly, etc.) or meter readings (hours, cycles, distance). A meter-based schedule is due once the latest reading of its meter type reaches `next_due_meter`. Generating a PM work order is a compare-and-set on the schedule's `next_due_date`/`next_due_meter`, so two concurrent runs (the hourly worker scan and "Run due") create one work order per due point.
- **Task Templates:** Reusable task templates with step-by-step instructions and safety notes for standardized maintenance procedures.
- **Spare Parts:** A catalogue (unit cost, minimum and maximum quantity, reorder point, delivery time) and what
  each work order uses of it, see below.
- **Changing records:** Assets, spare parts and schedules are changed on their pages. A schedule can be paused and
  goes on later; what fell due in between is made up for once. A step keeps its description, hours and instructions, which
  no page shows, as long as it is called the same. When an asset is retired or scrapped, its schedules
  are paused, and it takes no new one.
- **Meter Readings:** Tracking of usage or environmental metrics (e.g., hours, temperature, pressure) against assets.
- **Sensors:** Devices send readings with an API key, each of them once, see [Devices](integrations.md#devices). A
  sensor that is out of use takes none, and nobody enters a reading of the future or of more than a year ago.
- **Limits and alerts:** see below.

## Sensors: limits, alerts and old readings

The page of a sensor (`/cmms/sensors/{id}`) shows its latest readings as a line and a table, its alerts, and its limits:

- **Limits.** Four of them, each of which can be missing: lower alarm, lower warning, upper warning, upper alarm, in this
  order. Whoever has `cmms.asset.manage` sets them; the page says who changed them last, and the audit trail has every
  change. A new sensor has no limits and raises no alerts, and says so in the list. Migration `000232` sets none either:
  the limit of 1000 that all sensors had before is gone.
- **Alerts.** A reading below a lower or above an upper limit raises the alert when it is stored, and new limits do so for
  the latest reading, also if somebody has dealt with an alert since it was measured: that was about other limits. It says
  the value and the limit. A sensor has one open alert; a warning becomes an alarm when it gets worse.
- **Dealing with an alert** closes it, or makes a work order for the asset. While that work order is open, further
  warnings are not raised again, and alarms neither if it was one. Readings that arrive late, from before somebody dealt
  with the last alert, raise nothing; those after it in the same delivery do.
- **Notices.** Those who can deal with an alert (`cmms.work_order.execute`) hear of it within minutes, and again when it
  gets worse; not of one that has a work order already.
- **Old readings.** All readings are kept for ever, unless somebody with `cmms.admin` enters a number of days on
  `/cmms/sensors`. The worker then removes older ones every night at 02:10 in Jakarta (`cmms:old_readings`). The latest
  value stays with the sensor, and alerts stay.
- What a device sends, and the alert that it raises, is not in the audit trail: a sensor would flood it. A reading that a
  signed-in person enters is, with who it was, and so is an alert that it, or a change of the limits, raises.

`POST /cmms/predictive/evaluate` (JSON, `cmms.plan.manage`) compares the latest reading of all sensors in use with their
limits and returns the alerts that it raised, for example after a sensor came back into use.

## Spare parts and the stock

A spare part can be linked to a product and a warehouse, both of the company (or a product that all companies share).

- **With both**, the part comes from the stock. Issuing it to a work order takes the quantity out of that warehouse, in
  the unit of the product, at the average cost of the stock; the cost that somebody types does not count. The journal
  debits the account that is chosen for spare parts of maintenance and credits the stock (`inventory.maintenance.expense`
  and `inventory.adjustment.inventory` in the [account mapping](../reference/account-mapping.md)). Without the first
  account, with too little stock, in a closed period or under a quality hold nothing is issued, and the page says why.
- **What comes back** is entered on the page of the work order, as a whole or in parts, until the order is closed, so
  also after the work is done or was cancelled. It goes back to the warehouse that it left, at the cost at which it
  left, also if the part is linked to something else by then. Parts that come back one by one add up to the amount that
  left, to the cent.
- **Without a link**, or with one half of it, the typed cost stays and no stock moves.
- What was issued before migration `000230` moved no stock. When some of that comes back, none moves either.
- `v0.10-core` was certified with links that move nothing, and keeps it so: there, issuing sets the date only, nothing
  comes back, and records are not changed on pages (`cmms.Service.MoveStock` is not called).

Issuing and taking back need `cmms.work_order.execute`. The movements are called `CMMS-PART-<n>`, and
`CMMS-PART-<n>-BACK-<q>` for what comes back. Undoing migration `000230` forgets from which stock an issued part came; its
down file says what to do before.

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
- Work-order, asset, PM-schedule, meter-reading and spare-part writes, sensors and
  their limits, readings that people enter, predictive models and what people do
  about alerts are recorded in `audit_logs` with the acting user.

## Integrations

- **QMS:** a `qms.calibration.required` outbox event creates a high-priority
  calibration work order for the asset, when the asset belongs to the event's company.
- **Fixed assets:** none. CMMS does not handle `fixed_assets.asset.disposed`; the
  outbox dispatcher acknowledges those events as unhandled.
- **Inventory and accounting:** a spare part that is linked to a product and a
  warehouse leaves the stock when it is issued, with its journal. No purchase
  request is made.

## Notices

Whoever is given a work order hears of it within minutes. If nobody has it, as when a schedule or an alert made it, those with
`cmms.work_order.close` do. Every morning people hear of work orders, regular maintenance and warranties that are due or late,
of schedules that did not become a work order, and of spare parts that run low. See [Notifications](notifications.md).
Somebody is given a work order only when it is made; it cannot be given to another person afterwards.

## Gaps

Prediction of failures, live updates of the pages, a page for API
keys, the cost of work and of outside services, and an app for technicians that works offline do not exist.
