-- name: ShopSettings :one
SELECT s.*, s.tolerance::text AS allowed, COALESCE(p.sku, '')::text AS shipping_sku FROM marketplace_settings s LEFT JOIN products p ON p.id = s.shipping_product_id
WHERE s.connection_id = @connection_id AND s.company_id = @company_id;

-- name: OpenShopSettings :exec
-- With every switch off.
INSERT INTO marketplace_settings (connection_id, company_id)
SELECT c.id, c.company_id FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id) DO NOTHING;

-- name: OpenAllShopSettings :exec
-- Also those of shops of which nothing has arrived yet that can be read: somebody has to be told that.
INSERT INTO marketplace_settings (connection_id, company_id)
SELECT c.id, c.company_id FROM connector_connections c WHERE c.type = 'marketplace' AND NOT EXISTS (SELECT 1 FROM marketplace_settings s WHERE s.connection_id = c.id)
ON CONFLICT (connection_id) DO NOTHING;

-- name: ShopsBefore :many
-- Other connections of the company that have taken orders over, or are the first to do so. If they lead to the same shop, its
-- orders would come twice. Of two that have taken some over, the first goes on.
SELECT o.connection_id FROM marketplace_settings o JOIN marketplace_settings mine ON mine.connection_id = @connection_id AND mine.company_id = o.company_id
CROSS JOIN LATERAL (SELECT EXISTS (SELECT 1 FROM marketplace_orders t WHERE t.connection_id = o.connection_id AND t.sales_order_id IS NOT NULL) AS theirs,
	EXISTS (SELECT 1 FROM marketplace_orders t WHERE t.connection_id = mine.connection_id AND t.sales_order_id IS NOT NULL) AS ours) taken
WHERE o.company_id = @company_id AND o.connection_id <> mine.connection_id
	AND (taken.theirs AND NOT taken.ours OR (taken.theirs = taken.ours) AND (taken.theirs OR o.import_orders) AND o.connection_id < mine.connection_id)
ORDER BY taken.theirs DESC, o.connection_id;

-- name: LockShopSettings :one
SELECT * FROM marketplace_settings WHERE connection_id = @connection_id AND company_id = @company_id FOR UPDATE;

-- name: SaveShopSettings :exec
-- What has failed before is tried again at once.
UPDATE marketplace_settings SET import_orders = @import_orders, import_from = sqlc.narg(import_from), tolerance = (@tolerance::text)::numeric, shipping_product_id = sqlc.narg(shipping_product_id),
	send_shipments = @send_shipments, tell_customers = @tell_customers, send_stock = @send_stock, location_id = @location_id, keep_back = @keep_back,
	failures = 0, paused_until = NULL, trouble = '', updated_at = NOW()
WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: ResumeShop :execrows
UPDATE marketplace_settings SET failures = 0, paused_until = NULL, updated_at = NOW() WHERE connection_id = @connection_id AND company_id = @company_id AND paused_until > NOW();

-- name: ShopsToWorkFor :many
-- Those that work and are not left alone, whoever has waited longest first.
SELECT s.connection_id, s.company_id FROM marketplace_settings s JOIN connector_connections c ON c.id = s.connection_id AND c.company_id = s.company_id
WHERE c.status = 'healthy' AND (s.paused_until IS NULL OR s.paused_until <= NOW()) AND (s.busy_until IS NULL OR s.busy_until <= NOW())
ORDER BY s.ran_at NULLS FIRST, s.connection_id LIMIT 500;

-- name: TakeShop :one
-- One worker at a time. One that stops without a word has it for no longer than it may take.
UPDATE marketplace_settings SET busy_until = NOW() + INTERVAL '1 second' * @seconds::float8 WHERE connection_id = @connection_id AND company_id = @company_id AND (busy_until IS NULL OR busy_until <= NOW()) RETURNING busy_until;

-- name: ReturnShop :exec
UPDATE marketplace_settings SET busy_until = NULL WHERE connection_id = @connection_id AND company_id = @company_id AND busy_until = @until;

-- name: ShopRan :exec
-- pause is how long to leave the shop alone at least, in seconds; each failure in a row doubles it, up to an hour.
UPDATE marketplace_settings SET ran_at = NOW(), trouble = @trouble::text, failures = CASE WHEN @failed::boolean THEN failures + 1 ELSE 0 END,
	paused_until = CASE WHEN @failed THEN NOW() + GREATEST(LEAST(INTERVAL '1 minute' * (2 ^ LEAST(failures + 1, 10)), INTERVAL '1 hour'), INTERVAL '1 second' * @pause::float8) END
WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: InsertShopOrder :one
INSERT INTO marketplace_orders (company_id, connection_id, remote_id, name, ordered_at, remote_updated_at, cancelled_at, currency, total, snapshot, contact, state, problem)
SELECT c.company_id, c.id, @remote_id, @name, @ordered_at, @remote_updated_at, sqlc.narg(cancelled_at), @currency, (@total::text)::numeric, @snapshot, @contact, @state, @problem
FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id, remote_id) DO NOTHING RETURNING id;

-- name: LockShopOrder :one
SELECT * FROM marketplace_orders WHERE connection_id = @connection_id AND company_id = @company_id AND remote_id = @remote_id FOR UPDATE;

-- name: UpdateShopOrder :exec
UPDATE marketplace_orders SET name = @name, ordered_at = @ordered_at, remote_updated_at = @remote_updated_at, cancelled_at = sqlc.narg(cancelled_at), currency = @currency, total = (@total::text)::numeric,
	snapshot = @snapshot, contact = @contact, state = @state, problem = @problem, reviewed_at = sqlc.narg(reviewed_at), failures = 0, trouble = '', next_attempt_at = NOW(), updated_at = NOW()
WHERE id = @id AND company_id = @company_id;

-- name: ShopOrder :one
SELECT * FROM marketplace_orders WHERE id = @id AND company_id = @company_id;

-- name: ShopOrdersToImport :many
SELECT o.id FROM marketplace_orders o JOIN marketplace_settings s ON s.connection_id = o.connection_id AND s.company_id = o.company_id
WHERE o.connection_id = @connection_id AND o.company_id = @company_id AND s.import_orders AND o.state = 'WAITING' AND o.sales_order_id IS NULL AND o.next_attempt_at <= NOW()
	AND (o.wanted OR o.ordered_at >= s.import_from)
ORDER BY o.failures, o.ordered_at, o.id LIMIT 200; -- those that have failed do not keep the others waiting

-- name: ShopOrderImported :execrows
-- In the transaction that makes the sales order. Whatever has changed at the shop meanwhile is reviewed next; if it was
-- cancelled there, or left out here, there is to be no sales order.
UPDATE marketplace_orders SET state = 'IMPORTED', sales_order_id = @sales_order_id::bigint, settled = @settled, reviewed_at = sqlc.narg(seen)::timestamptz,
	problem = '', failures = 0, trouble = '', next_attempt_at = NOW(), updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND state = 'WAITING' AND sales_order_id IS NULL AND cancelled_at IS NULL;

-- name: ShopOrderDecided :execrows
-- Nothing was made of an order that was waiting: it has a problem, or is left out.
UPDATE marketplace_orders SET state = @state, problem = @problem, failures = 0, trouble = '', updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND state = 'WAITING' AND sales_order_id IS NULL;

-- name: ShopOrderTrouble :exec
-- It is tried again after 2, 4, 8 minutes and so on, six hours at most.
UPDATE marketplace_orders SET failures = failures + 1, trouble = @trouble, next_attempt_at = NOW() + LEAST(INTERVAL '1 minute' * (2 ^ LEAST(failures + 1, 10)), INTERVAL '6 hours')
WHERE id = @id AND company_id = @company_id;

-- name: ShopOrdersToReview :many
SELECT * FROM marketplace_orders
WHERE connection_id = @connection_id AND company_id = @company_id AND sales_order_id IS NOT NULL AND reviewed_at IS DISTINCT FROM remote_updated_at AND next_attempt_at <= NOW()
ORDER BY failures, id LIMIT 200;

-- name: ShopOrderReviewed :exec
-- As it was when it was looked at: a cancellation can arrive with an older time than what is known.
UPDATE marketplace_orders SET reviewed_at = remote_updated_at, state = @state, problem = @problem, settled = COALESCE(sqlc.narg(settled), settled), updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND remote_updated_at = @seen AND (cancelled_at IS NOT NULL) = @cancelled::boolean;

-- name: SalesOrderOfShop :one
-- What somebody has to know before it is cancelled.
SELECT o.status::text AS status, EXISTS (SELECT 1 FROM ar_invoices i WHERE i.so_id = o.id AND i.status <> 'VOID')::boolean AS invoiced
FROM sales_orders o WHERE o.id = @id AND o.company_id = @company_id;

-- name: ShopOrdersToShip :many
-- Those with a delivery on its way, or arrived, that the shop does not know of.
SELECT o.id FROM marketplace_orders o
WHERE o.connection_id = @connection_id AND o.company_id = @company_id AND o.sales_order_id IS NOT NULL AND o.cancelled_at IS NULL AND o.next_attempt_at <= NOW()
	AND EXISTS (SELECT 1 FROM delivery_orders d WHERE d.sales_order_id = o.sales_order_id AND d.company_id = o.company_id AND d.status IN ('IN_TRANSIT', 'DELIVERED')
		AND NOT EXISTS (SELECT 1 FROM marketplace_shipments t WHERE t.order_id = o.id AND t.delivery_order_id = d.id))
ORDER BY o.failures, o.next_attempt_at, o.id LIMIT 200;

-- name: ShippedHere :many
-- Everything of a sales order that is on its way or has arrived, the first delivery first.
SELECT d.id, d.doc_number, COALESCE(d.tracking_number, '')::text AS tracking_number, l.product_id, p.sku, FLOOR(SUM(l.quantity_to_deliver))::bigint AS quantity,
	EXISTS (SELECT 1 FROM marketplace_shipments t WHERE t.delivery_order_id = d.id AND t.company_id = d.company_id)::boolean AS told
FROM delivery_orders d JOIN delivery_order_lines l ON l.delivery_order_id = d.id JOIN products p ON p.id = l.product_id
WHERE d.sales_order_id = @sales_order_id AND d.company_id = @company_id AND d.status IN ('IN_TRANSIT', 'DELIVERED')
GROUP BY d.id, l.product_id, p.sku ORDER BY d.id, p.sku;

-- name: ShopKnowsDeliveries :exec
-- With delivery 0 all that are on their way or have arrived.
INSERT INTO marketplace_shipments (order_id, company_id, delivery_order_id)
SELECT o.id, o.company_id, d.id FROM marketplace_orders o JOIN delivery_orders d ON d.sales_order_id = o.sales_order_id AND d.company_id = o.company_id AND d.status IN ('IN_TRANSIT', 'DELIVERED')
WHERE o.id = @order_id AND o.company_id = @company_id AND (@delivery_order_id::bigint = 0 OR d.id = @delivery_order_id)
ON CONFLICT DO NOTHING;

-- name: ShopOrderWorked :one
-- The shop has taken what it was told, or somebody says that it knows.
UPDATE marketplace_orders SET failures = 0, trouble = '', next_attempt_at = NOW(), updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND sales_order_id IS NOT NULL AND (trouble <> '' OR NOT @only_trouble::boolean) RETURNING name;

-- name: MappedProducts :many
SELECT remote_entity_id AS variant_id, local_entity_id AS product_id FROM connector_object_mappings
WHERE connection_id = @connection_id AND company_id = @company_id AND remote_entity_type = 'product' AND remote_entity_id = ANY (@variants::text[]);

-- name: ProductToSell :one
-- A product of the company, or one that all share.
SELECT p.sku, u.code AS unit, (p.is_active AND p.deleted_at IS NULL)::boolean AS active FROM products p JOIN units u ON u.id = p.unit_id
WHERE p.id = @id AND (p.company_id = @company_id::bigint OR p.company_id IS NULL);

-- name: ShopStock :many
-- What can still be sold of each mapped product, where the shop was told something else, or nothing for a day: somebody may
-- have changed it there. On hand in the mapped warehouse are the goods that no confirmed delivery has taken yet. Of these go:
-- what is on hold; what sales orders still wait for, with or without a draft of a delivery, those of shops also as drafts;
-- what waits in any shop that sells from this warehouse; and what is kept back.
WITH place AS MATERIALIZED (
	SELECT m.local_entity_id AS warehouse_id FROM connector_object_mappings m
	WHERE m.connection_id = @connection_id AND m.company_id = @company_id AND m.remote_entity_type = 'warehouse' AND m.remote_entity_id = 'default'
), counted AS (
	-- All that adds to the number of a product or takes from it, and of the mapped ones the variant.
	SELECT m.local_entity_id AS product_id, m.remote_entity_id::text AS variant_id, 0::numeric AS quantity FROM connector_object_mappings m
	WHERE m.connection_id = @connection_id AND m.company_id = @company_id AND m.remote_entity_type = 'product'
	UNION ALL
	SELECT b.product_id, NULL, b.qty FROM inventory_balances b JOIN place ON place.warehouse_id = b.warehouse_id
	UNION ALL
	SELECT l.product_id, NULL, -GREATEST(l.quantity - COALESCE((SELECT SUM(x.quantity_to_deliver) FROM delivery_order_lines x JOIN delivery_orders d ON d.id = x.delivery_order_id
		WHERE x.sales_order_line_id = l.id AND d.status IN ('CONFIRMED', 'IN_TRANSIT', 'DELIVERED')), 0), 0)
	FROM sales_orders o JOIN sales_order_lines l ON l.sales_order_id = o.id JOIN place ON place.warehouse_id = COALESCE(l.fulfillment_warehouse_id, place.warehouse_id)
	WHERE o.company_id = @company_id AND (o.status IN ('CONFIRMED', 'PROCESSING') OR o.status = 'DRAFT' AND EXISTS (SELECT 1 FROM marketplace_orders t WHERE t.sales_order_id = o.id))
	UNION ALL
	SELECT m.local_entity_id, NULL, -GREATEST((line->>'open')::bigint, 0)
	FROM connector_object_mappings w JOIN place ON place.warehouse_id = w.local_entity_id
	JOIN marketplace_settings s ON s.connection_id = w.connection_id AND s.company_id = w.company_id
	JOIN marketplace_orders o ON o.connection_id = w.connection_id AND o.company_id = w.company_id AND o.state IN ('WAITING', 'PROBLEM') AND o.sales_order_id IS NULL AND (o.wanted OR s.import_from IS NULL OR o.ordered_at >= s.import_from)
	CROSS JOIN LATERAL jsonb_array_elements(o.snapshot->'lines') line
	JOIN connector_object_mappings m ON m.connection_id = o.connection_id AND m.company_id = o.company_id AND m.remote_entity_type = 'product' AND m.remote_entity_id = line->>'variant_id'
	WHERE w.company_id = @company_id AND w.remote_entity_type = 'warehouse' AND w.remote_entity_id = 'default'
), summed AS (
	SELECT product_id, MAX(variant_id)::text AS variant_id, SUM(quantity) AS quantity FROM counted GROUP BY product_id HAVING MAX(variant_id) IS NOT NULL
), offered AS (
	SELECT summed.product_id, summed.variant_id, p.sku, CASE WHEN p.is_active AND p.deleted_at IS NULL
		THEN GREATEST(FLOOR(summed.quantity - COALESCE(h.quantity, 0) - @keep_back::bigint), 0) ELSE 0 END::bigint AS quantity
	FROM place CROSS JOIN summed JOIN products p ON p.id = summed.product_id
	-- As inventory.checkHold counts it.
	LEFT JOIN LATERAL (
		SELECT CASE WHEN BOOL_OR(g.lot IS NULL) THEN b.qty
			ELSE COALESCE((SELECT SUM(l.qty_on_hand) FROM inventory_lots l WHERE l.warehouse_id = b.warehouse_id AND l.product_id = b.product_id AND l.lot_number = ANY (ARRAY_AGG(g.lot) FILTER (WHERE g.lot <> ''))), 0)
				+ LEAST(COALESCE((SELECT SUM(x.qty) FROM (SELECT MAX(y.qty) AS qty FROM held_goods(b.warehouse_id, b.product_id) y WHERE y.lot = '' GROUP BY y.document) x), 0),
					GREATEST(b.qty - COALESCE((SELECT SUM(l.qty_on_hand) FROM inventory_lots l WHERE l.warehouse_id = b.warehouse_id AND l.product_id = b.product_id), 0), 0)) END AS quantity
		FROM inventory_balances b CROSS JOIN LATERAL held_goods(b.warehouse_id, b.product_id) g
		WHERE b.warehouse_id = place.warehouse_id AND b.product_id = summed.product_id GROUP BY b.warehouse_id, b.product_id, b.qty
	) h ON EXISTS (SELECT 1 FROM qms_holds q WHERE q.company_id = @company_id AND q.status = 'ACTIVE')
)
SELECT offered.product_id, offered.variant_id, offered.sku, offered.quantity, CASE WHEN s.variant_id = offered.variant_id THEN s.item ELSE '' END::text AS item
FROM offered LEFT JOIN marketplace_stock s ON s.connection_id = @connection_id AND s.company_id = @company_id AND s.product_id = offered.product_id
WHERE (s.quantity IS DISTINCT FROM offered.quantity OR s.location_id <> @location_id::text OR s.variant_id <> offered.variant_id OR s.sent_at < NOW() - INTERVAL '1 day')
	AND (s.next_attempt_at IS NULL OR s.next_attempt_at <= NOW())
-- What the shop could sell without our having it comes first, but what has failed after all others.
ORDER BY COALESCE(s.failures, 0), COALESCE(s.quantity, 0) <= offered.quantity, s.quantity IS NOT DISTINCT FROM offered.quantity, s.sent_at NULLS FIRST, offered.product_id
LIMIT 100;

-- name: ShopKnowsStock :exec
INSERT INTO marketplace_stock AS s (connection_id, company_id, product_id, variant_id, item, location_id, quantity, sent_at)
SELECT c.id, c.company_id, @product_id, @variant_id, @item, @location_id, @quantity::bigint, NOW() FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id, product_id) DO UPDATE SET variant_id = EXCLUDED.variant_id, item = EXCLUDED.item, location_id = EXCLUDED.location_id, quantity = EXCLUDED.quantity, sent_at = NOW(), failures = 0, trouble = '', next_attempt_at = NOW();

-- name: ShopRefusedStock :exec
-- The number under which the shop counts the variant is asked for again: it may be another one now.
INSERT INTO marketplace_stock AS s (connection_id, company_id, product_id, variant_id, location_id, failures, trouble, next_attempt_at)
SELECT c.id, c.company_id, @product_id, @variant_id, @location_id, 1, @trouble, NOW() + INTERVAL '2 minutes' FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id, product_id) DO UPDATE SET item = '', failures = s.failures + 1, trouble = EXCLUDED.trouble, next_attempt_at = NOW() + LEAST(INTERVAL '1 minute' * (2 ^ LEAST(s.failures + 1, 10)), INTERVAL '6 hours');

-- name: ShopStockTroubles :many
SELECT s.product_id, p.sku, p.name, s.trouble, s.next_attempt_at FROM marketplace_stock s JOIN products p ON p.id = s.product_id
WHERE s.connection_id = @connection_id AND s.company_id = @company_id AND s.trouble <> ''
	AND EXISTS (SELECT 1 FROM connector_object_mappings m WHERE m.connection_id = s.connection_id AND m.company_id = s.company_id AND m.remote_entity_type = 'product' AND m.local_entity_id = s.product_id)
ORDER BY p.sku LIMIT 50;

-- name: ShopOrderTroubles :many
-- Orders about which the shop has failed or refused something.
SELECT o.id, o.name, o.trouble, o.next_attempt_at FROM marketplace_orders o WHERE o.connection_id = @connection_id AND o.company_id = @company_id AND o.trouble <> '' ORDER BY o.failures DESC, o.id LIMIT 50;

-- name: RefusedNotices :many
-- Notices of shops that could not be read, so that an order or a change of it is missing. The name of the order is in them, if anything is.
SELECT e.id, c.name AS connection_name, e.created_at, e.problem, COALESCE(e.raw_payload->>'name', e.raw_payload->>'order_id', e.raw_payload->>'id', '')::text AS order_name
FROM connector_inbox_events e JOIN connector_connections c ON c.id = e.connection_id AND c.company_id = e.company_id
WHERE e.company_id = @company_id AND c.type = 'marketplace' AND NOT e.processed AND e.problem <> '' AND (@connection_id::bigint = 0 OR e.connection_id = @connection_id)
ORDER BY e.id DESC LIMIT 50;

-- name: RefusedNoticeDone :one
-- Somebody has entered by hand what it was about. If the shop sends it again it is not looked at any more.
UPDATE connector_inbox_events e SET processed = TRUE, processed_at = NOW() FROM connector_connections c
WHERE e.id = @id AND e.company_id = @company_id AND c.id = e.connection_id AND c.company_id = e.company_id AND c.type = 'marketplace' AND NOT e.processed AND e.problem <> ''
RETURNING COALESCE(e.raw_payload->>'name', e.raw_payload->>'id', e.provider_event_id)::text;

-- name: ShopOrderCounts :many
SELECT o.connection_id, c.name AS connection_name, o.state, COUNT(*) AS orders FROM marketplace_orders o JOIN connector_connections c ON c.id = o.connection_id AND c.company_id = o.company_id
WHERE o.company_id = @company_id GROUP BY o.connection_id, c.name, o.state ORDER BY c.name, o.connection_id;

-- name: ListShopOrders :many
-- Those with trouble are among those with a problem, too.
SELECT o.id, o.connection_id, c.name AS connection_name, o.name, o.ordered_at, o.remote_updated_at, o.cancelled_at, o.currency, o.total::text AS total, o.state, o.problem, o.trouble, o.next_attempt_at, o.snapshot, o.contact,
	COALESCE(o.sales_order_id, 0)::bigint AS sales_order_id, COALESCE(so.doc_number, '')::text AS doc_number, COALESCE(so.status::text, '')::text AS sales_order_status,
	COALESCE(s.import_orders, FALSE)::boolean AS import_orders, (s.import_from IS NOT NULL AND o.ordered_at < s.import_from AND NOT o.wanted)::boolean AS too_old
FROM marketplace_orders o JOIN connector_connections c ON c.id = o.connection_id AND c.company_id = o.company_id
LEFT JOIN marketplace_settings s ON s.connection_id = o.connection_id AND s.company_id = o.company_id LEFT JOIN sales_orders so ON so.id = o.sales_order_id AND so.company_id = o.company_id
WHERE o.company_id = @company_id AND (@connection_id::bigint = 0 OR o.connection_id = @connection_id)
	AND (@state::text = '' OR o.state = @state OR @state = 'PROBLEM' AND o.trouble <> '')
	AND (@search::text = '' OR POSITION(LOWER(@search) IN LOWER(o.name)) > 0 OR o.remote_id = @search OR LOWER(so.doc_number) = LOWER(@search) OR POSITION(LOWER(@search) IN LOWER(COALESCE(o.contact->>'name', ''))) > 0)
ORDER BY o.ordered_at DESC, o.id DESC LIMIT @rows::int OFFSET @skip::int;

-- name: TryShopOrderAgain :one
UPDATE marketplace_orders o SET state = 'WAITING', problem = '', wanted = TRUE, failures = 0, trouble = '', next_attempt_at = NOW(), updated_at = NOW()
FROM marketplace_settings s
WHERE o.id = @id AND o.company_id = @company_id AND s.connection_id = o.connection_id AND s.company_id = o.company_id AND s.import_orders AND o.sales_order_id IS NULL AND o.cancelled_at IS NULL
	AND NOT COALESCE((o.snapshot->>'test')::boolean, FALSE) AND (o.state IN ('PROBLEM', 'SKIPPED') OR o.state = 'WAITING' AND (o.trouble <> '' OR o.ordered_at < s.import_from AND NOT o.wanted))
RETURNING o.name;

-- name: TryAllShopOrdersAgain :execrows
-- Those that waited for the same mapping, for example.
UPDATE marketplace_orders o SET state = 'WAITING', problem = '', failures = 0, trouble = '', next_attempt_at = NOW(), updated_at = NOW()
FROM marketplace_settings s
WHERE o.company_id = @company_id AND s.connection_id = o.connection_id AND s.company_id = o.company_id AND s.import_orders AND o.sales_order_id IS NULL AND o.cancelled_at IS NULL AND o.state = 'PROBLEM';

-- name: TryShopShipmentAgain :one
UPDATE marketplace_orders SET failures = 0, next_attempt_at = NOW() WHERE id = @id AND company_id = @company_id AND sales_order_id IS NOT NULL AND trouble <> '' RETURNING name;

-- name: LeaveShopOrderOut :one
UPDATE marketplace_orders SET state = 'SKIPPED', problem = @problem, wanted = FALSE, failures = 0, trouble = '', updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND sales_order_id IS NULL AND state IN ('WAITING', 'PROBLEM') RETURNING name;

-- name: SettleShopOrder :one
-- Somebody has seen what has changed at the shop, as it was at that time.
UPDATE marketplace_orders SET state = CASE WHEN cancelled_at IS NULL THEN 'IMPORTED' ELSE 'CANCELLED' END, problem = '', settled = @settled, updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND sales_order_id IS NOT NULL AND state = 'PROBLEM' AND remote_updated_at = @seen AND (cancelled_at IS NOT NULL) = @cancelled::boolean RETURNING name;

-- name: ShopProblemsToTell :one
-- New ones, once an hour, and notices that could not be read.
SELECT c.name, COUNT(*) AS orders, MAX(p.at)::timestamptz AS latest FROM (
	SELECT o.updated_at AS at FROM marketplace_orders o WHERE o.connection_id = @connection_id AND o.company_id = @company_id AND o.state = 'PROBLEM'
	UNION ALL
	SELECT e.created_at FROM connector_inbox_events e WHERE e.connection_id = @connection_id AND e.company_id = @company_id AND NOT e.processed AND e.problem <> ''
) p JOIN connector_connections c ON c.id = @connection_id AND c.company_id = @company_id JOIN marketplace_settings s ON s.connection_id = c.id AND s.company_id = c.company_id
WHERE s.told_at IS NULL OR p.at > s.told_at AND s.told_at < NOW() - INTERVAL '1 hour'
GROUP BY c.name;

-- name: PeopleForShopOrders :many
SELECT DISTINCT u.id FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id = a.role_id JOIN permissions p ON p.id = rp.permission_id AND p.name = 'sales.order.create'
JOIN users u ON u.id = a.user_id AND u.is_active
WHERE a.company_id = $1 AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()) ORDER BY u.id;

-- name: ShopProblemsTold :exec
UPDATE marketplace_settings SET told_at = NOW() WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: ShopsToTidy :many
SELECT connection_id, company_id FROM marketplace_settings WHERE tidied_at IS NULL OR tidied_at < NOW() - INTERVAL '1 day' LIMIT 100;

-- name: ForgetShopContacts :execrows
-- Who has ordered is known for 90 days after the last change of an order here or there, and of one that is not decided for a year.
UPDATE marketplace_orders o SET contact = NULL
WHERE o.connection_id = @connection_id AND o.company_id = @company_id AND o.contact IS NOT NULL AND o.updated_at < NOW() - CASE WHEN o.state IN ('WAITING', 'PROBLEM') THEN INTERVAL '365 days' ELSE INTERVAL '90 days' END
	AND NOT EXISTS (SELECT 1 FROM sales_orders s WHERE s.id = o.sales_order_id AND s.updated_at >= NOW() - INTERVAL '90 days');

-- name: ForgetShopNotices :exec
-- The order has what they said, and a shop does not repeat for so long what we could not read. Of news that nobody has
-- handled the only copy that is needed is the one that waits; it goes after a year, as an order about which nobody decides.
WITH inbox AS (
	UPDATE connector_inbox_events SET raw_payload = '{}' WHERE connection_id = @connection_id AND company_id = @company_id AND created_at < NOW() - INTERVAL '30 days' AND raw_payload <> '{}'
), canonical AS (
	UPDATE connector_canonical_events SET payload = '{}' WHERE connection_id = @connection_id AND company_id = @company_id AND created_at < NOW() - INTERVAL '30 days' AND payload <> '{}'
), news AS (
	UPDATE outbox_events SET payload = '{}' WHERE company_id = @company_id AND aggregate_type = 'ConnectorConnection' AND aggregate_id = @connection_id AND event_type LIKE 'ecommerce.order.%'
		AND (published_at < NOW() - INTERVAL '30 days' OR created_at < NOW() - INTERVAL '365 days') AND payload <> '{}'
)
UPDATE marketplace_settings s SET tidied_at = NOW() WHERE s.connection_id = @connection_id AND s.company_id = @company_id;
