-- Phase 6: Freight Finance SQL Queries
-- name: CreateRateCard :one
INSERT INTO rate_cards (
  company_id, carrier_id, origin_city, origin_country,
  destination_city, destination_country, service_level,
  min_weight, max_weight, base_rate, per_kg_rate, per_cbm_rate,
  currency, effective_date, expiration_date, is_active, created_by, minimum_charge
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18
)
RETURNING *;

-- name: GetRateCard :one
SELECT * FROM rate_cards
WHERE id = $1 AND company_id = $2;

-- name: ListRateCards :many
-- One for a carrier comes with those for all of them, and before them on the same day.
SELECT * FROM rate_cards
WHERE company_id = $1
  AND ($2::BIGINT = 0 OR carrier_id = $2 OR carrier_id IS NULL)
  AND ($3::VARCHAR = '' OR origin_city = $3)
  AND ($4::VARCHAR = '' OR destination_city = $4)
  AND ($5::VARCHAR = '' OR service_level = $5)
  AND ($6::BOOLEAN IS FALSE OR is_active = TRUE)
  AND ($7::DATE IS NULL OR effective_date >= $7)
  AND ($8::DATE IS NULL OR effective_date <= $8)
ORDER BY ($2 <> 0 AND carrier_id IS NULL), effective_date DESC, id DESC
LIMIT $9 OFFSET $10;

-- name: UpdateRateCard :one
UPDATE rate_cards
SET base_rate = COALESCE($3, base_rate),
    per_kg_rate = COALESCE($4, per_kg_rate),
    per_cbm_rate = COALESCE($5, per_cbm_rate),
    expiration_date = COALESCE($6, expiration_date),
    is_active = COALESCE($7, is_active),
    updated_at = NOW()
WHERE id = $1 AND company_id = $2
RETURNING *;

-- name: UseRateCard :execrows
UPDATE rate_cards SET is_active = @active, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: CreateRateSurcharge :one
INSERT INTO rate_surcharges (
  company_id, rate_card_id, surcharge_type, surcharge_name,
  surcharge_amount, surcharge_percent, effective_date, expiration_date
) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
RETURNING *;

-- name: ListRateSurcharges :many
SELECT * FROM rate_surcharges
WHERE rate_card_id = @rate_card_id AND company_id = @company_id
  AND effective_date <= CURRENT_DATE
  AND (expiration_date IS NULL OR expiration_date >= CURRENT_DATE)
ORDER BY created_at ASC;

-- name: DeleteRateSurcharge :execrows
DELETE FROM rate_surcharges WHERE company_id = $1 AND id = $2;

-- name: CreateFreightCharge :one
INSERT INTO freight_charges (
  company_id, shipment_id, load_id, carrier_id, rate_card_id,
  origin_city, destination_city, service_level,
  weight_kg, volume_cbm, base_charge, weight_charge, volume_charge,
  surcharge_total, freight_total, currency, status, cost_center_id,
  notes, created_by, number, purpose
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20,
  next_document_number('freight_charges'::regclass, 'number', $1, 'FRC', sqlc.arg(month)::text, 5, ''),
  -- What brings goods to customers is an expense.
  CASE WHEN $2::bigint IS NULL AND $3::bigint IS NULL OR EXISTS (SELECT 1 FROM shipments s WHERE s.id = $2 AND s.company_id = $1 AND (s.po_id IS NOT NULL OR s.transfer_order_id IS NOT NULL)) THEN 'GOODS' ELSE 'EXPENSE' END
)
RETURNING *;

-- name: GetFreightCharge :one
SELECT * FROM freight_charges
WHERE id = $1 AND company_id = $2;

-- name: ListFreightCharges :many
SELECT * FROM freight_charges
WHERE company_id = $1
  AND ($2::BIGINT = 0 OR shipment_id = $2)
  AND ($3::BIGINT = 0 OR load_id = $3)
  AND ($4::BIGINT = 0 OR carrier_id = $4)
  AND ($5::VARCHAR = '' OR status = $5)
  AND ($6::VARCHAR = '' OR origin_city = $6)
  AND ($7::VARCHAR = '' OR destination_city = $7)
  AND ($8::timestamptz IS NULL OR created_at >= $8)
  AND ($9::timestamptz IS NULL OR created_at <= $9)
ORDER BY created_at DESC, id DESC
LIMIT $10 OFFSET $11;

-- name: CreateFreightAuditLog :exec
INSERT INTO freight_audit_log (
  company_id, freight_charge_id, audit_type, old_value, new_value, reason, user_id
) VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: ListFreightAuditLogs :many
SELECT * FROM freight_audit_log
WHERE company_id = $1 AND freight_charge_id = $2
ORDER BY created_at DESC;

-- Cost centers are shared with accounting dimensions. Freight keeps its
-- company-scoped access here so GL posting never crosses tenant boundaries.
-- name: CreateFreightCostCenter :one
INSERT INTO cost_centers (
  company_id, code, name, cost_center_type, warehouse_id, gl_account, manager_id, is_active
) VALUES ($1, $2, $3, $4, $5, $6, $7, TRUE)
RETURNING id, company_id, department_id, code, name, cost_center_type, warehouse_id,
          gl_account, manager_id, is_active, created_at, updated_at;

-- name: GetFreightCostCenter :one
SELECT id, company_id, department_id, code, name, cost_center_type, warehouse_id,
       gl_account, manager_id, is_active, created_at, updated_at
FROM cost_centers
WHERE id = $1 AND company_id = $2;

-- name: GetFreightCostCenterByCode :one
SELECT id, company_id, department_id, code, name, cost_center_type, warehouse_id,
       gl_account, manager_id, is_active, created_at, updated_at
FROM cost_centers
WHERE company_id = $1 AND code = $2;

-- name: ListFreightCostCenters :many
SELECT id, company_id, department_id, code, name, cost_center_type, warehouse_id,
       gl_account, manager_id, is_active, created_at, updated_at
FROM cost_centers
WHERE company_id = $1
ORDER BY code ASC, id ASC;

-- name: UpdateFreightCostCenter :one
UPDATE cost_centers
SET name = COALESCE($3, name),
    cost_center_type = COALESCE($4, cost_center_type),
    warehouse_id = COALESCE($5, warehouse_id),
    gl_account = COALESCE($6, gl_account),
    manager_id = COALESCE($7, manager_id),
    is_active = COALESCE($8, is_active),
    updated_at = NOW()
WHERE id = $1 AND company_id = $2
RETURNING id, company_id, department_id, code, name, cost_center_type, warehouse_id,
          gl_account, manager_id, is_active, created_at, updated_at;
