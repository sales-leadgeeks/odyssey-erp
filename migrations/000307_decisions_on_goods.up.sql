-- What became of goods that failed an inspection. Each row is about so many of them, in the base unit, and is never changed:
-- they are used as they are, scrapped, sent back to the supplier, made again at their step, or a count did not find them and
-- nobody expects them any more.
--
-- New tables only. Those that they refer to are locked against changes for a moment (SHARE ROW EXCLUSIVE). After 5 seconds
-- of waiting the migration gives up and has changed nothing; run "migrate force" with the version before and then the
-- migration again.
SET lock_timeout = '5s';
CREATE TABLE qms_goods_decisions (
    id              BIGSERIAL PRIMARY KEY,
    company_id      BIGINT NOT NULL,
    inspection_id   BIGINT NOT NULL,
    hold_id         BIGINT REFERENCES qms_holds(id), -- the part of the hold that the goods were on; none for pieces at a step
    decision        TEXT NOT NULL CHECK (decision IN ('USE_AS_IS', 'SCRAP', 'RETURN', 'REWORK', 'NOT_FOUND')),
    quantity        NUMERIC(14,4) NOT NULL CHECK (quantity > 0),
    warehouse_id    BIGINT REFERENCES warehouses(id),
    lot_number      TEXT NOT NULL DEFAULT '',
    reason          TEXT NOT NULL CHECK (BTRIM(reason) <> ''),
    decided_by      BIGINT NOT NULL REFERENCES users(id),
    decided_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    goods_return_id BIGINT REFERENCES goods_return_grns(id), -- by which they went back
    report_id       BIGINT, -- that took them from the good pieces of a step
    FOREIGN KEY (company_id, inspection_id) REFERENCES qms_inspections(company_id, id),
    FOREIGN KEY (report_id, company_id) REFERENCES mrp_operation_reports(id, company_id),
    CHECK ((decision = 'RETURN') = (goods_return_id IS NOT NULL)),
    CHECK (decision <> 'REWORK' OR report_id IS NOT NULL),
    CHECK (report_id IS NULL OR decision IN ('SCRAP', 'REWORK'))
);
SELECT keep_numbers_finite('qms_goods_decisions');
CREATE INDEX qms_goods_decisions_inspection ON qms_goods_decisions (company_id, inspection_id, id);
CREATE UNIQUE INDEX qms_goods_decisions_report ON qms_goods_decisions (report_id) WHERE report_id IS NOT NULL;

-- It moves stock and posts to the ledger, so it is a right of its own. Administrators get it. Give it to whoever decides:
-- until then nobody else lets failed goods go.
INSERT INTO permissions (name, description) VALUES ('qms.goods.decide', 'Decide what becomes of goods that failed an inspection') ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id FROM roles r CROSS JOIN permissions p WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator') AND p.name = 'qms.goods.decide' ON CONFLICT DO NOTHING;
RESET lock_timeout;
