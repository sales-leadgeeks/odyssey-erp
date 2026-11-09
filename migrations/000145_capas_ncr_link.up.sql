-- 000145: capas.ncr_id links a CAPA to the NCR it addresses (Batch C, C3).
--
-- Adds UNIQUE (company_id, id) on ncrs so a composite foreign key can pin
-- the NCR to the CAPA's company, adds the nullable capas.ncr_id, backfills
-- it from source_type = 'NCR' / source_id when that NCR belongs to the same
-- company, then adds the composite FK fk_capas_company_ncr and a partial
-- index on the linked rows. NULL ncr_id passes the FK.
--
-- CAPAs with source_type 'NCR' whose source_id points at another company's
-- NCR, or at no NCR at all, are left with ncr_id NULL; the backfill never
-- fails on them. The finder query is in
-- docs/operations/qms-cmms-audit-data-checks.md, section
-- "CAPAs whose NCR source does not resolve (000145)".
--
-- The down migration drops the FK, index, column and unique constraint; the
-- link values are lost with the column.

ALTER TABLE ncrs
    ADD CONSTRAINT uq_ncrs_company_id UNIQUE (company_id, id);

ALTER TABLE capas
    ADD COLUMN ncr_id BIGINT;

DO $$
DECLARE
    backfilled bigint;
BEGIN
    UPDATE capas c
    SET ncr_id = n.id
    FROM ncrs n
    WHERE c.source_type = 'NCR'
      AND c.source_id = n.id
      AND c.company_id = n.company_id
      AND c.ncr_id IS NULL;
    GET DIAGNOSTICS backfilled = ROW_COUNT;
    RAISE NOTICE 'capas: % rows backfilled with ncr_id from source_type NCR', backfilled;
END
$$;

ALTER TABLE capas
    ADD CONSTRAINT fk_capas_company_ncr
        FOREIGN KEY (company_id, ncr_id) REFERENCES ncrs (company_id, id);

CREATE INDEX idx_capas_ncr
    ON capas (company_id, ncr_id)
    WHERE ncr_id IS NOT NULL;
