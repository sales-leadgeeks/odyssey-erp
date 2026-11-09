-- 000145 down: drop the FK, index, column and unique constraint 000145 added.
-- capas.ncr_id values are lost with the column; source_type/source_id are
-- untouched, so re-running the up migration restores the same backfill.

ALTER TABLE capas
    DROP CONSTRAINT IF EXISTS fk_capas_company_ncr;

DROP INDEX IF EXISTS idx_capas_ncr;

ALTER TABLE capas
    DROP COLUMN IF EXISTS ncr_id;

ALTER TABLE ncrs
    DROP CONSTRAINT IF EXISTS uq_ncrs_company_id;
