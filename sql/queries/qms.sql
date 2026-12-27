-- =============================================================================
-- QMS NON-CONFORMANCE REPORTS
-- =============================================================================

-- name: InsertNCR :one
INSERT INTO ncrs (company_id, number, title, description, source_type, source_id, source_reference,
                  category, severity, status, detected_by, detected_at, detected_location,
                  responsible_party_id, assigned_to, target_closure_date, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)
RETURNING id;

-- name: GetNCR :one
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       category, severity, status, detected_by, detected_at, detected_location,
       responsible_party_id, assigned_to, target_closure_date, actual_closure_date,
       root_cause, containment_action, created_by, created_at, updated_at
FROM ncrs
WHERE id = $1 AND company_id = $2;

-- name: ListNCRs :many
-- Every filter is nullable: NULL means "any" (an empty string or 0 would
-- match nothing).
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       category, severity, status, detected_by, detected_at, detected_location,
       responsible_party_id, assigned_to, target_closure_date, actual_closure_date,
       root_cause, containment_action, created_by, created_at, updated_at
FROM ncrs
WHERE company_id = sqlc.arg(company_id)
  AND (sqlc.narg(source_type)::text IS NULL OR source_type = sqlc.narg(source_type)::text)
  AND (sqlc.narg(category)::text IS NULL OR category = sqlc.narg(category)::text)
  AND (sqlc.narg(severity)::text IS NULL OR severity = sqlc.narg(severity)::text)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(assigned_to)::int8 IS NULL OR assigned_to = sqlc.narg(assigned_to)::int8)
  AND (sqlc.narg(date_from)::timestamptz IS NULL OR detected_at >= sqlc.narg(date_from)::timestamptz)
  AND (sqlc.narg(date_to)::timestamptz IS NULL OR detected_at <= sqlc.narg(date_to)::timestamptz)
ORDER BY detected_at DESC
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: UpdateNCR :execrows
UPDATE ncrs
SET title = $2, description = $3, category = $4, severity = $5,
    responsible_party_id = $6, assigned_to = $7, target_closure_date = $8,
    root_cause = $9, containment_action = $10, updated_at = NOW()
WHERE id = $1 AND company_id = $11;

-- name: GetNCRForUpdate :one
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       category, severity, status, detected_by, detected_at, detected_location,
       responsible_party_id, assigned_to, target_closure_date, actual_closure_date,
       root_cause, containment_action, created_by, created_at, updated_at
FROM ncrs
WHERE id = $1 AND company_id = $2
FOR UPDATE;

-- GetNCRForShare locks an NCR against a concurrent status change while a
-- CAPA is linked to it (UpdateNCRStatus takes FOR UPDATE).
-- name: GetNCRForShare :one
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       category, severity, status, detected_by, detected_at, detected_location,
       responsible_party_id, assigned_to, target_closure_date, actual_closure_date,
       root_cause, containment_action, created_by, created_at, updated_at
FROM ncrs
WHERE id = $1 AND company_id = $2
FOR SHARE;

-- QMSUpdateNCRStatus is a compare-and-set on the status the caller read:
-- 0 rows means the NCR changed concurrently (or is not the company's).
-- name: QMSUpdateNCRStatus :execrows
UPDATE ncrs
SET status = sqlc.arg(to_status)::text,
    actual_closure_date = CASE WHEN sqlc.arg(to_status)::text = 'CLOSED' THEN CURRENT_DATE ELSE actual_closure_date END,
    updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id) AND status = sqlc.arg(from_status)::text;

-- MaxNCRNumberSuffix seeds the NCR series of a year in document_sequences:
-- the highest numeric suffix of the company's numbers with that prefix
-- (legacy COUNT(*)+1 numbering may have left gaps).
-- name: MaxNCRNumberSuffix :one
SELECT COALESCE(MAX(SUBSTRING(number FROM '[0-9]+$')::bigint), 0)::bigint
FROM ncrs
WHERE company_id = sqlc.arg(company_id) AND number ~ ('^' || sqlc.arg(prefix)::text || '[0-9]{1,18}$');

-- =============================================================================
-- NCR DISPOSITIONS
-- =============================================================================

-- name: InsertNCRDisposition :one
INSERT INTO ncr_dispositions (ncr_id, disposition_type, description, approved_by, approved_at)
VALUES ($1, $2, $3, $4, $5)
RETURNING id;

-- name: GetNCRDisposition :one
SELECT d.id, d.ncr_id, d.disposition_type, d.description, d.approved_by, d.approved_at, d.created_at
FROM ncr_dispositions d
JOIN ncrs n ON n.id = d.ncr_id
WHERE d.ncr_id = $1 AND n.company_id = $2
ORDER BY d.created_at DESC, d.id DESC
LIMIT 1;

-- =============================================================================
-- CORRECTIVE ACTIONS (CAPA)
-- =============================================================================

-- name: InsertCAPA :one
INSERT INTO capas (company_id, number, title, description, source_type, source_id, source_reference,
                   status, priority, owner_id, team_members, root_cause_method, target_date, created_by, ncr_id)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
RETURNING id;

-- name: GetCAPA :one
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       status, priority, owner_id, team_members, root_cause, root_cause_method,
       corrective_action, preventive_action, verification_method, verification_result,
       effectiveness_check, target_date, completion_date, effectiveness_date,
       created_by, created_at, updated_at, ncr_id
FROM capas
WHERE id = $1 AND company_id = $2;

-- name: ListCAPAs :many
-- Every filter is nullable: NULL means "any".
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       status, priority, owner_id, team_members, root_cause, root_cause_method,
       corrective_action, preventive_action, verification_method, verification_result,
       effectiveness_check, target_date, completion_date, effectiveness_date,
       created_by, created_at, updated_at, ncr_id
FROM capas
WHERE company_id = sqlc.arg(company_id)
  AND (sqlc.narg(source_type)::text IS NULL OR source_type = sqlc.narg(source_type)::text)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(priority)::text IS NULL OR priority = sqlc.narg(priority)::text)
  AND (sqlc.narg(owner_id)::int8 IS NULL OR owner_id = sqlc.narg(owner_id)::int8)
  AND (sqlc.narg(date_from)::timestamptz IS NULL OR created_at >= sqlc.narg(date_from)::timestamptz)
  AND (sqlc.narg(date_to)::timestamptz IS NULL OR created_at <= sqlc.narg(date_to)::timestamptz)
ORDER BY created_at DESC
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- CountOpenCAPAsForNCR counts the company's CAPAs linked to an NCR that are
-- not yet EFFECTIVE or CLOSED (the NCR close guard).
-- name: CountOpenCAPAsForNCR :one
SELECT COUNT(*)::bigint
FROM capas
WHERE company_id = sqlc.arg(company_id) AND ncr_id = sqlc.arg(ncr_id)::bigint
  AND status NOT IN ('EFFECTIVE', 'CLOSED');

-- name: ListCAPAsForNCR :many
SELECT id, company_id, number, title, description, source_type, source_id, source_reference,
       status, priority, owner_id, team_members, root_cause, root_cause_method,
       corrective_action, preventive_action, verification_method, verification_result,
       effectiveness_check, target_date, completion_date, effectiveness_date,
       created_by, created_at, updated_at, ncr_id
FROM capas
WHERE company_id = sqlc.arg(company_id) AND ncr_id = sqlc.arg(ncr_id)::bigint
ORDER BY created_at DESC, id DESC;

-- QMSUpdateCAPAStatus is a compare-and-set on the status the caller read:
-- 0 rows means the CAPA changed concurrently (or is not the company's).
-- name: QMSUpdateCAPAStatus :execrows
UPDATE capas
SET status = sqlc.arg(to_status)::text,
    effectiveness_date = CASE WHEN sqlc.arg(to_status)::text = 'EFFECTIVE' THEN CURRENT_DATE ELSE effectiveness_date END,
    completion_date = CASE WHEN sqlc.arg(to_status)::text = 'CLOSED' THEN COALESCE(completion_date, CURRENT_DATE) ELSE completion_date END,
    updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id) AND status = sqlc.arg(from_status)::text;

-- QMSVerifyCAPA moves a VERIFYING CAPA to EFFECTIVE and records the
-- verification result (compare-and-set like QMSUpdateCAPAStatus).
-- name: QMSVerifyCAPA :execrows
UPDATE capas
SET status = 'EFFECTIVE',
    verification_result = sqlc.arg(verification_result)::text,
    effectiveness_date = CURRENT_DATE,
    updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id) AND status = 'VERIFYING';

-- name: MaxCAPANumberSuffix :one
SELECT COALESCE(MAX(SUBSTRING(number FROM '[0-9]+$')::bigint), 0)::bigint
FROM capas
WHERE company_id = sqlc.arg(company_id) AND number ~ ('^' || sqlc.arg(prefix)::text || '[0-9]{1,18}$');

-- =============================================================================
-- AUDITS
-- =============================================================================

-- name: InsertAudit :one
INSERT INTO audits (company_id, number, title, description, audit_type, status, standard,
                    scope, lead_auditor_id, audit_team_ids, auditee_id,
                    planned_start, planned_end, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
RETURNING id;

-- name: GetAudit :one
SELECT id, company_id, number, title, description, audit_type, status, standard,
       scope, lead_auditor_id, audit_team_ids, auditee_id,
       planned_start, planned_end, actual_start, actual_end,
       report_number, report_date, created_by, created_at, updated_at
FROM audits
WHERE id = $1 AND company_id = $2;

-- name: ListAudits :many
SELECT id, company_id, number, title, description, audit_type, status, standard,
       scope, lead_auditor_id, audit_team_ids, auditee_id,
       planned_start, planned_end, actual_start, actual_end,
       report_number, report_date, created_by, created_at, updated_at
FROM audits
WHERE company_id = sqlc.arg(company_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(audit_type)::text IS NULL OR audit_type = sqlc.narg(audit_type)::text)
ORDER BY planned_start DESC NULLS LAST
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: MaxAuditNumberSuffix :one
SELECT COALESCE(MAX(SUBSTRING(number FROM '[0-9]+$')::bigint), 0)::bigint
FROM audits
WHERE company_id = sqlc.arg(company_id) AND number ~ ('^' || sqlc.arg(prefix)::text || '[0-9]{1,18}$');

-- NextQMSDocumentSequence takes the next number of a QMS series (doc_type
-- NCR, CAPA, AUD or CMPL; period is the year): the first call of a period
-- stores start, later calls increment under the row lock.
-- name: NextQMSDocumentSequence :one
INSERT INTO document_sequences (company_id, doc_type, period, seq)
VALUES (sqlc.arg(company_id), sqlc.arg(doc_type)::text, sqlc.arg(period)::text, sqlc.arg(start)::bigint)
ON CONFLICT (company_id, doc_type, period)
DO UPDATE SET seq = document_sequences.seq + 1
RETURNING seq;

-- =============================================================================
-- AUDIT FINDINGS
-- =============================================================================

-- name: InsertAuditFinding :one
INSERT INTO audit_findings (audit_id, finding_number, category, clause, description,
                            evidence, requirement, risk_level, status, assigned_to, response_due_date)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id;

-- name: GetAuditFinding :one
SELECT f.id, f.audit_id, f.finding_number, f.category, f.clause, f.description, f.evidence,
       f.requirement, f.risk_level, f.status, f.response, f.response_due_date, f.response_date,
       f.assigned_to, f.verified_by, f.verified_at, f.created_at, f.updated_at
FROM audit_findings f
JOIN audits a ON a.id = f.audit_id
WHERE f.id = $1 AND a.company_id = $2;

-- name: ListAuditFindings :many
SELECT f.id, f.audit_id, f.finding_number, f.category, f.clause, f.description, f.evidence,
       f.requirement, f.risk_level, f.status, f.response, f.response_due_date, f.response_date,
       f.assigned_to, f.verified_by, f.verified_at, f.created_at, f.updated_at
FROM audit_findings f
JOIN audits a ON a.id = f.audit_id
WHERE f.audit_id = $1 AND a.company_id = $2
ORDER BY f.created_at, f.id;

-- =============================================================================
-- SUPPLIER QUALITY
-- =============================================================================

-- name: InsertSupplierQuality :one
INSERT INTO supplier_quality (company_id, supplier_id, status, quality_rating, risk_level,
                              approved_date, expiry_date, last_audit_date, next_audit_date, notes, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id;

-- name: GetSupplierQuality :one
SELECT id, company_id, supplier_id, status, quality_rating, risk_level,
       approved_date, expiry_date, last_audit_date, next_audit_date, notes, created_by, created_at, updated_at
FROM supplier_quality
WHERE id = $1 AND company_id = $2;

-- name: GetSupplierQualityBySupplier :one
SELECT id, company_id, supplier_id, status, quality_rating, risk_level,
       approved_date, expiry_date, last_audit_date, next_audit_date, notes, created_by, created_at, updated_at
FROM supplier_quality
WHERE company_id = $1 AND supplier_id = $2
ORDER BY created_at DESC
LIMIT 1;

-- name: ListSupplierQuality :many
SELECT id, company_id, supplier_id, status, quality_rating, risk_level,
       approved_date, expiry_date, last_audit_date, next_audit_date, notes, created_by, created_at, updated_at
FROM supplier_quality
WHERE company_id = sqlc.arg(company_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
ORDER BY supplier_id
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- name: UpdateSupplierQuality :execrows
UPDATE supplier_quality
SET status = $2, quality_rating = $3, risk_level = $4, approved_date = $5,
    expiry_date = $6, last_audit_date = $7, next_audit_date = $8, notes = $9, updated_at = NOW()
WHERE id = $1 AND company_id = $10;

-- =============================================================================
-- SUPPLIER AUDITS
-- =============================================================================

-- name: InsertSupplierAudit :one
INSERT INTO supplier_audits (company_id, supplier_id, audit_number, audit_type, status,
                             standard, planned_date, actual_date, score, lead_auditor_id, report_number, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
RETURNING id;

-- name: GetSupplierAudit :one
SELECT id, company_id, supplier_id, audit_number, audit_type, status, standard,
       planned_date, actual_date, score, lead_auditor_id, report_number, created_by, created_at, updated_at
FROM supplier_audits
WHERE id = $1 AND company_id = $2;

-- name: ListSupplierAudits :many
SELECT id, company_id, supplier_id, audit_number, audit_type, status, standard,
       planned_date, actual_date, score, lead_auditor_id, report_number, created_by, created_at, updated_at
FROM supplier_audits
WHERE company_id = $1
  AND ($2::int8 IS NULL OR supplier_id = $2)
ORDER BY planned_date DESC NULLS LAST
LIMIT $3 OFFSET $4;

-- =============================================================================
-- QUALITY OBJECTIVES
-- =============================================================================

-- name: InsertQualityObjective :one
INSERT INTO quality_objectives (company_id, name, description, metric_type, target_value,
                                unit, frequency, owner_id, status, start_date, end_date)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING id;

-- name: GetQualityObjective :one
SELECT id, company_id, name, description, metric_type, target_value, current_value,
       unit, frequency, owner_id, status, start_date, end_date, created_at, updated_at
FROM quality_objectives
WHERE id = $1 AND company_id = $2;

-- name: ListQualityObjectives :many
SELECT id, company_id, name, description, metric_type, target_value, current_value,
       unit, frequency, owner_id, status, start_date, end_date, created_at, updated_at
FROM quality_objectives
WHERE company_id = $1
  AND ($2::text IS NULL OR status = $2)
ORDER BY name;

-- name: UpdateQualityObjective :execrows
UPDATE quality_objectives
SET name = $2, description = $3, target_value = $4, current_value = $5, owner_id = $6,
    status = $7, end_date = $8, updated_at = NOW()
WHERE id = $1 AND company_id = $9;

-- =============================================================================
-- QUALITY OBJECTIVE MEASUREMENTS
-- =============================================================================

-- name: InsertQualityObjectiveMeasurement :one
INSERT INTO quality_objective_measurements (objective_id, value, measurement_date, notes, recorded_by)
VALUES ($1, $2, $3, $4, $5)
RETURNING id;

-- name: GetQualityObjectiveMeasurement :one
SELECT m.id, m.objective_id, m.value, m.measurement_date, m.notes, m.recorded_by, m.created_at
FROM quality_objective_measurements m
JOIN quality_objectives o ON o.id = m.objective_id
WHERE m.id = $1 AND o.company_id = $2;

-- name: ListQualityObjectiveMeasurements :many
SELECT m.id, m.objective_id, m.value, m.measurement_date, m.notes, m.recorded_by, m.created_at
FROM quality_objective_measurements m
JOIN quality_objectives o ON o.id = m.objective_id
WHERE m.objective_id = $1 AND o.company_id = $3
ORDER BY m.measurement_date DESC
LIMIT $2;

-- =============================================================================
-- QMS INSPECTIONS
-- =============================================================================

-- name: InsertQMSInspection :one
INSERT INTO qms_inspections (company_id, name, description, reference_module, reference_id,
                             status, inspector_id, scheduled_at, started_at, created_by, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)
RETURNING id;

-- name: GetQMSInspection :one
SELECT id, company_id, name, description, reference_module, reference_id,
       status, inspector_id, scheduled_at, started_at, completed_at,
       created_by, created_at, updated_at,
       plan_id, plan_version, product_id, warehouse_id, lot_id, operation_id, hold_id, COALESCE(quantity::text, '')::text AS quantity
FROM qms_inspections
WHERE id = $1 AND company_id = $2;

-- name: ListQMSInspections :many
-- What they are about has names for people.
SELECT i.id, i.company_id, i.name, COALESCE(i.description, '')::text AS description, COALESCE(i.reference_module, '')::text AS reference_module, i.status, i.scheduled_at, i.completed_at,
    COALESCE(g.number, o.number, '')::text AS document, COALESCE(p.sku || ' — ' || p.name, '')::text AS product, COALESCE(l.lot_number, '')::text AS lot, COALESCE(TRIM_SCALE(i.quantity)::text, '')::text AS quantity,
    COALESCE(h.status = 'ACTIVE', FALSE)::boolean AS held
FROM qms_inspections i LEFT JOIN products p ON p.id = i.product_id LEFT JOIN inventory_lots l ON l.id = i.lot_id LEFT JOIN qms_holds h ON h.id = i.hold_id AND h.company_id = i.company_id
    LEFT JOIN grns g ON i.reference_module = 'GRN' AND g.id = i.reference_id AND g.company_id = i.company_id LEFT JOIN mrp_work_orders o ON i.reference_module = 'WORK_ORDER' AND o.id = i.reference_id AND o.company_id = i.company_id
WHERE i.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(status)::text IS NULL OR i.status = sqlc.narg(status)::text)
  AND (sqlc.narg(reference_module)::text IS NULL OR i.reference_module = sqlc.narg(reference_module)::text)
ORDER BY i.created_at DESC, i.id DESC
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- GetQMSInspectionForUpdate loads an inspection of the company and locks it
-- for the results transaction (RecordInspectionResults).
-- name: GetQMSInspectionForUpdate :one
SELECT id, company_id, name, description, reference_module, reference_id,
       status, inspector_id, scheduled_at, started_at, completed_at,
       created_by, created_at, updated_at,
       plan_id, plan_version, product_id, warehouse_id, lot_id, operation_id, hold_id, COALESCE(quantity::text, '')::text AS quantity
FROM qms_inspections
WHERE id = $1 AND company_id = $2
FOR UPDATE;

-- CompleteQMSInspection records the outcome of a results post (PASSED or
-- HOLD) as a compare-and-set from PLANNED/IN_PROGRESS: 0 rows means the
-- inspection is no longer open (or is not the company's).
-- name: CompleteQMSInspection :execrows
UPDATE qms_inspections
SET status = sqlc.arg(status)::text,
    started_at = COALESCE(started_at, NOW()),
    completed_at = sqlc.narg(completed_at),
    updated_by = sqlc.arg(updated_by),
    updated_at = NOW()
WHERE id = sqlc.arg(id) AND company_id = sqlc.arg(company_id)
  AND status IN ('PLANNED', 'IN_PROGRESS');

-- name: UpdateQMSInspectionStatus :execrows
UPDATE qms_inspections
SET status = $2, started_at = COALESCE(started_at, $3), completed_at = $4, updated_at = NOW()
WHERE id = $1 AND company_id = $5;

-- =============================================================================
-- QMS INSPECTION RESULTS
-- =============================================================================

-- name: InsertQMSInspectionResult :one
INSERT INTO qms_inspection_results (company_id, inspection_id, characteristic_name, expected_value, actual_value, is_conforming, notes, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING id;

-- name: ListQMSInspectionResults :many
SELECT id, company_id, inspection_id, characteristic_name, expected_value, actual_value, is_conforming, notes, created_by, created_at
FROM qms_inspection_results
WHERE inspection_id = $1 AND company_id = $2
ORDER BY created_at ASC, id ASC;

-- =============================================================================
-- CUSTOMER COMPLAINTS
-- =============================================================================

-- MaxComplaintNumberSuffix only counts five-digit (or longer) suffixes:
-- legacy CMPL-YYYY-NNNN numbers (a UnixNano remainder, at most four digits)
-- never collide with the CMPL-YYYY-NNNNN series.
-- name: MaxComplaintNumberSuffix :one
SELECT COALESCE(MAX(SUBSTRING(complaint_number FROM '[0-9]+$')::bigint), 0)::bigint
FROM customer_complaints
WHERE company_id = sqlc.arg(company_id) AND complaint_number ~ ('^' || sqlc.arg(prefix)::text || '[0-9]{5,18}$');

-- name: InsertCustomerComplaint :one
INSERT INTO customer_complaints (company_id, complaint_number, customer_id, title, description,
                                 status, severity, assigned_to, received_at, created_by, updated_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10)
RETURNING id;

-- name: GetCustomerComplaint :one
SELECT id, company_id, complaint_number, customer_id, title, description,
       status, severity, assigned_to, response_evidence, received_at, closed_at,
       created_by, created_at, updated_at
FROM customer_complaints
WHERE id = $1 AND company_id = $2;

-- name: ListCustomerComplaints :many
SELECT id, company_id, complaint_number, customer_id, title, description,
       status, severity, assigned_to, response_evidence, received_at, closed_at,
       created_by, created_at, updated_at
FROM customer_complaints
WHERE company_id = sqlc.arg(company_id)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (sqlc.narg(severity)::text IS NULL OR severity = sqlc.narg(severity)::text)
  AND (sqlc.narg(customer_id)::int8 IS NULL OR customer_id = sqlc.narg(customer_id)::int8)
ORDER BY received_at DESC
LIMIT sqlc.arg(row_limit) OFFSET sqlc.arg(row_offset);

-- =============================================================================
-- QMS HOLDS
-- =============================================================================

-- name: InsertQMSHold :one
INSERT INTO qms_holds (company_id, reference_module, reference_id, reason, created_by, product_id, warehouse_id, lot_id, qty)
VALUES (
    sqlc.arg(company_id), sqlc.arg(reference_module), sqlc.arg(reference_id), sqlc.arg(reason), sqlc.arg(created_by),
    sqlc.narg(product_id), sqlc.narg(warehouse_id), sqlc.narg(lot_id), NULLIF(sqlc.arg(qty)::text, '')::numeric
)
RETURNING id;

-- name: ReleaseQMSHold :execrows
-- Zero rows: no ACTIVE hold with that id in the company (unknown, foreign or
-- already released).
UPDATE qms_holds
SET status = 'RELEASED', released_by = $2, released_at = NOW()
WHERE id = $1 AND company_id = $3 AND status = 'ACTIVE';

-- name: ActiveQMSHoldForReference :one
-- The oldest ACTIVE hold on (module, reference_id) in the company.
SELECT id, reason
FROM qms_holds
WHERE company_id = sqlc.arg(company_id)
  AND reference_module = sqlc.arg(reference_module)
  AND reference_id = sqlc.arg(reference_id)
  AND status = 'ACTIVE'
ORDER BY id
LIMIT 1;

-- name: HeldGoods :many
-- What active holds keep of a product in a warehouse, the oldest first, without what they keep at the destination as well.
-- Goods of an inspection, of which there are so many, stay in any case: what is decided about them happens where they are.
SELECT h.id, h.reason, g.document::text AS document, (g.lot IS NULL)::boolean AS everything, COALESCE(g.lot, '')::text AS lot, COALESCE(g.qty, 0)::numeric(14,4) AS qty
FROM held_goods(@warehouse_id::bigint, @product_id::bigint) g JOIN qms_holds h ON h.id = g.hold_id
WHERE h.qty IS NOT NULL OR NOT EXISTS (SELECT 1 FROM held_goods(@destination::bigint, @product_id::bigint) t WHERE t.lot IS NULL OR t.lot = g.lot AND g.lot <> '' AND t.qty IS NULL)
ORDER BY h.id;

-- name: CreateSPCChart :one
INSERT INTO qms_spc_charts (
    company_id, name, characteristic, ucl, lcl, uwl, lwl, target_value, sample_interval_min, is_active
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
) RETURNING id;

-- name: GetSPCChart :one
SELECT * FROM qms_spc_charts WHERE id = $1 AND company_id = $2;

-- name: CreateSPCSample :one
INSERT INTO qms_spc_samples (
    chart_id, value, sampled_at, operator_id, is_outlier, notes
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING id;

-- name: GetSPCSamples :many
SELECT s.id, s.chart_id, s.value, s.sampled_at, s.operator_id, s.is_outlier, s.notes
FROM qms_spc_samples s
JOIN qms_spc_charts c ON c.id = s.chart_id
WHERE s.chart_id = $1 AND c.company_id = $3
ORDER BY s.sampled_at DESC
LIMIT $2;

-- name: CreateATEIntegration :one
INSERT INTO qms_ate_integrations (
    company_id, equipment_name, ip_address, protocol, status, last_ping_at
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING id;

-- name: GetATEIntegration :one
SELECT * FROM qms_ate_integrations WHERE id = $1 AND company_id = $2;

-- name: CreateATETestResult :one
-- Inserts nothing (no row) unless the equipment belongs to company_id.
INSERT INTO qms_ate_test_results (
    company_id, equipment_id, product_serial, test_sequence, pass, raw_data, tested_at
)
SELECT i.company_id, i.id, sqlc.arg(product_serial), sqlc.arg(test_sequence), sqlc.arg(pass), sqlc.arg(raw_data), sqlc.arg(tested_at)
FROM qms_ate_integrations i
WHERE i.id = sqlc.arg(equipment_id) AND i.company_id = sqlc.arg(company_id)
RETURNING id;

-- name: CreateLabSample :one
INSERT INTO qms_lab_samples (
    company_id, sample_number, source_type, source_id, status, priority, assigned_lab, collected_by, collected_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9
) RETURNING id;

-- name: GetLabSample :one
SELECT * FROM qms_lab_samples WHERE id = $1 AND company_id = $2;

-- name: UpdateLabSampleStatus :execrows
UPDATE qms_lab_samples SET status = $2, completed_at = $3 WHERE id = $1 AND company_id = $4;

-- name: CreateLabTest :one
INSERT INTO qms_lab_tests (
    sample_id, test_name, method, result_value, is_pass, tested_by, tested_at
) VALUES (
    $1, $2, $3, $4, $5, $6, $7
) RETURNING id;

-- name: ListQMSHolds :many
-- The company's holds, newest first; module and reference_id filter when set. What they are on has names for people.
SELECT h.id, h.company_id, h.reference_module, h.reference_id, h.reason, h.status, h.created_by, h.created_at, h.released_by, h.released_at,
    COALESCE(g.number, o.number, i.name, '')::text AS document, COALESCE(p.sku || ' — ' || p.name, '')::text AS product, COALESCE(w.name, '')::text AS warehouse, COALESCE(l.lot_number, '')::text AS lot,
    COALESCE(TRIM_SCALE(h.qty)::text, '')::text AS qty, COALESCE((SELECT x.id FROM qms_inspections x WHERE x.hold_id = h.id AND x.company_id = h.company_id AND x.quantity IS NOT NULL), 0)::bigint AS inspection_id,
    EXISTS (SELECT 1 FROM qms_inspections x WHERE x.hold_id = h.id AND x.company_id = h.company_id AND x.quantity IS NOT NULL AND x.status IN ('PLANNED', 'IN_PROGRESS')) AS waits,
    raiser.name AS raised_by, COALESCE(releaser.name, '')::text AS released_by_name
FROM qms_holds h JOIN users raiser ON raiser.id = h.created_by LEFT JOIN users releaser ON releaser.id = h.released_by
    LEFT JOIN products p ON p.id = h.product_id LEFT JOIN warehouses w ON w.id = h.warehouse_id LEFT JOIN inventory_lots l ON l.id = h.lot_id
    LEFT JOIN grns g ON h.reference_module = 'GRN' AND g.id = h.reference_id AND g.company_id = h.company_id
    LEFT JOIN mrp_work_orders o ON h.reference_module = 'WORK_ORDER' AND o.id = h.reference_id AND o.company_id = h.company_id
    LEFT JOIN qms_inspections i ON h.reference_module = 'INSPECTION' AND i.id = h.reference_id AND i.company_id = h.company_id
WHERE h.company_id = sqlc.arg(company_id)
  AND (sqlc.narg(reference_module)::text IS NULL OR h.reference_module = sqlc.narg(reference_module)::text)
  AND (sqlc.narg(reference_id)::int8 IS NULL OR h.reference_id = sqlc.narg(reference_id)::int8)
ORDER BY h.created_at DESC, h.id DESC
LIMIT sqlc.arg(row_limit);

-- name: LotToHold :one
-- A row of a lot by its number, in a warehouse if one is given. A hold on it is on the lot wherever it is.
SELECT l.id FROM inventory_lots l JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND l.product_id = @product_id AND l.lot_number = @lot_number AND (@warehouse_id::bigint = 0 OR w.id = @warehouse_id::bigint)
ORDER BY l.id LIMIT 1;

-- =============================================================================
-- QMS INSPECTION PLANS
-- =============================================================================

-- name: InsertQMSInspectionPlan :one
-- Production asks for a plan by its product. Somebody has to say what it wants before it is used.
INSERT INTO qms_inspection_plans (company_id, name, description, reference_module, reference_id, created_by, product_id)
VALUES (sqlc.arg(company_id)::bigint, sqlc.arg(name), sqlc.arg(description), sqlc.narg(reference_module)::text, sqlc.narg(reference_id)::bigint, sqlc.arg(created_by),
    (SELECT p.id FROM products p WHERE sqlc.narg(reference_module)::text = 'PRODUCT' AND p.id = sqlc.narg(reference_id)::bigint AND (p.company_id IS NULL OR p.company_id = sqlc.arg(company_id)::bigint)))
RETURNING id;

-- name: GetQMSInspectionPlan :one
SELECT id, company_id, name, description, reference_module, reference_id, is_active, created_at, updated_at, created_by
FROM qms_inspection_plans
WHERE id = $1 AND company_id = $2;
-- =============================================================================
-- SUPPLIER VISIBILITY
-- =============================================================================

-- name: SupplierVisibleToCompany :one
-- A supplier with no company is shared by every company.
SELECT EXISTS (
    SELECT 1 FROM suppliers WHERE id = $1 AND (company_id IS NULL OR company_id = $2)
) AS visible;

-- name: ProductVisibleToCompany :one
-- A product with no company is shared by every company.
SELECT EXISTS (
    SELECT 1 FROM products WHERE id = $1 AND (company_id IS NULL OR company_id = $2)
) AS visible;

-- name: WarehouseInCompany :one
-- warehouses has no company_id; the company is the branch's.
SELECT EXISTS (
    SELECT 1 FROM warehouses w
    JOIN branches b ON b.id = w.branch_id
    WHERE w.id = sqlc.arg(warehouse_id)::bigint AND b.company_id = sqlc.arg(company_id)::bigint
) AS in_company;

-- name: GetLotForHold :one
-- The lot's product and warehouse, when the lot's warehouse belongs to the
-- company (inventory_lots.warehouse_id -> warehouses.branch_id ->
-- branches.company_id).
SELECT l.product_id, l.warehouse_id
FROM inventory_lots l
JOIN warehouses w ON w.id = l.warehouse_id
JOIN branches b ON b.id = w.branch_id
WHERE l.id = sqlc.arg(lot_id)::bigint AND b.company_id = sqlc.arg(company_id)::bigint;
