-- name: Objectives :many
-- With what was measured last. All of them, those of a status, or the one with an id.
SELECT o.id, o.name, COALESCE(o.description, '')::text AS description, o.metric_type, TRIM_SCALE(o.target_value::numeric)::text AS target, o.lower_is_better, COALESCE(o.unit, '')::text AS unit, o.frequency, o.status, o.start_date, o.end_date,
    o.owner_id, COALESCE(NULLIF(u.name, ''), u.email)::text AS owner, COALESCE(TRIM_SCALE(m.value::numeric)::text, '')::text AS latest, m.measurement_date AS latest_date,
    COALESCE(CASE WHEN o.lower_is_better THEN m.value <= o.target_value ELSE m.value >= o.target_value END, FALSE)::boolean AS met
FROM quality_objectives o JOIN users u ON u.id = o.owner_id
    LEFT JOIN LATERAL (SELECT x.value, x.measurement_date FROM quality_objective_measurements x WHERE x.objective_id = o.id ORDER BY x.measurement_date DESC, x.id DESC LIMIT 1) m ON TRUE
WHERE o.company_id = @company_id AND (@id::bigint = 0 OR o.id = @id::bigint) AND (@status::text = '' OR o.status = @status::text)
ORDER BY o.status, o.name, o.id LIMIT 500;

-- name: AddObjective :one
INSERT INTO quality_objectives (company_id, name, description, metric_type, target_value, lower_is_better, unit, frequency, owner_id, status, start_date, end_date)
VALUES (@company_id, @name, NULLIF(@description::text, ''), @metric_type, NULLIF(@target_value::text, '')::numeric, @lower_is_better, NULLIF(@unit::text, ''), @frequency, @owner_id, @status, @start_date, @end_date) RETURNING id;

-- name: ChangeObjective :execrows
UPDATE quality_objectives SET name = @name, description = NULLIF(@description::text, ''), metric_type = @metric_type, target_value = NULLIF(@target_value::text, '')::numeric, lower_is_better = @lower_is_better, unit = NULLIF(@unit::text, ''), frequency = @frequency,
    owner_id = @owner_id, status = @status, start_date = @start_date, end_date = @end_date, updated_at = NOW()
WHERE id = @id AND company_id = @company_id;

-- name: AddMeasurement :one
-- Of an objective that is still followed. A row for none is no objective of the company.
INSERT INTO quality_objective_measurements (objective_id, value, measurement_date, notes, recorded_by)
SELECT o.id, NULLIF(@value::text, '')::numeric, @measurement_date, NULLIF(@notes::text, ''), @recorded_by FROM quality_objectives o WHERE o.id = @objective_id AND o.company_id = @company_id AND o.status = 'ACTIVE' RETURNING id;

-- name: Measurements :many
SELECT m.id, TRIM_SCALE(m.value::numeric)::text AS value, m.measurement_date, COALESCE(m.notes, '')::text AS notes, COALESCE(NULLIF(u.name, ''), u.email)::text AS recorded_by,
    (CASE WHEN o.lower_is_better THEN m.value <= o.target_value ELSE m.value >= o.target_value END)::boolean AS met
FROM quality_objective_measurements m JOIN quality_objectives o ON o.id = m.objective_id JOIN users u ON u.id = m.recorded_by
WHERE m.objective_id = @objective_id AND o.company_id = @company_id ORDER BY m.measurement_date DESC, m.id DESC LIMIT 200;
