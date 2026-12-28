# Permission Matrix: Documents, CMMS, and QMS Modules

## Overview
This document defines the complete permission matrix for the three new modules. Permissions follow Odyssey's RBAC pattern: module-scoped, action-based, seeded only to administrator roles.

## Document Management Permissions

| Permission | Description | Seeded To | Separation of Duties |
|------------|-------------|-----------|---------------------|
| `documents.view` | View document metadata and list documents | All internal roles | — |
| `documents.upload` | Upload new documents (create draft) | Document Controllers | — |
| `documents.version` | Create new versions of existing documents | Document Controllers | Cannot approve own version |
| `documents.review` | Review documents in review workflow | Reviewers, QA | Cannot approve own review |
| `documents.approve` | Approve documents for effectiveness | Approvers, Managers | Cannot approve own draft/review |
| `documents.sign` | Apply electronic signature to document versions | Authorized Signers | Reauthentication challenge required |
| `documents.share` | Generate authorized sharing links | Document Controllers, Managers | Explicit deny on classification |
| `documents.retention.manage` | Create/modify retention policies | Records Managers, Compliance | — |
| `documents.hold.manage` | Place/remove legal holds | Legal, Compliance | — |
| `documents.dispose` | Execute approved disposition requests | Records Managers | Requires approved disposition request |
| `documents.admin` | Full administrative access to document module | System Admins | — |

### Document ACL Model
- **Role grants**: Permission granted to role for classification/category
- **User grants**: Explicit permission to user for specific document
- **Classification defaults**: Default ACL per classification (e.g., "Confidential" = deny all except explicit grants)
- **Explicit deny**: Always wins over grants
- **Company boundary**: No document crosses company boundary

## CMMS Permissions

The 13 codes below are defined in `internal/shared/authz_cmms_qms_documents.go` and gated in `internal/cmms/http/handler.go` (`MountRoutes`). Every `/cmms` route also needs one of `cmms.asset.view`, `cmms.plan.view` or `cmms.work_order.view` to enter the module (`cmmsViewPermissions` in `internal/app/router.go`).

| Permission | Description | Enforced at |
|------------|-------------|-------------|
| `cmms.asset.view` | View assets, meter readings, spare parts and sensors | `GET /cmms/assets/*`, `GET /cmms/spare-parts/*`, `GET /cmms/sensors/*` |
| `cmms.asset.manage` | Create and change assets and spare parts, record meter readings, register sensors, set their limits and put them out of use | `POST /cmms/assets/`, `GET`, `POST /cmms/assets/{id}/edit`, `GET`, `POST /cmms/spare-parts/{id}/edit`, `POST /cmms/assets/{id}/meter-readings`, `POST /cmms/spare-parts/`, `POST /cmms/iot/sensors`, `POST /cmms/iot/readings`, `POST /cmms/sensors/*` |
| `cmms.request.create` | Create work orders | `POST /cmms/work-orders/` |
| `cmms.request.triage` | Triage and prioritize requests | seeded, no route yet |
| `cmms.plan.view` | View preventive maintenance schedules | `GET /cmms/pm-schedules/*` |
| `cmms.plan.manage` | Create, change and pause PM schedules, generate due work orders, manage predictive models, compare all sensors with their limits | `POST /cmms/pm-schedules/`, `GET`, `POST /cmms/pm-schedules/{id}/edit`, `POST /cmms/pm-schedules/{id}/status`, `POST /cmms/pm-schedules/run-due`, `POST /cmms/predictive/models`, `POST /cmms/predictive/evaluate` |
| `cmms.work_order.view` | View work orders and details | `GET /cmms/work-orders/*` |
| `cmms.work_order.release` | Release planned work orders | seeded, no route yet |
| `cmms.work_order.execute` | Change status, complete work, add, issue and take back spare parts, with the stock they come from, deal with alerts of sensors | `POST /cmms/work-orders/{id}/status`, `POST /cmms/work-orders/{id}/complete`, `POST /cmms/work-orders/{id}/spare-parts`, `POST /cmms/work-order-spare-parts/{id}/issue`, `POST /cmms/work-order-spare-parts/{id}/return`, `POST /cmms/sensors/alerts/{id}/resolve` (with a work order: `cmms.request.create` as well) |
| `cmms.work_order.close` | Close completed work orders | `POST /cmms/work-orders/{id}/close` |
| `cmms.cost.view` | View maintenance costs | seeded, no route yet |
| `cmms.cost.approve` | Approve cost exceptions, capital improvements | seeded, no route yet |
| `cmms.admin` | Decide for how long readings of sensors are kept | `POST /cmms/sensors/keep` |

### CMMS Separation of Duties Matrix

| Action | Execute | Release | Close | Cost Approve |
|--------|---------|---------|-------|--------------|
| `cmms.work_order.execute` | ✓ | ✗ | ✗ | ✗ |
| `cmms.work_order.release` | ✗ | ✓ | ✗ | ✗ |
| `cmms.work_order.close` | ✗ | ✗ | ✓ | ✗ |
| `cmms.cost.approve` | ✗ | ✗ | ✗ | ✓ |

**Rule**: A single user cannot hold more than one of {execute, release, close, cost.approve} for the same work order without explicit override approval.

## QMS Permissions

The 20 codes below are defined in `internal/shared/authz_cmms_qms_documents.go` and gated in `internal/qms/http/handler.go` (`MountRoutes`). Every `/qms` route also needs one of `qms.ncr.view`, `qms.capa.view`, `qms.audit.view`, `qms.inspection.view`, `qms.complaint.view`, `qms.supplier_quality.view`, `qms.hold.view`, `qms.specification.view`, `qms.specification.manage` or `qms.admin` to enter the module (`qmsViewPermissions` in `internal/app/router.go`). Write routes are nested inside their group, so a write also needs the group's view code (for example `POST /qms/spc/data` needs `qms.inspection.view` and `qms.inspection.execute`).

`qms.admin` is not a wildcard: it opens only the routes that list it below (inspections, plans, complaints, SPC, ATE and LIMS), and it alone decides what happens to goods that were not inspected (`POST /qms/plans/rule`).

| Permission | Description | Enforced at |
|------------|-------------|-------------|
| `qms.specification.view` | View inspection plans | `GET /qms/plans/*` |
| `qms.specification.manage` | Create specifications, inspection plans and SPC control charts | `POST /qms/plans/`, `POST /qms/plans/{id}/edit`, `POST /qms/plans/{id}/use`, `POST /qms/spc/charts` |
| `qms.inspection.view` | View inspections and SPC, ATE and LIMS data | `GET /qms/inspections/*`, `GET /qms/plans/*`, `/qms/spc/*` group |
| `qms.inspection.execute` | Create inspections, record SPC samples, ATE results, lab samples and lab results | `POST /qms/inspections/`, `POST /qms/inspections/{id}/results`, `POST /qms/inspections/{id}/withdraw`, `POST /qms/spc/data`, `POST /qms/ate/results`, `POST /qms/lims/samples`, `POST /qms/lims/results` |
| `qms.hold.view` | View quality holds | `GET /qms/holds/` (list, filters `module` and `reference_id`) |
| `qms.hold.manage` | Release quality holds | `POST /qms/holds/{id}/release` (also needs `qms.hold.view`), not of goods that failed an inspection; holds are raised by failed inspection results and the MRP outbox events (`internal/qms/outbox.go`) |
| `qms.goods.decide` | Decide what becomes of goods that failed an inspection; moves stock and posts to the ledger | `POST /qms/inspections/{id}/decide`, `POST /qms/inspections/{id}/not-found` (also need `qms.inspection.view` or `qms.admin`) |
| `qms.ncr.view` | View NCRs | `GET /qms/ncrs/*` |
| `qms.ncr.create` | Create NCRs | `POST /qms/ncrs/` |
| `qms.ncr.manage` | Change NCR status and record the disposition | `POST /qms/ncrs/{id}/status`, `POST /qms/ncrs/{id}/disposition` |
| `qms.capa.view` | View CAPAs | `GET /qms/capas/*` |
| `qms.capa.create` | Create CAPAs | `POST /qms/capas/` |
| `qms.capa.manage` | Change CAPA status (not to `EFFECTIVE`) | `POST /qms/capas/{id}/status` |
| `qms.capa.verify` | Verify CAPA effectiveness | `POST /qms/capas/{id}/verify` |
| `qms.audit.view` | View audits, findings and quality objectives; record what was measured for an objective of one's own | `GET /qms/audits/*`, `GET /qms/objectives/*`, `POST /qms/objectives/{id}/measurements` |
| `qms.audit.manage` | Create audits, move them on, add and close findings, request calibration from a finding; write and measure quality objectives | `GET /qms/audits/new`, `POST /qms/audits/`, `POST /qms/audits/{id}/status`, `POST /qms/objectives/`, `POST /qms/objectives/{id}/edit`, `POST /qms/audits/{id}/findings`, `POST /qms/audits/{id}/findings/{findingID}/calibration` |
| `qms.complaint.view` | View customer complaints | `GET /qms/complaints/*` |
| `qms.complaint.manage` | Create and manage complaints | `POST /qms/complaints/`, `POST /qms/complaints/{id}/status`, `POST /qms/complaints/{id}/escalate` |
| `qms.supplier_quality.view` | View supplier quality records | `GET /qms/supplier-quality/*` |
| `qms.supplier_quality.manage` | Create supplier quality records | `POST /qms/supplier-quality/` |
| `qms.admin` | QMS administration | module entry; alternative to the view and write codes on `/qms/inspections/*`, `/qms/plans/*`, `/qms/complaints/*`, `/qms/spc/*`, `/qms/ate/*`, `/qms/lims/*` |

### QMS Separation of Duties

Enforced in `internal/qms/service.go`, independent of the permissions above:
- An NCR disposition's approver (the acting user holding `qms.ncr.manage`) must differ from the NCR's detector and creator.
- Whoever recorded the results of an inspection that failed does not release its hold, nor decide about its goods, administrators included.
- A CAPA cannot be verified by its owner; `EFFECTIVE` is reachable only through `POST /qms/capas/{id}/verify`.

See `docs/guides/qms.md` for the single-user impact of these rules.

## Cross-Module Permission Dependencies

### Documents → QMS
- QMS links documents (specifications, certificates, evidence) via `documents.view` + document ACL
- QMS inspections/NCRs/CAPAs can require document attachments → `documents.upload`

### CMMS integrations
Issuing a spare part that is linked to a product and a warehouse, and taking it back, moves stock and posts a journal (not in `v0.10-core`). `cmms.work_order.execute` is enough for it, as `mrp.manage` is for material of production. The following integrations are planned: document attachments (Documents), linked fixed assets and capitalization (Fixed Assets), reservation of spare parts (Inventory), external service requests and vendors (Procurement) and downtime and work center references (MRP).

### QMS ↔ MRP
- MRP raises and releases quality holds through the outbox events `mrp.quality_hold.requested` and `mrp.quality_hold.release_requested`, consumed by `internal/qms/outbox.go`. The MRP routes that publish them (`POST /mrp/quality-holds`, `POST /mrp/quality-holds/{id}/release`) are gated by `mrp.manage`; releasing also takes `qms.hold.manage`, as the QMS release route `POST /qms/holds/{id}/release` does, and reaches holds of work orders only.
- Under `RELEASE_PROFILE=full` an `ACTIVE` `WORK_ORDER` hold blocks MRP completion (`POST /mrp/work-orders/{id}/complete`) and operation reports (`POST /mrp/work-orders/{id}/operations/{operationID}/report`); no QMS permission is involved in the check.

### QMS → Procurement
- Under `RELEASE_PROFILE=full` the newest supplier quality record decides whether a supplier can be ordered from: `REJECTED` and `ON_HOLD` refuse submitting and approving orders, orders under a contract, and awards. No QMS permission is involved in the check. Ratings are not published to Procurement.

### QMS → Documents
- All quality records link evidence via Document Management
- Requires `documents.upload` for evidence attachment
- Retention policies via `documents.retention.manage`

## Permission Seeding Rules

1. **Only administrator roles** receive seeded permissions:
   - `documents.admin` → `system_admin`, `company_admin`
   - `cmms.admin` → `system_admin`, `company_admin`
   - `qms.admin` → `system_admin`, `company_admin`

2. **All other permissions** are explicitly assigned via:
   - Role grants in RBAC UI
   - User grants for specific records
   - Classification/category defaults (Documents)

3. **No implicit grants** from existing roles (e.g., `mrp.operator` does not get `qms.inspection.execute`)

4. **Feature flag gating**: Module permissions only effective when module enabled for company

## Migration Notes

### Existing Permissions Mapping
| Legacy Permission | Module | New Permissions |
|-------------------|--------|-----------------|
| `portal.manage` | Portal | `documents.upload` (for portal docs) |
| `mrp.quality_*` | MRP | Mapped to `qms.*` per family |
| `fixedassets.maintenance_*` | Fixed Assets | Mapped to `cmms.*` |

### Dual-Read Period
During MRP→QMS migration:
- `mrp.quality_*` permissions remain functional for legacy tables
- `qms.*` permissions control new QMS tables
- Migration tooling reconciles permission assignments

## Validation Checklist

- [ ] All permissions documented in this matrix
- [ ] Permissions follow `module.action` naming convention
- [ ] Separation of duties defined for all critical transitions
- [ ] No permission crosses company boundary
- [ ] Seeded only to admin roles
- [ ] Cross-module dependencies documented
- [ ] Migration mapping complete for legacy permissions
- [ ] RBAC UI supports all new permissions

## References
- [ADR-001: Module Boundaries](./adr-001-module-boundaries.md)
- [Threat Model](./threat-model-documents-cmms-qms.md)
- [Missing Modules Plan](../guides/cmms.md)
- [RBAC Documentation](../reference/rbac.md)