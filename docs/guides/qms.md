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
- **Holds, inspections and CAPA links (Batch C):** quality holds in
  `qms_holds` are enforced on outbound stock movements and on MRP completion
  and operation reports, and are listed and released at `/qms/holds`;
  inspection results post `PASSED`, or `HOLD` plus a hold and an NCR; a CAPA
  links to its NCR and an NCR with open CAPAs cannot be closed.

## Supported scope

- **Non-Conformance Reports (NCR):** Tracking and disposition of non-conformances with severity, category, and source tracking.
- **Corrective and Preventive Actions (CAPA):** Lifecycle management for CAPAs including root cause analysis methods (5 Whys, Fishbone, etc.), team assignments, and effectiveness verification.
- **Audits & Findings:** An audit goes from `PLANNED` through `IN_PROGRESS`, `COMPLETED` and `REPORTED` to `CLOSED`, which takes that all its findings are closed. Planning and execution of internal, supplier, and regulatory audits against specific standards (ISO9001, AS9100, etc.). Includes finding tracking and risk assessments.
- **Supplier Quality:** Supplier approval status, quality ratings, risk levels, and specific supplier audit tracking.
- **Quality Objectives:** Definition and tracking of KPIs (e.g., DPPM, First Pass Yield, On-Time Delivery) with measurement logging.
- **Inspections:** Execution of inspection plans recording expected vs. actual values for product characteristics. Results are posted at `POST /qms/inspections/{id}/results` (`qms.inspection.execute` or `qms.admin`); see [Inspection results](#inspection-results).
- **Customer Complaints:** `/qms/complaints` records a complaint and moves it from `RECEIVED` through
  `TRIAGED`, `INVESTIGATING` and `RESPONDED` to `CLOSED` (`qms.complaint.manage`). Responding takes what the
  customer was told. An open complaint can lead to one nonconformity report and one corrective action.
- **Quality Holds:** raised by failed inspections and by MRP events
  (`mrp.quality_hold.requested`, `mrp.quality_hold.release_requested`),
  enforced on outbound stock movements and MRP completion/operation reports
  via `qms_holds`, listed at `GET /qms/holds/` (`qms.hold.view`, filters
  `module` and `reference_id`) and released at
  `POST /qms/holds/{id}/release` (`qms.hold.manage`); see
  [Quality hold enforcement](#quality-hold-enforcement).
- **Measurements:** `/qms/measurements` draws the control charts with their last 30 values, and keeps test
  equipment and laboratory samples. Programs use the endpoints below.
- **Statistical Process Control (SPC):** JSON endpoints `POST /qms/spc/charts`
  (control chart with limits; `qms.specification.manage` or `qms.admin`) and
  `POST /qms/spc/data` (a sample on a chart of the session company, flagged
  when outside the limits; `qms.inspection.execute` or `qms.admin`). Both
  also require `qms.inspection.view` or `qms.admin`.
- **Automated test equipment (ATE):** equipment sends its results with an API
  key to `POST /api/v1/qms/results`, each of them once, see
  [Devices](integrations.md#devices). `POST /qms/ate/results` records a result
  for equipment of the session company (`qms.inspection.execute` or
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

### NCR and CAPA link

A CAPA carries `ncr_id` (migration `000145`). The CAPA form's NCR field, or
a CAPA created with source type `NCR` and a source id (including the
`mrp.capa.requested` event), links the CAPA to that NCR of the same company.
An explicit NCR id that does not resolve in the company is refused; a link
derived from the source fields that does not resolve leaves `ncr_id` empty,
as the `000145` backfill does. The NCR detail page lists its linked CAPAs.

Closing an NCR is refused while any linked CAPA is not `EFFECTIVE` or
`CLOSED` (cancelling is not guarded).

## Inspection results

`POST /qms/inspections/{id}/results` records one or more characteristic
results on a `PLANNED` or `IN_PROGRESS` inspection of the session company, in
one transaction:

- every result conforming: the inspection becomes `PASSED`;
- any result non-conforming: the inspection becomes `HOLD`, an `ACTIVE`
  hold is written to `qms_holds` and an NCR (`OPEN`, severity `MAJOR`,
  source type `INSPECTION`, detected by the acting user) is raised. The hold
  is on the inspection's reference when it is a work order (`WORK_ORDER`,
  including MRP-created inspections), a GRN or a product (`PRODUCT`, with
  `product_id` set, so the product's outbound moves are blocked); otherwise
  it is on the inspection itself (`INSPECTION`).

Posting results again is refused; the inspection detail page shows the
recorded results.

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
  (the error reaches the caller through the existing error mapping);
- MRP work-order completion (`POST /mrp/work-orders/{id}/complete`) and
  operation reports (`POST /mrp/work-orders/{id}/operations/{operationID}/report`)
  while the work order has an `ACTIVE` `WORK_ORDER` hold
  (`reference_id` = the work order id; `400` with the hold error, nothing
  written). A work-order hold blocks every operation of the work order;
  operation-level holds are not supported.

POS, procurement returns and distribution post one movement per line in
separate transactions, so they check every line before the first one moves:
a held line 2 leaves line 1 unmoved.

Not gated:

- stock takes (a count records what is physically there);
- transfers, including the MRP material issue to WIP;
- inbound movements and refunds;
- GRN putaway and lot-level enforcement (deferred).

A product hold stops shipping that product company-wide until it is
released at `/qms/holds`; check the hold before raising it. A release
matching no `ACTIVE` hold of the session company answers `404`.

Every hold's scope is checked against its company when it is raised: a
`PRODUCT` hold's product is its reference (a different product is
refused), any hold's product must be visible to the company, its warehouse
must belong to one of the company's branches, and a lot needs a product and
must be a lot of that product (and of the hold's warehouse, when one is
set) in one of the company's warehouses.

## Separation of duties

- The user who detected or created an NCR cannot approve its disposition.
- The owner of a CAPA cannot verify it.

A company with a single QMS user therefore cannot disposition its own NCRs
or verify its own CAPAs: give `qms.ncr.manage` and `qms.capa.verify` to at
least two users of each company that uses QMS. The rules apply to every
NCR, including ones raised automatically: whoever is recorded as detector
cannot approve the disposition. An NCR raised by a failed inspection records
the user who posted the results as detector, so a second user must approve
its disposition. The
[audit data checks](../operations/qms-cmms-audit-data-checks.md#ncrs-and-capas-that-the-separation-of-duties-rules-leave-stuck)
list the NCRs and CAPAs that no other user of the company can move on.

## Gaps

- Holds raised by failed inspections leave `lot_id` empty: inspections
  carry no lot, so enforcement is per product (and warehouse), not per lot.
  Lot-level enforcement, GRN putaway gating and transfer gating are deferred.
- Severity rules for inspection NCRs and inspection-plan step enforcement are
  not implemented (every failure raises a `MAJOR` NCR).
- SPC, ATE and LIMS have JSON write endpoints only; there are no list or
  chart pages for them yet.
- Calibration management beyond raising a CMMS calibration work order from
  an audit finding, and automated regulatory reporting, are not supported.
