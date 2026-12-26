-- name: EnsureForecastScenario :exec
-- A company that has a forecast has a scenario to make it for.
INSERT INTO forecast_scenarios (company_id, name)
SELECT c.id, 'Utama (Main)' FROM companies c WHERE c.id = $1 AND NOT EXISTS (SELECT 1 FROM forecast_scenarios s WHERE s.company_id = c.id)
ON CONFLICT DO NOTHING;

-- name: ListForecastScenarios :many
SELECT * FROM forecast_scenarios WHERE company_id = $1 ORDER BY id;

-- name: LockForecastScenario :one
-- Whether somebody is refreshing it already. A run that has said nothing for five minutes was broken off.
SELECT EXISTS (SELECT 1 FROM forecast_runs r WHERE r.company_id = s.company_id AND r.scenario_id = s.id AND r.status = 'PENDING' AND r.created_at > NOW() - INTERVAL '5 minutes') AS busy
FROM forecast_scenarios s WHERE s.id = $1 AND s.company_id = $2 FOR NO KEY UPDATE OF s;

-- name: CreateForecastRun :one
INSERT INTO forecast_runs (company_id, scenario_id, status, as_of, started_by, fx_snapshot)
VALUES (@company_id, @scenario_id, 'PENDING', @as_of, sqlc.narg(started_by), '{}')
RETURNING *;

-- name: CompleteForecastRun :execrows
UPDATE forecast_runs SET status = 'COMPLETED', completed_at = @completed_at, fx_snapshot = @fx_snapshot, remarks = @remarks, lowest = CAST(@lowest::text AS NUMERIC), lowest_on = @lowest_on
WHERE id = @id AND company_id = @company_id;

-- name: FailForecastRun :execrows
UPDATE forecast_runs SET status = 'INCOMPLETE', completed_at = @completed_at, error_details = @error_details
WHERE id = @id AND company_id = @company_id;

-- name: NoteForecastLow :exec
-- A forecast that falls below what the scenario allows stays in that state until one is above it again.
UPDATE forecast_scenarios SET
    warned_at = CASE WHEN CAST(@lowest::text AS NUMERIC) < warn_below AND below_since_run IS NOT NULL THEN warned_at END,
    below_since_run = CASE WHEN CAST(@lowest::text AS NUMERIC) < warn_below THEN COALESCE(below_since_run, @run_id::bigint) END
WHERE id = @id AND company_id = @company_id;

-- name: ForgetForecastRuns :exec
-- Of runs that are older than five weeks the last one of each week stays for two years, to compare it with what came.
DELETE FROM forecast_runs r WHERE r.company_id = $1 AND r.scenario_id = $2 AND r.as_of < CURRENT_DATE - 35
    AND (r.as_of < CURRENT_DATE - INTERVAL '2 years' OR r.status <> 'COMPLETED' OR EXISTS (SELECT 1 FROM forecast_runs l WHERE l.company_id = r.company_id AND l.scenario_id = r.scenario_id AND l.status = 'COMPLETED' AND l.id > r.id AND DATE_TRUNC('week', l.as_of) = DATE_TRUNC('week', r.as_of)));

-- name: SumUpForecastRuns :exec
-- Only the last run shows its lines. Those before it are compared with what came, by day and kind.
WITH old AS (
    UPDATE forecast_runs r SET summed = TRUE WHERE r.company_id = $1 AND r.scenario_id = $2 AND r.id < $3 AND NOT r.summed RETURNING r.id
), gone AS (
    DELETE FROM forecast_source_lines l USING old WHERE l.run_id = old.id
    RETURNING l.run_id, l.daily_bucket_id, l.source_type, l.amount, l.currency, l.expected_date, l.certainty
)
INSERT INTO forecast_source_lines (run_id, daily_bucket_id, source_type, source_ref, amount, currency, expected_date, certainty)
SELECT g.run_id, g.daily_bucket_id, g.source_type, 'sum', SUM(g.amount), g.currency, g.expected_date, g.certainty FROM gone g GROUP BY g.run_id, g.daily_bucket_id, g.source_type, g.currency, g.expected_date, g.certainty;

-- name: ForecastToWarnOf :one
-- The state of a scenario that nobody has been told about yet.
SELECT s.name, s.below_since_run::bigint AS run_id, c.base_currency, s.warn_below::text AS warn_below, r.lowest::text AS lowest, r.lowest_on
FROM forecast_scenarios s JOIN companies c ON c.id = s.company_id
    JOIN LATERAL (SELECT x.lowest, x.lowest_on FROM forecast_runs x WHERE x.company_id = s.company_id AND x.scenario_id = s.id AND x.status = 'COMPLETED' ORDER BY x.id DESC LIMIT 1) r ON TRUE
WHERE s.id = $1 AND s.company_id = $2 AND s.below_since_run IS NOT NULL AND s.warned_at IS NULL;

-- name: ForecastWarned :exec
UPDATE forecast_scenarios SET warned_at = NOW() WHERE id = @id AND company_id = @company_id AND below_since_run = @run_id::bigint;

-- name: ForecastManagers :many
-- Those who look after the forecast of a company.
SELECT DISTINCT u.id FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id = a.role_id JOIN permissions p ON p.id = rp.permission_id AND p.name = 'finance.forecast.manage'
    JOIN users u ON u.id = a.user_id AND u.is_active
WHERE a.company_id = $1 AND a.branch_id IS NULL AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())
ORDER BY u.id;

-- name: LatestCompleteForecastRun :one
SELECT * FROM forecast_runs WHERE company_id = $1 AND scenario_id = $2 AND status = 'COMPLETED' ORDER BY id DESC LIMIT 1;

-- name: ForecastScenarioList :many
SELECT s.id, s.name, COALESCE(s.warn_below::text, '')::text AS warn_below, s.updated_at, (SELECT COUNT(*) FROM forecast_adjustments a WHERE a.scenario_id = s.id)::int AS adjustments,
    r.completed_at, COALESCE(r.lowest::text, '')::text AS lowest, r.lowest_on
FROM forecast_scenarios s
    LEFT JOIN LATERAL (SELECT x.completed_at, x.lowest, x.lowest_on FROM forecast_runs x WHERE x.company_id = s.company_id AND x.scenario_id = s.id AND x.status = 'COMPLETED' ORDER BY x.id DESC LIMIT 1) r ON TRUE
WHERE s.company_id = $1 ORDER BY s.id;

-- name: AddForecastScenario :one
INSERT INTO forecast_scenarios (company_id, name) VALUES ($1, $2) RETURNING id;

-- name: CopyForecastAdjustments :exec
INSERT INTO forecast_adjustments (company_id, scenario_id, adjustment_type, description, amount, currency, expected_date, certainty, every, until)
SELECT a.company_id, @to_scenario::bigint, a.adjustment_type, a.description, a.amount, a.currency, a.expected_date, a.certainty, a.every, a.until
FROM forecast_adjustments a WHERE a.scenario_id = @from_scenario AND a.company_id = @company_id ORDER BY a.id;

-- name: ChangeForecastScenario :execrows
-- Another limit is another state: the next forecast tells people again.
UPDATE forecast_scenarios SET name = @name, warn_below = CAST(NULLIF(@warn_below::text, '') AS NUMERIC),
    below_since_run = CASE WHEN warn_below IS NOT DISTINCT FROM CAST(NULLIF(@warn_below::text, '') AS NUMERIC) THEN below_since_run END,
    warned_at = CASE WHEN warn_below IS NOT DISTINCT FROM CAST(NULLIF(@warn_below::text, '') AS NUMERIC) THEN warned_at END
WHERE id = @id AND company_id = @company_id;

-- name: RemoveForecastScenario :execrows
DELETE FROM forecast_scenarios WHERE id = $1 AND company_id = $2;

-- name: TouchForecastScenario :execrows
-- The last forecast does not know of a change to the adjustments.
UPDATE forecast_scenarios SET updated_at = NOW() WHERE id = $1 AND company_id = $2;

-- name: TouchForecastScenarios :exec
-- The same of what was said about a payment, which all of them read.
UPDATE forecast_scenarios SET updated_at = NOW() WHERE company_id = $1;

-- name: SayForecastPaymentRows :exec
-- That rows of statements are a payment, or that they are not.
INSERT INTO forecast_payment_rows (company_id, payment, bank_transaction_id, is_payment, dealt_with, label, currency, amount, day, said_by)
SELECT b.company_id, @payment, t.id, @is_payment, NOT (t.status = 'PENDING' AND t.gl_journal_id IS NULL), @label, b.currency, t.amount, t.date, @said_by::bigint
FROM bank_transactions t JOIN bank_accounts b ON b.id = t.bank_account_id WHERE b.company_id = @company_id AND t.id = ANY(@bank_transactions::uuid[])
ON CONFLICT (company_id, payment, bank_transaction_id) DO UPDATE SET is_payment = EXCLUDED.is_payment, dealt_with = EXCLUDED.dealt_with, said_by = EXCLUDED.said_by, said_at = NOW();

-- name: ForgetForecastPaymentRows :exec
DELETE FROM forecast_payment_rows WHERE company_id = @company_id AND payment = @payment AND bank_transaction_id = ANY(@bank_transactions::uuid[]);

-- name: ForecastAdjustmentList :many
SELECT id, description, amount::text AS amount, currency, expected_date, certainty, COALESCE(every, '')::text AS every, until
FROM forecast_adjustments WHERE scenario_id = $1 AND company_id = $2 ORDER BY expected_date, id;

-- name: ForecastAdjustmentByID :one
SELECT id, scenario_id, description, amount::text AS amount, currency, expected_date, certainty, COALESCE(every, '')::text AS every, until
FROM forecast_adjustments WHERE id = $1 AND company_id = $2;

-- name: AddForecastAdjustment :one
INSERT INTO forecast_adjustments (company_id, scenario_id, adjustment_type, description, amount, currency, expected_date, certainty, every, until)
VALUES (@company_id, @scenario_id, CASE WHEN @every::text = '' THEN 'MANUAL' ELSE 'RECURRING' END, @description, CAST(@amount::text AS NUMERIC), @currency, @expected_date, @certainty, NULLIF(@every::text, ''), @until)
RETURNING id;

-- name: ChangeForecastAdjustment :execrows
UPDATE forecast_adjustments SET adjustment_type = CASE WHEN @every::text = '' THEN 'MANUAL' ELSE 'RECURRING' END, description = @description, amount = CAST(@amount::text AS NUMERIC), currency = @currency,
    expected_date = @expected_date, certainty = @certainty, every = NULLIF(@every::text, ''), until = @until, updated_at = NOW()
WHERE id = @id AND company_id = @company_id;

-- name: RemoveForecastAdjustment :execrows
DELETE FROM forecast_adjustments WHERE id = $1 AND company_id = $2;

-- name: ForecastCurrencies :many
-- That of the company first, then those of its bank accounts.
SELECT x.currency::text AS currency FROM (
    SELECT c.base_currency AS currency, 0 AS place FROM companies c WHERE c.id = $1
    UNION ALL SELECT b.currency, 1 FROM bank_accounts b WHERE b.company_id = $1 AND b.is_active
) x GROUP BY x.currency ORDER BY MIN(x.place), x.currency;
