-- The holds and inspections keep the names of their documents: earlier releases know them as well.
CREATE OR REPLACE FUNCTION lot_on_hold(lot BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT EXISTS (
        SELECT 1 FROM inventory_lots l JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id
        JOIN qms_holds h ON h.company_id = b.company_id AND h.status = 'ACTIVE' AND h.product_id = l.product_id AND COALESCE(h.warehouse_id, l.warehouse_id) = l.warehouse_id
        JOIN inventory_lots x ON x.id = h.lot_id AND x.product_id = l.product_id AND x.lot_number = l.lot_number
        WHERE l.id = lot);
$$;
DROP FUNCTION held_goods(BIGINT, BIGINT);
