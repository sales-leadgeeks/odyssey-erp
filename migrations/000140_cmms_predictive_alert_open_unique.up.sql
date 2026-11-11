-- 000140: at most one open predictive alert per (company, asset, sensor, model).
--
-- EvaluatePredictiveAlerts[Batch] skipped sensors with an open alert through a
-- NOT EXISTS read and then inserted, so two concurrent evaluations could both
-- insert an alert for the same sensor and model. This resolves the existing
-- duplicates, keeping the oldest open alert of each group, and adds a partial
-- unique index that the insert now targets with ON CONFLICT DO NOTHING.
--
-- Plain columns, no COALESCE: sensor_id and model_id are ON DELETE SET NULL,
-- and alerts whose sensor or model was deleted must not collide. Every alert
-- the service creates sets both ids, so the index covers all of them.
-- The duplicate finder query is in docs/operations/qms-cmms-audit-data-checks.md.
DO $$
DECLARE
    resolved bigint;
BEGIN
    -- Resolve duplicate OPEN alerts, keeping the oldest per (company, asset, sensor, model).
    UPDATE cmms_predictive_alerts a
    SET resolved_at = NOW()
    WHERE a.resolved_at IS NULL
      AND a.sensor_id IS NOT NULL AND a.model_id IS NOT NULL
      AND a.id <> (
          SELECT MIN(b.id) FROM cmms_predictive_alerts b
          WHERE b.resolved_at IS NULL
            AND b.company_id = a.company_id AND b.asset_id = a.asset_id
            AND b.sensor_id = a.sensor_id AND b.model_id = a.model_id
      );
    GET DIAGNOSTICS resolved = ROW_COUNT;

    RAISE NOTICE 'cmms: resolved % duplicate open predictive alerts (see docs/operations/qms-cmms-audit-data-checks.md)', resolved;
END
$$;

CREATE UNIQUE INDEX uq_cmms_predictive_alert_open
    ON cmms_predictive_alerts (company_id, asset_id, sensor_id, model_id)
    WHERE resolved_at IS NULL AND sensor_id IS NOT NULL AND model_id IS NOT NULL;
