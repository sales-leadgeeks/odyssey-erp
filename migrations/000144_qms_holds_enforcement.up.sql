-- 000144: qms_holds becomes the single hold table (Batch C, C1).
--
-- Adds nullable product_id, warehouse_id and lot_id foreign keys, fixes the
-- legacy values the old producers wrote (status OPEN -> ACTIVE, module
-- MRP -> WORK_ORDER), backfills product_id for PRODUCT holds, and adds:
--   * CHECK status IN ('ACTIVE', 'RELEASED')
--   * CHECK reference_module <> 'PRODUCT' OR product_id IS NOT NULL, so a
--     PRODUCT hold can never be unenforceable
--   * partial indexes on the ACTIVE holds by reference and by product.
--
-- There is deliberately NO CHECK on reference_module: three producers write
-- it (MRP handler literals, outbox payloads, inspection results), and a CHECK
-- would turn an un-normalised producer into a dead-lettered event. The value
-- is normalised in Go (qms.NormaliseHoldModule in CreateQualityHold) and the
-- finder doc reports unknown modules instead.
--
-- Pre-check: before any change, the migration counts rows whose status is
-- outside OPEN/ACTIVE/RELEASED and PRODUCT holds whose reference_id is not a
-- product visible to the hold's company (products.company_id IS NULL or the
-- same company). If any exist it raises with the counts and applies nothing.
-- The finder queries are in docs/operations/qms-cmms-audit-data-checks.md,
-- section "QMS holds outside the 000144 constraints".
--
-- The data fixes are not reverted by the down migration.

DO $$
DECLARE
    total   bigint := 0;
    details text   := '';
    rec     record;
BEGIN
    FOR rec IN
        SELECT * FROM (VALUES
            ('qms_holds.status', (SELECT COUNT(*) FROM qms_holds WHERE status NOT IN ('OPEN', 'ACTIVE', 'RELEASED'))),
            ('qms_holds.product_reference', (
                SELECT COUNT(*) FROM qms_holds h
                WHERE h.reference_module = 'PRODUCT'
                  AND NOT EXISTS (
                      SELECT 1 FROM products p
                      WHERE p.id = h.reference_id
                        AND (p.company_id IS NULL OR p.company_id = h.company_id)
                  )))
        ) AS v(ref, n)
    LOOP
        IF rec.n > 0 THEN
            total   := total + rec.n;
            details := details || format('%s=%s ', rec.ref, rec.n);
        END IF;
    END LOOP;

    IF total > 0 THEN
        RAISE EXCEPTION 'qms: % rows violate the 000144 constraints, see docs/operations/qms-cmms-audit-data-checks.md section "QMS holds outside the 000144 constraints"', total
            USING DETAIL = trim(details);
    END IF;
END
$$;

ALTER TABLE qms_holds
    ADD COLUMN product_id   BIGINT REFERENCES products (id),
    ADD COLUMN warehouse_id BIGINT REFERENCES warehouses (id),
    ADD COLUMN lot_id       BIGINT REFERENCES inventory_lots (id);

DO $$
DECLARE
    n bigint;
BEGIN
    UPDATE qms_holds SET status = 'ACTIVE' WHERE status = 'OPEN';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms_holds: % rows status OPEN -> ACTIVE', n;

    UPDATE qms_holds SET reference_module = 'WORK_ORDER' WHERE reference_module = 'MRP';
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms_holds: % rows reference_module MRP -> WORK_ORDER', n;

    UPDATE qms_holds h
    SET product_id = h.reference_id
    FROM products p
    WHERE h.reference_module = 'PRODUCT'
      AND h.product_id IS NULL
      AND p.id = h.reference_id
      AND (p.company_id IS NULL OR p.company_id = h.company_id);
    GET DIAGNOSTICS n = ROW_COUNT;
    RAISE NOTICE 'qms_holds: % PRODUCT rows backfilled with product_id', n;
END
$$;

ALTER TABLE qms_holds
    ADD CONSTRAINT chk_qms_holds_status
        CHECK (status IN ('ACTIVE', 'RELEASED')),
    ADD CONSTRAINT chk_qms_holds_product_has_product_id
        CHECK (reference_module <> 'PRODUCT' OR product_id IS NOT NULL);

CREATE INDEX idx_qms_holds_active_ref
    ON qms_holds (company_id, reference_module, reference_id)
    WHERE status = 'ACTIVE';

CREATE INDEX idx_qms_holds_active_product
    ON qms_holds (company_id, product_id)
    WHERE status = 'ACTIVE';
