-- 000141 down: drop the company foreign keys, then the ATE result index and
-- column. The backfilled company_id values are dropped with the column.

ALTER TABLE qms_lab_samples DROP CONSTRAINT IF EXISTS fk_qms_lab_samples_company;
ALTER TABLE qms_ate_integrations DROP CONSTRAINT IF EXISTS fk_qms_ate_integrations_company;
ALTER TABLE qms_spc_charts DROP CONSTRAINT IF EXISTS fk_qms_spc_charts_company;

DROP INDEX IF EXISTS idx_qms_ate_test_results_company_equipment_tested;
ALTER TABLE qms_ate_test_results DROP CONSTRAINT IF EXISTS fk_qms_ate_test_results_company;
ALTER TABLE qms_ate_test_results DROP COLUMN IF EXISTS company_id;
