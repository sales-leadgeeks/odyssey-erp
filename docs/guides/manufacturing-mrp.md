# Manufacturing / MRP

## Current status

**Foundation implemented; integration and production certification remain partial.**
Routes are mounted under `/mrp`; local acceptance evidence is linked from
[`horizon-mvp.md`](horizon-mvp.md). Use the [feature matrix](../reference/feature-matrix.md)
for the release status of each capability.

Mandatory decision enforcement and staging certification are specified in the
[`Manufacturing Governance Execution Plan`](manufacturing-governance-plan.md).

## Supported scope

- Company-scoped, effective-dated BOM revisions with `DRAFT`, `APPROVED`, and `SUPERSEDED` states. Approved revisions and lines are immutable; approval records an approver, time, and change reason.
- New BOM revisions copy the source component lines. Work orders and MRP firming require an approved effective revision.
- Work centers and ordered routing operations; release snapshots routing steps onto the work order and marks the first operation ready.
- Operation reporting captures setup/run time, good and scrap quantities, operator, and operation state (`PENDING`, `READY`, `IN_PROGRESS`, `COMPLETED`, `BLOCKED`).
- WIP mappings pair a source warehouse with a WIP warehouse, with optional work-center-specific overrides and one default mapping per source warehouse.
- Idempotent material issue and return move BOM components between raw stock and WIP. Finished-goods receipt consumes issued WIP material only, records component-level receipt cost, and receipts FG at the reconciled WIP cost.
- Warehouse-scoped work orders, including approved-effective BOM validation at creation and release.
- Per-product, per-warehouse planning policies (BUY/MAKE, lead time, safety stock, and lot sizing).
- Planning runs that net confirmed sales-order demand, on-hand stock, and approved purchase-order supply.
- Multi-level BOM explosion for MAKE policies, including scrap, lead-time offsets, and cycle detection.
- Firming a recommendation into one draft work order or one draft purchase request; retries return the original linked document.
- Work-center shifts plus holiday, maintenance, and capacity-override calendars. The finite-capacity scheduler honours routing-operation dependencies, preserves manual schedules, and records late or missing-capacity exceptions.
- Persistent MRP exceptions with deduplicated open fingerprints, severity, linked records, structured planner explanations, ownership, comments, resolution history, and firm/dismiss/reschedule actions.
- Inspection plans and results, quality holds/releases, NCRs, CAPAs, and subcontract-operation send/receive records. Open holds prevent operation completion and finished-goods receipt.
- Lot/serial references on material issue and finished-goods receipt, with component-to-finished-good genealogy exposed through the MRP API.
- Live manufacturing analytics for operation yield/scrap/time variance, WIP value/aging inputs, schedule adherence, and work-center utilization, including CSV export.
- Controlled-record signatures lock the live MRP row, persist a canonical JSONB snapshot with a server-derived version and SHA-256 hash, require an active policy and a signer who holds one of the policy's approver roles, verify the signer's password or TOTP code, and append an immutable signature and audit event. Separation-of-duties rules, evidence policies and one-time signature challenges are not implemented.
- Dispatcher APIs and screens for BOM revisions, WIP-location administration, work-order execution, scheduling, exceptions, quality, and manufacturing analytics.
- Explicit fulfillment warehouse on every newly created or updated sales-order line. Delivery orders may use only lines assigned to their header warehouse.

## Not currently documented as supported

- Automatic enforcement of every controlled-record policy at each quality disposition, schedule override, subcontract receipt, and work-order-close decision point.
- Regulator-specific electronic-signature validation and external identity-provider reauthentication.
- Automated retention/export jobs and a full compliance-reporting suite.
- Advanced quality workflows such as statistical process control, calibration, and supplier-quality scorecards.
- Multi-step governance decision gates, evidence policies and one-time signature challenges.

## Operating constraints

- Historical sales-order lines whose warehouse cannot be inferred remain unassigned; they are excluded from MRP demand and cannot be placed on a new delivery order until assigned.
- An approved purchase order contributes supply only when it has an explicit expected receiving warehouse and unreceived quantity.
- A BUY recommendation retains its target warehouse on the MRP recommendation and in the generated PR note; the purchase-order conversion must select that same receiving warehouse.
- A WIP issue or return is limited to a BOM component of its work order. A completion fails atomically if its issued-minus-returned WIP quantity cannot cover the receipt.
- Scheduling is a planning aid: dispatchers may manually reschedule or split an operation, and the next scheduler run preserves manual schedules.
- Quality holds block operation completion and finished-goods receipt until an authorized release. Material issue and receipt references are retained for genealogy.
- Compliance policies remain deployment configuration: organizations must define approver roles, retention periods, and required evidence before relying on the controls for regulated certification. Snapshot retention/export jobs and a full compliance-reporting suite remain planned.

## Governance pages

Server-rendered pages over the controlled-record tables (`mrp_controlled_record_policies`, `mrp_electronic_signatures`, `mrp_audit_events`). Handlers live in `internal/mrp/handler.go`; reads go through `internal/mrp/compliance_queries.go` and signing through `ComplianceService.Sign` in `internal/mrp/compliance.go`.

| URL | Purpose | Permission |
| --- | --- | --- |
| `GET /mrp/decisions/audit` | Audit log with record type, event type and record id filters | `mrp.view` or `mrp.manage` |
| `GET /mrp/gates/{type}/status?record_id=<id>` | Policy, current record version and signatures for one record | `mrp.view` or `mrp.manage` |
| `GET /mrp/decisions/form` | Decision (signature) form | `mrp.quality.approve` |
| `POST /mrp/decisions` | Submits the signature, then redirects to the gate page | `mrp.quality.approve` |
| `GET /mrp/compliance/audit-export.csv` | CSV export of the audit log | `mrp.manage` |

- The sidebar "Governance" entry opens the audit log. The "Decision" tab and the "Submit decision" links appear only for users who hold `mrp.quality.approve`.
- `POST /mrp/decisions` is limited to 5 attempts per user per minute (429 after that). It asks for the signer's password or TOTP code again and never echoes it back on an error.
- The route permission only opens the form. Which user may sign a record type comes from `mrp_controlled_record_policies.approver_roles`, which holds **role names** (for example `admin`). The column default `mrp.manager` is a permission key, not a role name, so a policy created without explicit roles cannot be signed; always set `approver_roles`.
- Policy rows must use the canonical record type names `BOM`, `WORK_ORDER`, `OPERATION`, `ROUTING`, `INSPECTION`, `QUALITY_HOLD`, `NCR` and `CAPA`. The gate page normalizes the URL type to these names before looking up the policy.
- For `QUALITY_HOLD` the record id is the `qms_holds` id of a work-order hold. Releasing the hold changes its version, so a signature taken while the hold was active shows as stale afterwards.
- The dev, realistic and staging seeders install default policies for every canonical record type (`make seed` grants `mrp.quality.approve` to `admin` and `manager`; the realistic seeder grants it to `admin` and `qa_manager`; the staging seeder grants no MRP permission).
- There is no admin page for `mrp_controlled_record_policies`. On other databases, create policies with SQL, for example:

  ```sql
  INSERT INTO mrp_controlled_record_policies
    (company_id, record_type, requires_signature, retention_days, active, approver_roles, reauthentication_required)
  SELECT c.id, t.record_type, true, 2555, true, ARRAY['admin'], true
  FROM companies c
  CROSS JOIN unnest(ARRAY['BOM','WORK_ORDER','OPERATION','ROUTING','INSPECTION','QUALITY_HOLD','NCR','CAPA']) AS t(record_type)
  WHERE c.code = 'ODY-01'
    AND NOT EXISTS (
      SELECT 1 FROM mrp_controlled_record_policies p
      WHERE p.company_id = c.id AND LOWER(TRIM(p.record_type)) = LOWER(TRIM(t.record_type)))
  ON CONFLICT (company_id, record_type) DO NOTHING;
  ```

- There is also no page that grants a permission to a role (the Permissions and Roles pages list permissions and create roles only). On an existing database, including a migrations-only staging database where the seeder-created `admin` role holds no `mrp.*` permission, enable signers with SQL, adjusting the role name:

  ```sql
  INSERT INTO role_permissions (role_id, permission_id)
  SELECT r.id, p.id
  FROM roles r
  JOIN permissions p ON p.name IN ('mrp.view', 'mrp.quality.approve')
  WHERE LOWER(TRIM(r.name)) = 'admin'
  ON CONFLICT DO NOTHING;
  ```

  Add `'mrp.manage'` to the list only if that role should also operate MRP and download the CSV export. The role must also appear in the policy's `approver_roles`.
- The JSON endpoint `POST /mrp/compliance/signatures` still exists under `mrp.manage`, without the `mrp.quality.approve` check or the rate limit. Separation of duties between operating MRP and signing therefore rests on the policy's `approver_roles`.
