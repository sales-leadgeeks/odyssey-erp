-- What a company does about lots that expire, and what a count and a quality hold say about a lot.
--
-- Nothing changes for existing companies: goods of expired lots still leave with a warning, and nobody gets a notice
-- until somebody asks for it on the form of the company. No data has to be checked first. The new columns have constant
-- defaults or none, so the tables are locked for a moment only.
ALTER TABLE companies
    ADD COLUMN refuse_expired_lots BOOLEAN NOT NULL DEFAULT FALSE,
    ADD COLUMN expiry_notice_days INTEGER CHECK (expiry_notice_days BETWEEN 1 AND 365);

-- counted_at: a count says what is in the lot, whatever left before it. expiry_told: the expiry date that people have
-- had a notice about.
ALTER TABLE inventory_lots
    ADD COLUMN counted_at TIMESTAMPTZ,
    ADD COLUMN expiry_told DATE;

-- A lot has a row in every warehouse where it is. A hold names one of them, and means the lot wherever it is, unless it
-- names a warehouse as well.
CREATE FUNCTION lot_on_hold(lot BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM inventory_lots l JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id
        JOIN qms_holds h ON h.company_id = b.company_id AND h.status = 'ACTIVE' AND h.product_id = l.product_id AND COALESCE(h.warehouse_id, l.warehouse_id) = l.warehouse_id
        JOIN inventory_lots x ON x.id = h.lot_id AND x.product_id = l.product_id AND x.lot_number = l.lot_number
        WHERE l.id = lot);
$$;
