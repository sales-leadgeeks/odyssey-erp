-- name: LotsToTakeFrom :many
-- The lots of a product in a warehouse in the order in which goods leave: unexpired ones first,
-- then the one that expires first. Lots on hold come last. held is how much of a lot is.
SELECT l.id, l.lot_number, l.expiry_date, l.received_at, l.qty_on_hand, l.unit_cost, COALESCE(h.qty, 0)::numeric(14,4) AS held
FROM inventory_lots l LEFT JOIN held_lots(@warehouse_id, @product_id) h ON h.lot = l.lot_number
WHERE l.product_id = @product_id AND l.warehouse_id = @warehouse_id AND l.qty_on_hand > 0
ORDER BY h.lot IS NOT NULL, COALESCE(l.expiry_date < @today::date, FALSE), l.expiry_date NULLS LAST, l.received_at, l.id;

-- name: TakeFromLot :exec
UPDATE inventory_lots SET qty_on_hand = qty_on_hand - @qty, updated_at = NOW() WHERE id = @id;

-- name: AddToLot :one
-- A lot keeps its earlier expiry date: whoever typed another one can correct it on the page of lots.
INSERT INTO inventory_lots AS l (product_id, warehouse_id, lot_number, expiry_date, received_at, qty_on_hand, unit_cost, estimated)
VALUES (@product_id, @warehouse_id, @lot_number, @expiry_date, @received_at, @qty_on_hand, @unit_cost, @estimated)
ON CONFLICT (product_id, warehouse_id, lot_number) DO UPDATE SET
    qty_on_hand = l.qty_on_hand + EXCLUDED.qty_on_hand,
    expiry_date = LEAST(l.expiry_date, EXCLUDED.expiry_date),
    received_at = LEAST(l.received_at, EXCLUDED.received_at),
    estimated = l.estimated OR EXCLUDED.estimated,
    updated_at = NOW()
RETURNING id;

-- name: EstimateLots :exec
-- Nobody said which lot the goods came from, so all of them are an estimate until they are counted.
UPDATE inventory_lots SET estimated = TRUE, updated_at = NOW()
WHERE product_id = @product_id AND warehouse_id = @warehouse_id AND qty_on_hand > 0 AND NOT estimated;

-- name: LotsThatLeft :many
-- The lots that a movement took goods from, less what has come back to them, wherever in the company it arrived.
SELECT t.id AS tx_id, COALESCE(o.lot_number, '')::text AS lot_number, o.expiry_date, o.received_at, COALESCE(o.unit_cost, 0)::numeric(14,4) AS unit_cost,
    BOOL_OR(l.lot_assumed)::boolean AS assumed,
    (-SUM(l.qty) - COALESCE((SELECT SUM(bl.qty) FROM inventory_tx b JOIN inventory_tx_lines bl ON bl.tx_id = b.id LEFT JOIN inventory_lots r ON r.id = bl.lot_id
        WHERE b.returns_tx_id = t.id AND bl.product_id = @product_id AND COALESCE(r.lot_number, '') = COALESCE(o.lot_number, '')), 0))::numeric(14,4) AS qty
FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id = t.id LEFT JOIN inventory_lots o ON o.id = l.lot_id
WHERE t.code = @code AND l.product_id = @product_id AND t.company_id = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = @warehouse_id)
GROUP BY t.id, o.id
ORDER BY MIN(l.id);

-- name: ReceiveSerial :execrows
-- A piece that left can come back, to the company that had it.
INSERT INTO inventory_serials AS s (product_id, warehouse_id, lot_id, serial_number)
VALUES (@product_id, @warehouse_id, (SELECT id FROM inventory_lots WHERE product_id = @product_id AND warehouse_id = @warehouse_id AND lot_number = @lot_number::text), @serial_number)
ON CONFLICT (product_id, serial_number) DO UPDATE SET warehouse_id = EXCLUDED.warehouse_id, lot_id = EXCLUDED.lot_id, status = 'IN_STOCK', received_at = NOW(), left_tx_id = NULL, updated_at = NOW(),
    note = CONCAT_WS(' ', NULLIF(s.note, ''), (SELECT '← ' || t.code FROM inventory_tx t WHERE t.id = s.left_tx_id))
WHERE s.status IN ('SOLD', 'VOID') AND (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = s.warehouse_id)
    = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = EXCLUDED.warehouse_id);

-- name: ListLots :many
-- With a product also its empty lots.
SELECT l.id, l.product_id, p.sku, p.name AS product_name, w.name AS warehouse_name, l.lot_number, l.expiry_date, l.received_at, l.qty_on_hand, l.estimated,
    lot_on_hold(l.id)::boolean AS held
FROM inventory_lots l JOIN products p ON p.id = l.product_id JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND (l.product_id = @product_id::bigint OR @product_id::bigint = 0 AND l.qty_on_hand > 0)
    AND (@warehouse_id::bigint = 0 OR l.warehouse_id = @warehouse_id::bigint)
    AND (@search::text = '' OR POSITION(LOWER(@search::text) IN LOWER(l.lot_number || ' ' || p.sku || ' ' || p.name)) > 0)
    AND (sqlc.narg(until)::date IS NULL OR l.expiry_date <= sqlc.narg(until)::date)
ORDER BY l.expiry_date NULLS LAST, p.name, l.received_at, l.id
LIMIT 501;

-- name: StockAndTraces :many
-- Where the stock of a product with lots or serial numbers is not all in lots, or has more or
-- fewer serial numbers than pieces.
SELECT t.product_id, p.sku, p.name AS product_name, t.warehouse_id, w.name AS warehouse_name, t.qty::numeric(14,4) AS qty, t.lots::numeric(14,4) AS lots, t.serials, p.track_batch, p.track_serial
FROM (SELECT i.product_id, i.warehouse_id, i.qty,
        COALESCE((SELECT SUM(l.qty_on_hand) FROM inventory_lots l WHERE l.product_id = i.product_id AND l.warehouse_id = i.warehouse_id), 0) AS lots,
        (SELECT COUNT(*) FROM inventory_serials s WHERE s.product_id = i.product_id AND s.warehouse_id = i.warehouse_id AND s.status IN ('IN_STOCK', 'RESERVED')) AS serials
    FROM inventory_balances i) t
JOIN products p ON p.id = t.product_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND (@product_id::bigint = 0 OR t.product_id = @product_id::bigint) AND (@warehouse_id::bigint = 0 OR t.warehouse_id = @warehouse_id::bigint)
    AND (p.track_batch AND t.lots <> GREATEST(t.qty, 0) OR p.track_serial AND t.serials <> GREATEST(t.qty, 0))
ORDER BY p.name, w.name
LIMIT 501;

-- name: LotMovements :many
-- Where the goods of a lot came from and went, in all warehouses of the company.
SELECT t.id, t.code, t.tx_type, t.ref_module, t.note, t.posted_at, w.name AS warehouse_name, l.qty, COALESCE(o.lot_number, '')::text AS lot_number, l.lot_assumed,
    (l.qty < 0 AND t.tx_type <> 'TRANSFER' AND t.ref_module NOT LIKE 'MRP%')::boolean AS nameable
FROM inventory_tx_lines l JOIN inventory_tx t ON t.id = l.tx_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
LEFT JOIN inventory_lots o ON o.id = l.lot_id
WHERE b.company_id = @company_id AND l.product_id = @product_id AND (@lot_number::text = '' OR o.lot_number = @lot_number::text)
ORDER BY t.posted_at DESC, l.id DESC
LIMIT 200;

-- name: ListSerials :many
SELECT s.id, s.product_id, p.sku, p.name AS product_name, s.serial_number, s.status, s.note, w.name AS warehouse_name, COALESCE(o.lot_number, '')::text AS lot_number, COALESCE(t.code, '')::text AS left_with, s.received_at
FROM inventory_serials s JOIN products p ON p.id = s.product_id JOIN warehouses w ON w.id = s.warehouse_id JOIN branches b ON b.id = w.branch_id
LEFT JOIN inventory_lots o ON o.id = s.lot_id LEFT JOIN inventory_tx t ON t.id = s.left_tx_id
WHERE b.company_id = @company_id AND (@product_id::bigint = 0 OR s.product_id = @product_id::bigint) AND (@search::text = '' OR POSITION(LOWER(@search::text) IN LOWER(s.serial_number)) > 0)
ORDER BY s.status NOT IN ('IN_STOCK', 'RESERVED'), s.updated_at DESC, s.serial_number
LIMIT 501;

-- name: MovementsWithoutSerials :many
-- What left of a product with fewer serial numbers named than pieces. PiecesAway says the same of one movement.
SELECT * FROM (SELECT t.id, t.code, t.posted_at, t.note, (CASE WHEN x.quantity_shipped <= COALESCE(x.quantity_received, 0) + COALESCE(x.quantity_back, 0) + COALESCE(x.quantity_lost, 0) THEN COALESCE(x.quantity_lost, 0) ELSE -SUM(l.qty) END)::numeric(14,4) AS qty, (SELECT COUNT(*) FROM inventory_serials s WHERE s.left_tx_id = t.id) AS named
    FROM inventory_tx_lines l JOIN inventory_tx t ON t.id = l.tx_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
    LEFT JOIN transfer_order_lines x ON x.id = CASE WHEN t.ref_module = 'TRANSFER_ORDER' AND t.code LIKE 'TO-%-OUT' THEN SPLIT_PART(t.code, '-', 2)::bigint END AND x.company_id = b.company_id
    WHERE b.company_id = @company_id AND l.product_id = @product_id AND l.qty < 0 AND t.tx_type <> 'TRANSFER'
    GROUP BY t.id, x.id) m
WHERE m.named < m.qty
ORDER BY m.posted_at DESC
LIMIT 200;

-- name: LotToCount :one
-- Read once to know which balance to lock, and again under that lock.
SELECT l.product_id, l.warehouse_id, l.lot_number, l.qty_on_hand, l.expiry_date,
    (SELECT COALESCE(SUM(o.qty_on_hand), 0) FROM inventory_lots o WHERE o.product_id = l.product_id AND o.warehouse_id = l.warehouse_id AND o.id <> l.id)::numeric(14,4) AS others
FROM inventory_lots l JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE l.id = @id AND b.company_id = @company_id;

-- name: CountLot :exec
-- Whoever only corrects the expiry date has not counted anything.
UPDATE inventory_lots SET qty_on_hand = @qty, expiry_date = @expiry_date, estimated = estimated AND qty_on_hand = @qty AND expiry_date IS DISTINCT FROM @expiry_date,
    counted_at = CASE WHEN qty_on_hand = @qty AND expiry_date IS DISTINCT FROM @expiry_date THEN counted_at ELSE clock_timestamp() END, updated_at = NOW() WHERE id = @id;

-- name: LockSerials :many
SELECT s.id, s.serial_number, s.status FROM inventory_serials s JOIN warehouses w ON w.id = s.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE s.id = ANY(@ids::bigint[]) AND s.product_id = @product_id AND b.company_id = @company_id
ORDER BY s.id FOR UPDATE OF s;

-- name: LockMovementOfSerials :one
-- A movement that pieces left with. Locked, so that two people cannot name more pieces than left.
SELECT t.warehouse_id, t.ref_module FROM inventory_tx t JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE t.id = @id AND b.company_id = @company_id AND t.tx_type <> 'TRANSFER'
FOR UPDATE OF t;

-- name: PiecesAway :one
-- How many pieces of a product a movement took away, asked under the lock on it. Those of a transfer order are away
-- until all of them have arrived in the other warehouse or come back; then only what was lost still is. The company is that of the
-- warehouse, because movements of an earlier release may not have one.
SELECT COALESCE((SELECT CASE WHEN x.quantity_shipped <= COALESCE(x.quantity_received, 0) + COALESCE(x.quantity_back, 0) + COALESCE(x.quantity_lost, 0) THEN COALESCE(x.quantity_lost, 0) ELSE -SUM(l.qty) END FROM inventory_tx_lines l JOIN inventory_tx t ON t.id = l.tx_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
    LEFT JOIN transfer_order_lines x ON x.id = CASE WHEN t.ref_module = 'TRANSFER_ORDER' AND t.code LIKE 'TO-%-OUT' THEN SPLIT_PART(t.code, '-', 2)::bigint END AND x.company_id = b.company_id
    WHERE t.id = @id AND b.company_id = @company_id AND l.product_id = @product_id AND l.qty < 0 GROUP BY x.id), 0)::numeric(14,4) AS qty;

-- name: SerialsNamedFor :one
SELECT COUNT(*) FROM inventory_serials WHERE left_tx_id = @tx_id;

-- name: SerialsLeft :exec
UPDATE inventory_serials SET status = @status, left_tx_id = sqlc.narg(left_tx_id), warehouse_id = COALESCE(sqlc.narg(warehouse_id), warehouse_id), note = @note, updated_at = NOW()
WHERE id = ANY(@ids::bigint[]);

-- name: SerialsFound :exec
UPDATE inventory_serials s SET status = 'IN_STOCK', left_tx_id = NULL, warehouse_id = @warehouse_id, note = @note, updated_at = NOW(),
    lot_id = (SELECT n.id FROM inventory_lots n JOIN inventory_lots o ON o.id = s.lot_id AND n.product_id = o.product_id AND n.lot_number = o.lot_number WHERE n.warehouse_id = @warehouse_id)
WHERE s.id = ANY(@ids::bigint[]);

-- name: LockMovementByCode :exec
-- Whoever names pieces for a movement holds it, too.
SELECT 1 FROM inventory_tx WHERE code = @code AND company_id = @company_id::bigint FOR UPDATE;

-- name: PiecesArrive :exec
-- Pieces that somebody named for a movement are where all its goods have arrived.
UPDATE inventory_serials s SET status = 'IN_STOCK', left_tx_id = NULL, warehouse_id = @warehouse_id, note = '', updated_at = NOW(),
    lot_id = (SELECT n.id FROM inventory_lots n JOIN inventory_lots o ON o.id = s.lot_id AND n.product_id = o.product_id AND n.lot_number = o.lot_number WHERE n.warehouse_id = @warehouse_id)
FROM inventory_tx t WHERE t.id = s.left_tx_id AND t.code = @code AND t.company_id = @company_id::bigint AND s.product_id = @product_id;

-- name: MovementsToTrace :many
-- Movements that took goods of a product with lots or serial numbers away, by their codes or an id. Transfers take their
-- lots along, and material of production belongs to its order.
SELECT t.id, t.code, t.ref_module, t.note, t.posted_at, t.warehouse_id::bigint AS warehouse_id, w.name AS warehouse_name, p.id AS product_id, p.sku, p.name AS product_name, p.track_batch, p.track_serial,
    (-SUM(l.qty))::numeric(14,4) AS qty, EXISTS (SELECT 1 FROM inventory_tx b WHERE b.returns_tx_id = t.id)::boolean AS returned
FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id = t.id JOIN products p ON p.id = l.product_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND (t.id = @id::bigint OR t.code = ANY(@codes::text[])) AND t.tx_type <> 'TRANSFER' AND t.ref_module NOT LIKE 'MRP%' AND l.qty < 0 AND (p.track_batch OR p.track_serial OR l.lot_id IS NOT NULL)
GROUP BY t.id, w.id, p.id
ORDER BY t.id;

-- name: LotsOfMovements :many
-- What movements took from which lots, and from none.
SELECT l.tx_id, COALESCE(o.id, 0)::bigint AS lot_id, COALESCE(o.lot_number, '')::text AS lot_number, o.expiry_date, (-SUM(l.qty))::numeric(14,4) AS qty, BOOL_OR(l.lot_assumed)::boolean AS assumed,
    COALESCE(o.expiry_date < t.posted_at::date, FALSE)::boolean AS expired
FROM inventory_tx_lines l JOIN inventory_tx t ON t.id = l.tx_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id LEFT JOIN inventory_lots o ON o.id = l.lot_id
WHERE b.company_id = @company_id AND l.tx_id = ANY(@ids::bigint[]) AND l.qty < 0
GROUP BY l.tx_id, o.id, t.id
ORDER BY l.tx_id, MIN(l.id);

-- name: PiecesOfMovements :many
SELECT s.left_tx_id::bigint AS tx_id, s.serial_number
FROM inventory_serials s JOIN warehouses w ON w.id = s.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND s.left_tx_id = ANY(@ids::bigint[])
ORDER BY s.left_tx_id, s.serial_number;

-- name: LotsInWarehouse :many
-- Every lot of a product in a warehouse, also those that are empty now.
SELECT l.id, l.lot_number, l.expiry_date, l.qty_on_hand, l.received_at, l.counted_at, lot_on_hold(l.id)::boolean AS held
FROM inventory_lots l JOIN warehouses w ON w.id = l.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND l.warehouse_id = @warehouse_id AND l.product_id = @product_id
ORDER BY l.expiry_date NULLS LAST, l.received_at, l.id;

-- name: LockMovement :one
SELECT t.id FROM inventory_tx t JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE t.id = @id AND b.company_id = @company_id
FOR UPDATE OF t;

-- name: MovementCameBack :one
-- Asked after the lock: what waited for it sees what was committed meanwhile.
SELECT EXISTS (SELECT 1 FROM inventory_tx b JOIN inventory_tx t ON t.id = b.returns_tx_id JOIN warehouses w ON w.id = t.warehouse_id JOIN branches h ON h.id = w.branch_id
    WHERE t.id = @id AND h.company_id = @company_id)::boolean;

-- name: HoldMovements :exec
-- Goods come back to the lots that they left from. Until they are there nobody names others, and nobody else brings the
-- same goods back.
SELECT 1 FROM inventory_tx WHERE code = ANY(@codes::text[])
    AND company_id = ANY(SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = ANY(@warehouse_ids::bigint[])) ORDER BY id FOR NO KEY UPDATE;

-- name: RefusesExpiredLots :one
SELECT c.refuse_expired_lots FROM companies c WHERE c.id = (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = @warehouse_id);

-- name: LotsAboutToExpire :many
-- Lots with stock, or with goods on their way to another warehouse, that expire within the days that their company chose,
-- and that nobody was told about with this date.
SELECT c.id AS company_id, l.id, l.lot_number, l.expiry_date, l.qty_on_hand, p.name AS product_name, w.name AS warehouse_name
FROM companies c JOIN branches b ON b.company_id = c.id JOIN warehouses w ON w.branch_id = b.id JOIN inventory_lots l ON l.warehouse_id = w.id JOIN products p ON p.id = l.product_id
WHERE c.expiry_notice_days IS NOT NULL AND (l.qty_on_hand > 0 OR EXISTS (SELECT 1 FROM v_goods_in_transit g JOIN inventory_tx t ON t.code = 'TO-' || g.line_id || '-OUT' AND t.company_id = g.company_id
        JOIN inventory_tx_lines m ON m.tx_id = t.id WHERE g.company_id = c.id AND m.lot_id = l.id))
    AND l.expiry_date - c.expiry_notice_days <= @today::date AND l.expiry_told IS DISTINCT FROM l.expiry_date
ORDER BY c.id, l.expiry_date, l.id;

-- name: ToldAboutLots :exec
UPDATE inventory_lots SET expiry_told = expiry_date WHERE id = ANY(@ids::bigint[]);

-- name: MoveLineToLot :exec
-- One more line of a movement, from a lot or from none, like the others that it has.
INSERT INTO inventory_tx_lines (tx_id, product_id, qty, unit_cost, src_warehouse_id, dst_warehouse_id, lot_id, lot_assumed)
SELECT l.tx_id, l.product_id, @qty, l.unit_cost, l.src_warehouse_id, l.dst_warehouse_id, NULLIF(@lot_id::bigint, 0), FALSE
FROM inventory_tx_lines l WHERE l.tx_id = @tx_id AND l.product_id = @product_id AND l.qty < 0 ORDER BY l.id LIMIT 1;

-- name: DropLines :exec
DELETE FROM inventory_tx_lines WHERE id = ANY(@ids::bigint[]);

-- name: LinesThatLeft :many
SELECT l.id, COALESCE(l.lot_id, 0)::bigint AS lot_id, l.qty FROM inventory_tx_lines l WHERE l.tx_id = @tx_id AND l.product_id = @product_id AND l.qty < 0 ORDER BY l.id;

-- name: SerialsByNumber :many
SELECT s.id, s.serial_number FROM inventory_serials s JOIN warehouses w ON w.id = s.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE b.company_id = @company_id AND s.product_id = @product_id AND s.serial_number = ANY(@numbers::text[]) AND s.status IN ('IN_STOCK', 'RESERVED');

-- name: MovementByCode :one
SELECT t.id FROM inventory_tx t JOIN warehouses w ON w.id = t.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE t.code = @code AND b.company_id = @company_id;
