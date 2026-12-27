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
`uq_cmms_predictive_alert_open` (replaced by `uq_cmms_sensor_alert_open` in `000232`: one for each sensor) on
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

## NCRs and CAPAs that the separation-of-duties rules leave stuck

Since S13 an NCR takes exactly one disposition, which moves it to
`DISPOSITIONED`, and the approver must be neither the NCR's detector
(`detected_by`) nor its creator (`created_by`). A CAPA reaches `EFFECTIVE`
only through the verify action (`qms.capa.verify`), which its owner
(`owner_id`) cannot use. A company whose only `qms.ncr.manage` holder is the
detector, or whose only `qms.capa.verify` holder is the owner, cannot move
those records on. Grant the permission to a second user of the company (a
global `user_roles` role, with an active `rbac_user_role_assignments` row for
the company). Nothing here blocks a migration; see
[QMS separation of duties](../guides/qms.md#separation-of-duties).

Open NCRs with no `qms.ncr.manage` holder in the company other than the
detector and the creator:

```sql
WITH holders AS (
  SELECT DISTINCT a.company_id, ur.user_id
  FROM rbac_user_role_assignments a
  JOIN user_roles ur ON ur.user_id = a.user_id
  JOIN role_permissions rp ON rp.role_id = ur.role_id
  JOIN permissions p ON p.id = rp.permission_id
  WHERE p.name = 'qms.ncr.manage'
    AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())
)
SELECT n.id, n.company_id, n.number, n.status, n.detected_by, n.created_by
FROM ncrs n
WHERE n.status IN ('OPEN', 'UNDER_REVIEW')
  AND NOT EXISTS (
    SELECT 1 FROM holders h
    WHERE h.company_id = n.company_id
      AND h.user_id NOT IN (n.detected_by, n.created_by));
```

Unverified CAPAs with no `qms.capa.verify` holder in the company other than
the owner:

```sql
WITH holders AS (
  SELECT DISTINCT a.company_id, ur.user_id
  FROM rbac_user_role_assignments a
  JOIN user_roles ur ON ur.user_id = a.user_id
  JOIN role_permissions rp ON rp.role_id = ur.role_id
  JOIN permissions p ON p.id = rp.permission_id
  WHERE p.name = 'qms.capa.verify'
    AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())
)
SELECT c.id, c.company_id, c.number, c.status, c.owner_id
FROM capas c
WHERE c.status IN ('OPEN', 'IN_PROGRESS', 'VERIFYING')
  AND NOT EXISTS (
    SELECT 1 FROM holders h
    WHERE h.company_id = c.company_id AND h.user_id <> c.owner_id);
```

Before S13 a disposition did not move the NCR, and repeated dispositions
were accepted. NCRs still `OPEN` or `UNDER_REVIEW` that already have a
disposition would accept another one; NCRs with several dispositions show
only the latest. Decide per NCR whether to set it to `DISPOSITIONED` by hand
or delete the extra rows:

```sql
SELECT n.id, n.company_id, n.number, n.status, COUNT(d.id) AS dispositions
FROM ncrs n
JOIN ncr_dispositions d ON d.ncr_id = n.id
GROUP BY n.id, n.company_id, n.number, n.status
HAVING COUNT(d.id) > 1 OR n.status IN ('OPEN', 'UNDER_REVIEW');
```

## QMS values outside the 000143 constraints

Before S18 the QMS status, severity, source and disposition columns were
free text, `supplier_quality.quality_rating` had no range, an audit could
end before it started, and `supplier_quality.supplier_id` and
`supplier_audits.supplier_id` had no foreign key. Migration 000143 adds a
`CHECK` for each vocabulary (the values in `internal/qms/domain.go`), the
`0..100` rating range, the planned-date order and foreign keys to
`suppliers(id)`.

Migration 000143 counts the rows that would violate each constraint before
it changes anything. When any exist it stops with
`qms: N rows violate the 000143 constraints, see docs/operations/qms-cmms-audit-data-checks.md section "QMS values outside the 000143 constraints"`
and a `DETAIL` such as `ncrs.status=3 supplier_quality.supplier_id=1`; each
name in the detail is a heading below. The file runs as a single
transaction, so on failure run
`migrate -path migrations -database "$PG_DSN" force 142`, correct or delete
the rows, then run `migrate ... up` again. An empty result from every query
below means the migration will apply. `qms_holds` is not covered here
(000144 owns its constraints).

Before the pre-check, 000143 rewrites the legacy values that have one safe
canonical value and logs each count as a `NOTICE` (`qms 000143: ...`):
empty `ncrs.severity` becomes `MAJOR` and empty `ncrs.category` becomes
`MATERIAL` (NCRs raised by `mrp.ncr.requested` stored both as `''`), empty
`ncrs.source_type` and `capas.source_type` become `INTERNAL` (the column
defaults), and `qms_inspections.status` `PENDING`/`RELEASED` copied from
`mrp_inspections` become `PLANNED`/`CLOSED`. The down migration does not
revert these rewrites. A failed pre-check rolls the rewrites back with the
rest of the file, so the queries below still list those rows; they need no
action. Every other row needs a decision, as each remediation note says.

### ncrs.status

```sql
SELECT id, company_id, number, status FROM ncrs
WHERE status NOT IN ('OPEN', 'UNDER_REVIEW', 'DISPOSITIONED', 'CLOSED', 'CANCELLED');
```

Remediation: `NormaliseStatus` mapped unknown input to `OPEN`, so an
unknown value is not something the application wrote. Ask the QA owner for
the real state and set it, or `OPEN` when unsure (the NCR then goes
through review again).

### ncrs.severity

```sql
SELECT id, company_id, number, severity FROM ncrs
WHERE severity NOT IN ('MINOR', 'MAJOR', 'CRITICAL');
```

Remediation: empty values are fixed by 000143 itself (`MAJOR`). Any other
value (for example a lowercase `major`) needs the intended severity:
`UPDATE ncrs SET severity = upper(btrim(severity)) WHERE upper(btrim(severity)) IN ('MINOR', 'MAJOR', 'CRITICAL');`
then set what remains by hand.

### ncrs.source_type

```sql
SELECT id, company_id, number, source_type FROM ncrs
WHERE source_type NOT IN ('INTERNAL', 'SUPPLIER', 'CUSTOMER', 'AUDIT', 'PRODUCTION', 'INSPECTION');
```

Remediation: empty values become `INTERNAL` in 000143. Map anything else
to the closest listed source (an MRP-raised NCR is `INSPECTION`), or
`INTERNAL` when the source is unknown.

### capas.source_type

```sql
SELECT id, company_id, number, source_type FROM capas
WHERE source_type NOT IN ('NCR', 'AUDIT', 'CUSTOMER_COMPLAINT', 'REGULATORY', 'INTERNAL');
```

Remediation: empty values become `INTERNAL` in 000143. Map anything else
to the closest listed source; a CAPA raised from an NCR is `NCR`.

### capas.status

```sql
SELECT id, company_id, number, status FROM capas
WHERE status NOT IN ('OPEN', 'IN_PROGRESS', 'VERIFYING', 'EFFECTIVE', 'CLOSED');
```

Remediation: set the CAPA's real state, or `OPEN` when unsure.

### audits.status

```sql
SELECT id, company_id, number, status FROM audits
WHERE status NOT IN ('PLANNED', 'IN_PROGRESS', 'COMPLETED', 'REPORTED', 'CLOSED');
```

Remediation: set the audit's real state, or `PLANNED` when unsure.

### audits.planned_dates

```sql
SELECT id, company_id, number, planned_start, planned_end FROM audits
WHERE planned_end < planned_start;
```

Remediation: swap or correct the dates with the audit owner; clearing
`planned_end` (NULL) also satisfies the constraint.

### supplier_quality.status

```sql
SELECT id, company_id, supplier_id, status FROM supplier_quality
WHERE status NOT IN ('APPROVED', 'CONDITIONAL', 'REJECTED', 'ON_HOLD');
```

Remediation: no safe default exists. `NormaliseStatus` turned an empty or
unknown form value into `OPEN`, and the column default `APPROVED` would
silently approve a supplier. Ask purchasing or QA for the real status; use
`ON_HOLD` while it is unknown, because that blocks rather than approves.

### supplier_quality.quality_rating

`NaN` sorts above every number in PostgreSQL, so it is reported here too.

```sql
SELECT id, company_id, supplier_id, quality_rating FROM supplier_quality
WHERE NOT (quality_rating BETWEEN 0 AND 100);
```

### supplier_quality.supplier_id

```sql
SELECT x.id, x.company_id, x.supplier_id FROM supplier_quality x
WHERE NOT EXISTS (SELECT 1 FROM suppliers s WHERE s.id = x.supplier_id);
```

### supplier_audits.supplier_id

Until migration 000258, which moves these audits to `audits`.

```sql
SELECT x.id, x.company_id, x.supplier_id FROM supplier_audits x
WHERE NOT EXISTS (SELECT 1 FROM suppliers s WHERE s.id = x.supplier_id);
```

### ncr_dispositions.disposition_type

```sql
SELECT id, ncr_id, disposition_type FROM ncr_dispositions
WHERE disposition_type NOT IN ('REWORK', 'REPAIR', 'USE_AS_IS', 'SCRAP', 'RETURN_TO_SUPPLIER');
```

Remediation: the disposition was free text (non-empty, uppercased), so a
value outside the list needs a person to read `description` and pick the
matching type. Uppercase and trim first, since that fixes most rows:
`UPDATE ncr_dispositions SET disposition_type = upper(btrim(disposition_type)) WHERE upper(btrim(disposition_type)) IN ('REWORK', 'REPAIR', 'USE_AS_IS', 'SCRAP', 'RETURN_TO_SUPPLIER');`

### qms_inspections.status

```sql
SELECT id, company_id, name, status FROM qms_inspections
WHERE status NOT IN ('PLANNED', 'IN_PROGRESS', 'PASSED', 'FAILED', 'HOLD', 'CLOSED');
```

Remediation: `PENDING` and `RELEASED` (the MRP vocabulary) become
`PLANNED` and `CLOSED` in 000143. Set any other value to the inspection's
real state, or `PLANNED` when unsure.

### customer_complaints.status

```sql
SELECT id, company_id, complaint_number, status FROM customer_complaints
WHERE status NOT IN ('RECEIVED', 'TRIAGED', 'INVESTIGATING', 'RESPONDED', 'CLOSED');
```

Remediation: set the complaint's real state, or `RECEIVED` when unsure.

## QMS holds outside the 000144 constraints

Migration 000144 makes `qms_holds` the single hold table. It adds nullable
`product_id`, `warehouse_id` and `lot_id` foreign keys, a
`CHECK (status IN ('ACTIVE', 'RELEASED'))`, a
`CHECK (reference_module <> 'PRODUCT' OR product_id IS NOT NULL)` and two
partial indexes on the `ACTIVE` holds. It also changes data, and the down
migration does not revert these changes:

- `status = 'OPEN'` becomes `ACTIVE` (the old MRP cutover script copied
  `OPEN` from `mrp_quality_holds`);
- `reference_module = 'MRP'` becomes `WORK_ORDER` (the MRP outbox handler
  wrote `MRP` with the work order id);
- `PRODUCT` holds get `product_id = reference_id` when the product is
  visible to the hold's company (`products.company_id` is NULL or equal).

Each change is logged with a `RAISE NOTICE` count. To see what will change
before migrating:

```sql
SELECT id, company_id, reference_module, reference_id, status FROM qms_holds
WHERE status = 'OPEN' OR reference_module = 'MRP';
```

Before changing anything the migration counts the rows that the data fixes
cannot repair. When any exist it stops with
`qms: N rows violate the 000144 constraints, see docs/operations/qms-cmms-audit-data-checks.md section "QMS holds outside the 000144 constraints"`
and a `DETAIL` such as `qms_holds.status=1 qms_holds.product_reference=2`;
each name in the detail is a heading below. The file runs as a single
transaction, so on failure run
`migrate -path migrations -database "$PG_DSN" force 143`, correct or delete
the rows, then run `migrate ... up` again.

There is no `CHECK` on `reference_module`. Go normalises it
(`qms.NormaliseHoldModule`, applied by `CreateQualityHold`) to `WORK_ORDER`,
`GRN`, `PRODUCT` or `INSPECTION`; the last query below reports other
values, which the hold checker will not match.

### qms_holds.status

Statuses other than `OPEN` (fixed by the migration), `ACTIVE` and
`RELEASED`:

```sql
SELECT id, company_id, reference_module, reference_id, status FROM qms_holds
WHERE status NOT IN ('OPEN', 'ACTIVE', 'RELEASED');
```

### qms_holds.product_reference

`PRODUCT` holds whose `reference_id` is not a product visible to the hold's
company. The backfill would leave their `product_id` NULL and the new
`CHECK` would reject them, so the pre-check stops first. Point the hold at
the right product or release and delete it:

```sql
SELECT h.id, h.company_id, h.reference_id, h.status, p.company_id AS product_company
FROM qms_holds h
LEFT JOIN products p ON p.id = h.reference_id
WHERE h.reference_module = 'PRODUCT'
  AND (p.id IS NULL OR (p.company_id IS NOT NULL AND p.company_id <> h.company_id));
```

### Unknown hold modules

Not checked by the migration; run after it (or before, counting `MRP` as
`WORK_ORDER`):

```sql
SELECT reference_module, status, COUNT(*) FROM qms_holds
WHERE reference_module NOT IN ('WORK_ORDER', 'GRN', 'PRODUCT', 'INSPECTION')
GROUP BY reference_module, status;
```

## CAPAs whose NCR source does not resolve (000145)

Migration 000145 adds `capas.ncr_id` with the composite foreign key
`fk_capas_company_ncr` (`(company_id, ncr_id)` references
`ncrs (company_id, id)`, backed by the new `uq_ncrs_company_id`). It
backfills `ncr_id = source_id` for CAPAs with `source_type = 'NCR'` when that
NCR belongs to the CAPA's company, and logs the count with a `RAISE NOTICE`.
It never fails on the rows it cannot link: a CAPA whose `source_id` points at
another company's NCR, or at no NCR at all, keeps `ncr_id` NULL. Run this
after migrating (before migrating it lists the same rows) to find them, then
point `source_id` at the right NCR of the same company and set `ncr_id`, or
change `source_type`:

```sql
SELECT c.id, c.company_id, c.number, c.source_id, c.status,
       n.company_id AS ncr_company,
       CASE WHEN n.id IS NULL THEN 'missing NCR' ELSE 'other company NCR' END AS problem
FROM capas c
LEFT JOIN ncrs n ON n.id = c.source_id
WHERE c.source_type = 'NCR'
  AND (c.source_id IS NULL OR n.id IS NULL OR n.company_id <> c.company_id)
ORDER BY c.company_id, c.id;
```
