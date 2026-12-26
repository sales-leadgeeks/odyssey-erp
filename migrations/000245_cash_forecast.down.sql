ALTER TABLE finance_automation_settings DROP COLUMN contributions_due_day, DROP COLUMN withheld_tax_due_day, DROP COLUMN vat_due_day, DROP COLUMN forecast_overdue_days;
DROP TABLE forecast_payment_answers;

DROP INDEX idx_forecast_adjustments_scenario;
ALTER TABLE forecast_adjustments
    DROP CONSTRAINT forecast_adjustments_until_check, DROP CONSTRAINT forecast_adjustments_amount_check, DROP CONSTRAINT forecast_adjustments_scenario_fkey,
    DROP COLUMN until, DROP COLUMN every, DROP COLUMN certainty,
    ADD CONSTRAINT forecast_adjustments_scenario_id_fkey FOREIGN KEY (scenario_id) REFERENCES forecast_scenarios (id);

ALTER TABLE forecast_source_lines DROP COLUMN note, DROP COLUMN due_on, DROP COLUMN label;
DROP INDEX uq_forecast_daily_buckets;
ALTER TABLE forecast_daily_buckets DROP COLUMN probable_outflow, DROP COLUMN probable_inflow;

DROP INDEX idx_forecast_runs_scenario;
ALTER TABLE forecast_runs
    DROP CONSTRAINT forecast_runs_status_check, DROP CONSTRAINT forecast_runs_scenario_fkey,
    DROP COLUMN summed, DROP COLUMN remarks, DROP COLUMN lowest_on, DROP COLUMN lowest, DROP COLUMN started_by, DROP COLUMN as_of,
    ADD CONSTRAINT forecast_runs_scenario_id_fkey FOREIGN KEY (scenario_id) REFERENCES forecast_scenarios (id);
DROP INDEX idx_forecast_source_lines_run;
DROP INDEX idx_forecast_source_lines_bucket;

DROP INDEX forecast_scenarios_name_company_key;
ALTER TABLE forecast_scenarios
    DROP CONSTRAINT forecast_scenarios_company_key, DROP CONSTRAINT forecast_scenarios_company_fkey,
    DROP COLUMN warned_at, DROP COLUMN below_since_run, DROP COLUMN warn_below,
    ALTER COLUMN policy_version DROP DEFAULT;
SELECT keep_numbers_finite('forecast_daily_buckets');
