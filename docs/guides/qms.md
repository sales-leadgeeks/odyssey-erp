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
  **not yet enforced** on production/delivery progression (Batch C).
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

- Quality holds are not enforced on production or delivery progression;
  hold enforcement, NCR to CAPA linkage and inspection results driving lot
  status are planned (Batch C).
- SPC, ATE and LIMS have JSON write endpoints only; there are no list or
  chart pages for them yet.
- Calibration management beyond raising a CMMS calibration work order from
  an audit finding, and automated regulatory reporting, are not supported.
