# Quality Management System (QMS)

## Current status

**Partial implementation, hardened in v0.11: tenancy, state machines, audit
trail, numbering.** The core logic resides in `internal/qms/`. QMS is served
only by the `full` release profile; the bounded profiles (`v0.10-core`,
`v0.11-finance`) do not mount `/qms`.

- **Tenancy:** every by-id read and write is scoped by the session company,
  including SPC samples, ATE results and lab tests (migration `000141` adds
  the company to ATE results and company foreign keys for SPC, ATE and LIMS).
- **State machines:** NCR and CAPA status changes follow fixed transition
  tables (see below); the database refuses unknown statuses, severities,
  source types and disposition types (`000143`).
- **Audit trail:** every QMS create, status change, disposition,
  verification and hold release writes an `audit_logs` row with the acting
  user.
- **Numbering:** NCR, CAPA, audit and complaint numbers come from
  `document_sequences` per company and year, so concurrent creates never
  collide.

## Supported scope

- **Non-Conformance Reports (NCR):** Tracking and disposition of non-conformances with severity, category, and source tracking.
- **Corrective and Preventive Actions (CAPA):** Lifecycle management for CAPAs including root cause analysis methods (5 Whys, Fishbone, etc.), team assignments, and effectiveness verification.
- **Audits & Findings:** Planning and execution of internal, supplier, and regulatory audits against specific standards (ISO9001, AS9100, etc.). Includes finding tracking and risk assessments.
- **Supplier Quality:** Supplier approval status, quality ratings, risk levels, and specific supplier audit tracking.
- **Quality Objectives:** Definition and tracking of KPIs (e.g., DPPM, First Pass Yield, On-Time Delivery) with measurement logging.
- **Inspections:** Execution of inspection plans recording expected vs. actual values for product characteristics.
- **Customer Complaints:** Logging, triage, and response tracking for customer issues.
- **Quality Holds:** recorded and released via MRP events
  (`mrp.quality_hold.requested`, `mrp.quality_hold.release_requested`);
  `PRODUCT` holds are enforced on outbound stock moves (see
  [Quality hold enforcement](#quality-hold-enforcement)).
- **Statistical Process Control (SPC):** JSON endpoints `POST /qms/spc/charts`
  (control chart with limits; `qms.specification.manage` or `qms.admin`) and
  `POST /qms/spc/data` (a sample on a chart of the session company, flagged
  when outside the limits; `qms.inspection.execute` or `qms.admin`). Both
  also require `qms.inspection.view` or `qms.admin`.
- **Automated test equipment (ATE):** `POST /qms/ate/results` records a
  result for equipment of the session company (`qms.inspection.execute` or
  `qms.admin`).
- **Laboratory information (LIMS):** `POST /qms/lims/samples` logs a sample
  and `POST /qms/lims/results` records a test against a sample of the
  session company, moving it from `LOGGED` to `IN_TESTING`
  (`qms.inspection.execute` or `qms.admin`).

NCRs raised by the `mrp.ncr.requested` event carry no severity or category;
they are created with severity `MAJOR` and category `MATERIAL`.

## NCR and CAPA workflow

The status actions follow fixed transition tables (`internal/qms/domain.go`,
`NextNCRStatus` and `NextCAPAStatus`); any other change is refused with a
flash message, and setting the current status again changes nothing. Each
change is a compare-and-set on the status that was read, so of two
concurrent changes one wins and the other is told the record changed.

- **NCR:** `OPEN` → `UNDER_REVIEW` or `CANCELLED`; `UNDER_REVIEW` → `OPEN` or
  `CANCELLED`; `DISPOSITIONED` → `CLOSED` (which sets the actual closure
  date). `CLOSED` and `CANCELLED` are final. `DISPOSITIONED` is reached only
  by recording the disposition: an `OPEN` or `UNDER_REVIEW` NCR takes exactly
  one (`REWORK`, `REPAIR`, `USE_AS_IS`, `SCRAP` or `RETURN_TO_SUPPLIER`),
  approved by the acting user with `qms.ncr.manage`.
- **CAPA:** `OPEN` → `IN_PROGRESS` → `VERIFYING`; `VERIFYING` → `IN_PROGRESS`
  (rework) or `EFFECTIVE`; `EFFECTIVE` → `CLOSED` (which sets the completion
  date). `EFFECTIVE` is reached only through **Verify as Effective**
  (`POST /qms/capas/{id}/verify`, permission `qms.capa.verify`), which records
  the verification result and the effectiveness date. `qms.capa.manage`
  alone cannot mark a CAPA effective.

## Quality hold enforcement

`qms_holds` is the single hold table. Under `RELEASE_PROFILE=full` (the
default when the variable is unset) the QMS service is wired as the inventory
hold checker (`cmd/odyssey/wiring.go`, `wireQualityHolds`); the bounded
profiles (`v0.10-core`, `v0.11-finance`) do not serve QMS and wire no checker,
so their stock behaviour is unchanged.

Every outbound adjustment (quantity below zero) asks for an `ACTIVE` hold
with `product_id` = the moved product in the company of the source warehouse
(`warehouses.branch_id` → `branches.company_id`). A hold without a warehouse
blocks every warehouse of its company; a hold with `warehouse_id` blocks that
warehouse only. A blocked move writes nothing and reports
`Quality hold #<id>: <reason>`. The check applies whether or not the move
posts to the general ledger.

Gated:

- inventory adjustment documents (`POST /inventory/adjustments/{id}/post`:
  flash message, the document stays `DRAFT`);
- delivery order confirmation (flash message, status unchanged);
- WMS ship (`POST /wms/pick-tasks/{id}/ship`: `409` JSON with `hold_id` and
  `reason`);
- POS sale (`POST /pos/tickets/{id}/payments`: `409` JSON before the payment
  is recorded, so no payment row is written);
- MRP completion consuming a held component from WIP (the whole completion
  rolls back);
- procurement goods return confirmation and distribution load delivery
  (the error reaches the caller through the existing error mapping).

POS, procurement returns and distribution post one movement per line in
separate transactions, so they check every line before the first one moves:
a held line 2 leaves line 1 unmoved.

Not gated:

- stock takes (a count records what is physically there);
- transfers, including the MRP material issue to WIP;
- inbound movements and refunds;
- GRN putaway and lot-level enforcement (deferred).

A product hold stops shipping that product company-wide until it is
released; check the hold before raising it.

## Separation of duties

- The user who detected or created an NCR cannot approve its disposition.
- The owner of a CAPA cannot verify it.

A company with a single QMS user therefore cannot disposition its own NCRs
or verify its own CAPAs: give `qms.ncr.manage` and `qms.capa.verify` to at
least two users of each company that uses QMS. The rules apply to every
NCR, including ones raised automatically: whoever is recorded as detector
cannot approve the disposition. The
[audit data checks](../operations/qms-cmms-audit-data-checks.md#ncrs-and-capas-that-the-separation-of-duties-rules-leave-stuck)
list the NCRs and CAPAs that no other user of the company can move on.

## Gaps

- Work-order holds do not yet gate MRP completion or operation reports, and
  there are no QMS pages to list or release holds; NCR to CAPA linkage and
  inspection results driving holds are planned (Batch C).
- SPC, ATE and LIMS have JSON write endpoints only; there are no list or
  chart pages for them yet.
- Calibration management beyond raising a CMMS calibration work order from
  an audit finding, and automated regulatory reporting, are not supported.
