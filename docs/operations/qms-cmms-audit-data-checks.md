# QMS and CMMS Audit Data Checks

Read-only queries that find rows written before the quality and maintenance
audit fixes (`.plans/quality-maintenance-audit-fixes.md`) which the fixed code
and schema would now refuse. They report only: fix or delete the rows by hand
after the owning team has decided what each one should point at. Run them in
a read-only session (`SET default_transaction_read_only = on;`).

## Cross-company CMMS references

Before S3, creating a work order, asset, location or PM schedule accepted any
asset, location, parent or task-template id, including one of another
company. The service now resolves each reference within the creating company
(`ErrAssetNotFound`, `ErrLocationNotFound`, `ErrTaskTemplateNotFound`), and
migration 000138 adds composite `(company_id, ...)` foreign keys so the
database refuses them too.

Migration 000138 counts these rows before it changes anything. When any
exist it stops with
`cmms: N cross-company references, see docs/operations/qms-cmms-audit-data-checks.md`
and applies nothing. Run the queries below, correct every row they return,
then run the migration again. An empty result from all nine means the
migration will apply.

When the pre-check fails, golang-migrate marks version 138 dirty. The file
runs as a single transaction, so the schema itself stays at 137. Run
`migrate -path migrations -database "$PG_DSN" force 137` to clear the dirty
flag, correct the rows, then run `migrate ... up` again.

Work orders whose asset belongs to another company:

```sql
SELECT wo.id, wo.company_id, a.company_id AS asset_company
FROM work_orders wo JOIN assets a ON a.id = wo.asset_id
WHERE a.company_id <> wo.company_id;
```

Work orders whose location belongs to another company:

```sql
SELECT wo.id, wo.company_id, l.company_id AS location_company
FROM work_orders wo JOIN locations l ON l.id = wo.location_id
WHERE l.company_id <> wo.company_id;
```

Assets whose location belongs to another company:

```sql
SELECT a.id, a.company_id, l.company_id AS location_company
FROM assets a JOIN locations l ON l.id = a.location_id
WHERE l.company_id <> a.company_id;
```

Assets whose parent asset belongs to another company:

```sql
SELECT a.id, a.company_id, p.company_id AS parent_company
FROM assets a JOIN assets p ON p.id = a.parent_id
WHERE p.company_id <> a.company_id;
```

Locations whose parent location belongs to another company:

```sql
SELECT l.id, l.company_id, p.company_id AS parent_company
FROM locations l JOIN locations p ON p.id = l.parent_id
WHERE p.company_id <> l.company_id;
```

PM schedules whose asset belongs to another company:

```sql
SELECT s.id, s.company_id, a.company_id AS asset_company
FROM pm_schedules s JOIN assets a ON a.id = s.asset_id
WHERE a.company_id <> s.company_id;
```

PM schedules whose task template belongs to another company:

```sql
SELECT s.id, s.company_id, t.company_id AS template_company
FROM pm_schedules s JOIN task_templates t ON t.id = s.task_template_id
WHERE t.company_id <> s.company_id;
```

IoT sensors whose asset belongs to another company:

```sql
SELECT s.id, s.company_id, a.company_id AS asset_company
FROM cmms_iot_sensors s JOIN assets a ON a.id = s.asset_id
WHERE a.company_id <> s.company_id;
```

Predictive alerts whose asset belongs to another company:

```sql
SELECT pa.id, pa.company_id, a.company_id AS asset_company
FROM cmms_predictive_alerts pa JOIN assets a ON a.id = pa.asset_id
WHERE a.company_id <> pa.company_id;
```

### Tables without a company column

`meter_readings`, `work_order_tasks`, `work_order_spare_parts` and
`cmms_iot_readings` have no `company_id`. Every query scopes them through
their parent (`assets`, `work_orders`, `cmms_iot_sensors`) by the parent's
company, so they carry no composite foreign key of their own and need no
check here.

Work-order requesters and assignees are users, which are not company-scoped,
so they are not checked either.

## Meter-based PM schedules without a due meter

Before S5, creating a `METER_BASED` PM schedule left `next_due_meter` NULL,
so the schedule was never due. `CreatePMSchedule` now requires a meter
reading type for meter schedules and seeds `next_due_meter` as the latest
reading of that type plus the frequency (the frequency alone when the asset
has no reading). Migration 000139 backfills existing active schedules with
the same rule, so no operator step is needed for them.

Schedules the backfill cannot seed because they have no meter reading type
(choose the type, then set `meter_reading_type` and `next_due_meter`):

```sql
SELECT s.id, s.company_id, s.asset_id, s.name, s.frequency_value
FROM pm_schedules s
WHERE s.frequency_type = 'METER_BASED'
  AND s.next_due_meter IS NULL
  AND s.active
  AND s.meter_reading_type IS NULL;
```

## Duplicate open predictive alerts

Before S6, `EvaluatePredictiveAlerts` and `EvaluatePredictiveAlertsBatch`
checked for an open alert and then inserted, so two concurrent evaluations
could open two alerts for the same sensor and model. Migration 000140
resolves the duplicates (keeping the oldest open alert of each group, and
logging the count with `RAISE NOTICE`) and adds the partial unique index
`uq_cmms_predictive_alert_open` on
`(company_id, asset_id, sensor_id, model_id) WHERE resolved_at IS NULL`.
The insert now uses `ON CONFLICT DO NOTHING`, so no operator step is needed.

Groups with more than one open alert (empty once 000140 has applied):

```sql
SELECT a.company_id, a.asset_id, a.sensor_id, a.model_id,
       COUNT(*) AS open_alerts, MIN(a.id) AS kept_id
FROM cmms_predictive_alerts a
WHERE a.resolved_at IS NULL
  AND a.sensor_id IS NOT NULL AND a.model_id IS NOT NULL
GROUP BY a.company_id, a.asset_id, a.sensor_id, a.model_id
HAVING COUNT(*) > 1;
```

## SPC, ATE and LIMS rows with an unknown company

Before S12, `qms_spc_charts`, `qms_ate_integrations` and `qms_lab_samples`
stored a `company_id` without a foreign key, and `qms_ate_test_results` had
no company at all. Migration 000141 adds `company_id` to ATE test results
(backfilled from the equipment, then `NOT NULL`) and foreign keys to
`companies(id)` on all four tables.

Migration 000141 counts parent rows whose company does not exist before it
changes anything. When any exist it stops with
`qms: N rows name an unknown company, see docs/operations/qms-cmms-audit-data-checks.md`
and applies nothing. It also stops if an ATE test result still has no
company after the backfill, which the `NOT NULL` equipment foreign key from
000091 rules out. The file runs as a single transaction, so on
failure run `migrate -path migrations -database "$PG_DSN" force 140`,
correct or delete the rows, then run `migrate ... up` again. An empty result
from all four queries means the migration will apply.

SPC charts, ATE equipment and lab samples whose company does not exist:

```sql
SELECT 'qms_spc_charts' AS tbl, x.id, x.company_id
FROM qms_spc_charts x
WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = x.company_id)
UNION ALL
SELECT 'qms_ate_integrations', x.id, x.company_id
FROM qms_ate_integrations x
WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = x.company_id)
UNION ALL
SELECT 'qms_lab_samples', x.id, x.company_id
FROM qms_lab_samples x
WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = x.company_id);
```

ATE test results the backfill could not give a company (expected empty):

```sql
SELECT r.id, r.equipment_id
FROM qms_ate_test_results r
LEFT JOIN qms_ate_integrations i ON i.id = r.equipment_id
WHERE i.id IS NULL;
```

Deleting an SPC chart, ATE equipment or lab sample cascades to its samples,
results or tests (000090, 000091).
