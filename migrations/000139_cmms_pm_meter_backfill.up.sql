-- 000139: seed next_due_meter for existing METER_BASED PM schedules.
--
-- Before this release CreatePMSchedule left next_due_meter NULL for meter
-- schedules, so they were never due. The service now seeds it as the latest
-- reading of the schedule's meter type plus the frequency (the frequency
-- alone when the asset has no reading); this backfills active schedules with
-- the same rule. Data only, idempotent: a second run finds no NULL rows.
-- Schedules without a meter_reading_type are left as they are; the finder
-- query in docs/operations/qms-cmms-audit-data-checks.md lists them.
DO $$
DECLARE
    seeded  bigint;
    skipped bigint;
BEGIN
    UPDATE pm_schedules p
    SET next_due_meter = COALESCE((
            SELECT m.value
            FROM meter_readings m
            WHERE m.asset_id = p.asset_id
              AND m.reading_type = p.meter_reading_type
            ORDER BY m.reading_date DESC, m.id DESC
            LIMIT 1
        ), 0) + p.frequency_value,
        updated_at = NOW()
    WHERE p.frequency_type = 'METER_BASED'
      AND p.next_due_meter IS NULL
      AND p.active
      AND p.meter_reading_type IS NOT NULL;
    GET DIAGNOSTICS seeded = ROW_COUNT;

    SELECT COUNT(*) INTO skipped
    FROM pm_schedules
    WHERE frequency_type = 'METER_BASED'
      AND next_due_meter IS NULL
      AND active
      AND meter_reading_type IS NULL;

    RAISE NOTICE 'cmms: seeded next_due_meter on % meter-based PM schedules; % without meter_reading_type left unseeded (see docs/operations/qms-cmms-audit-data-checks.md)', seeded, skipped;
END
$$;
