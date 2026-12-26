-- name: VarInsertRule :one
INSERT INTO variance_rules (company_id, name, comparison_type, base_period_id, compare_period_id, created_by, threshold_amount, threshold_percent)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
RETURNING id, company_id, name, comparison_type, base_period_id, compare_period_id, dimension_filters,
          threshold_amount, threshold_percent, is_active, created_by, created_at;

-- name: VarListRules :many
SELECT id, company_id, name, comparison_type, base_period_id, compare_period_id, dimension_filters,
       threshold_amount, threshold_percent, is_active, created_by, created_at
FROM variance_rules
WHERE company_id = @company_id
ORDER BY created_at DESC
LIMIT 100;

-- name: VarGetRule :one
SELECT id, company_id, name, comparison_type, base_period_id, compare_period_id, dimension_filters,
       threshold_amount, threshold_percent, is_active, created_by, created_at
FROM variance_rules WHERE company_id = @company_id AND id = @id;

-- name: InsertSnapshot :one
INSERT INTO variance_snapshots (rule_id, period_id, status, generated_by)
VALUES ($1,$2,'PENDING',$3)
RETURNING id, rule_id, period_id, status, generated_at, generated_by, error_message, payload, created_at, updated_at;

-- name: ListSnapshots :many
SELECT vs.id, vs.rule_id, vs.period_id, vs.status, vs.generated_at, vs.generated_by, vs.error_message, vs.payload,
       vs.created_at, vs.updated_at,
       vr.id, vr.company_id, vr.name, vr.comparison_type, vr.base_period_id, vr.compare_period_id, vr.dimension_filters,
       vr.threshold_amount, vr.threshold_percent, vr.is_active, vr.created_by, vr.created_at
FROM variance_snapshots vs
JOIN variance_rules vr ON vr.id = vs.rule_id
WHERE vr.company_id = @company_id
ORDER BY
  CASE WHEN @sort_by::text = 'created_at' AND @sort_dir::text = 'asc' THEN vs.created_at END ASC,
  CASE WHEN @sort_by::text = 'created_at' AND @sort_dir::text = 'desc' THEN vs.created_at END DESC,
  CASE WHEN @sort_by::text = 'status' AND @sort_dir::text = 'asc' THEN vs.status END ASC,
  CASE WHEN @sort_by::text = 'status' AND @sort_dir::text = 'desc' THEN vs.status END DESC,
  CASE WHEN @sort_by::text = 'period_id' AND @sort_dir::text = 'asc' THEN vs.period_id END ASC,
  CASE WHEN @sort_by::text = 'period_id' AND @sort_dir::text = 'desc' THEN vs.period_id END DESC,
  vs.created_at DESC -- Default
LIMIT @page_limit OFFSET @page_offset;

-- name: CountSnapshots :one
SELECT COUNT(*) FROM variance_snapshots vs JOIN variance_rules vr ON vr.id = vs.rule_id WHERE vr.company_id = @company_id;

-- name: GetSnapshot :one
SELECT vs.id, vs.rule_id, vs.period_id, vs.status, vs.generated_at, vs.generated_by, vs.error_message, vs.payload,
       vs.created_at, vs.updated_at,
       vr.id, vr.company_id, vr.name, vr.comparison_type, vr.base_period_id, vr.compare_period_id, vr.dimension_filters,
       vr.threshold_amount, vr.threshold_percent, vr.is_active, vr.created_by, vr.created_at
FROM variance_snapshots vs
JOIN variance_rules vr ON vr.id = vs.rule_id
WHERE vs.id = @id AND vr.company_id = @company_id;

-- name: CompanyOfSnapshot :one
-- Nothing but the company, for a task that an earlier release has queued without it.
SELECT c.id FROM companies c JOIN variance_rules vr ON vr.company_id = c.id JOIN variance_snapshots vs ON vs.rule_id = vr.id WHERE vs.id = @id;

-- name: VarUpdateStatus :exec
UPDATE variance_snapshots SET status = $2, updated_at = NOW() WHERE id = $1;

-- name: SavePayload :exec
UPDATE variance_snapshots
SET payload = $2,
    error_message = $3,
    updated_at = NOW(),
    generated_at = CASE WHEN $3::text IS NULL OR $3::text = '' THEN NOW() ELSE generated_at END
WHERE id = $1;

-- name: LoadPayload :one
SELECT payload FROM variance_snapshots WHERE id = $1;

-- name: AggregateBalances :many
SELECT acc.code, acc.name, SUM(jl.debit - jl.credit)::float8 AS amount
FROM journal_lines jl
JOIN journal_entries je ON je.id = jl.je_id AND je.status = 'POSTED'
JOIN accounts acc ON acc.id = jl.account_id
JOIN accounting_periods ap ON ap.id = $1
WHERE je.period_id = ap.period_id AND je.company_id = $2
GROUP BY acc.code, acc.name;

-- name: VarLoadAccountingPeriod :one
-- One of the months that VarListPeriods offers the company: its own, or one that it does not keep.
SELECT ap.id, ap.period_id, ap.name, ap.start_date, ap.end_date
FROM accounting_periods ap
WHERE ap.id = @id AND (ap.company_id = @company_id OR NOT EXISTS (
    SELECT 1 FROM accounting_periods own WHERE own.period_id = ap.period_id AND own.company_id = @company_id));

-- name: VarPeriodNames :many
-- The months that the rules of a company name, whoever keeps them.
SELECT DISTINCT ap.id, p.code::text AS name
FROM variance_rules r JOIN accounting_periods ap ON ap.id IN (r.base_period_id, r.compare_period_id) JOIN periods p ON p.id = ap.period_id
WHERE r.company_id = @company_id;

-- name: VarListPeriods :many
-- The months of a company, and those of the ledger that it does not keep, from whoever does. Amounts are
-- filtered by company when aggregated.
SELECT DISTINCT ON (ap.start_date, ap.period_id) ap.id, ap.period_id, p.code::text AS name, ap.start_date, ap.end_date
FROM accounting_periods ap JOIN periods p ON p.id = ap.period_id
ORDER BY ap.start_date DESC, ap.period_id, ap.company_id <> @company_id, ap.id
LIMIT 120;
