# Quality Management System (QMS)

## Current status

**Full Implementation.** The Odyssey ERP provides a robust QMS module covering major quality assurance processes. The core logic resides in `internal/qms/`.

## Supported scope

- **Non-Conformance Reports (NCR):** Tracking and disposition of non-conformances with severity, category, and source tracking.
- **Corrective and Preventive Actions (CAPA):** Lifecycle management for CAPAs including root cause analysis methods (5 Whys, Fishbone, etc.), team assignments, and effectiveness verification.
- **Audits & Findings:** Planning and execution of internal, supplier, and regulatory audits against specific standards (ISO9001, AS9100, etc.). Includes finding tracking and risk assessments.
- **Supplier Quality:** Supplier approval status, quality ratings, risk levels, and specific supplier audit tracking.
- **Quality Objectives:** Definition and tracking of KPIs (e.g., DPPM, First Pass Yield, On-Time Delivery) with measurement logging.
- **Inspections:** Execution of inspection plans recording expected vs. actual values for product characteristics.
- **Customer Complaints:** Logging, triage, and response tracking for customer issues.
- **Quality Holds:** Placing entities across the system on temporary quality hold to prevent progression until released.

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

Deep integration with automated production line test equipment (ATE), advanced Statistical Process Control (SPC) charting, and automated regulatory reporting generation are not currently supported.
