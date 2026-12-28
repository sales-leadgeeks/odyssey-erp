-- What a carrier is asked to carry through its interface, and what it says.

-- name: CarrierSettings :one
SELECT s.*, COALESCE(k.carrier_name, '')::text AS carrier FROM carrier_settings s LEFT JOIN carriers k ON k.id = s.carrier_id WHERE s.connection_id = @connection_id AND s.company_id = @company_id;

-- name: SaveCarrierSettings :one
-- Whoever saves them wants to go on at once.
INSERT INTO carrier_settings AS s (connection_id, company_id, carrier_id, book, follow, product_domestic, product_abroad)
SELECT c.id, c.company_id, (SELECT k.id FROM carriers k WHERE k.id = @carrier_id::bigint AND k.company_id = c.company_id AND (k.status = 'ACTIVE' OR NOT @book::boolean)), @book, @follow, @product_domestic, @product_abroad
FROM connector_connections c WHERE c.id = @connection_id AND c.company_id = @company_id
ON CONFLICT (connection_id) DO UPDATE SET carrier_id = EXCLUDED.carrier_id, book = EXCLUDED.book, follow = EXCLUDED.follow, product_domestic = EXCLUDED.product_domestic, product_abroad = EXCLUDED.product_abroad,
    paused_until = NULL, failures = 0, trouble = '', updated_at = NOW()
RETURNING s.carrier_id;

-- name: CarriersToChoose :many
SELECT id, carrier_name FROM carriers WHERE company_id = @company_id AND (status = 'ACTIVE' OR id = @chosen::bigint) ORDER BY carrier_name, id;

-- name: BookingsWithTrouble :many
-- Those that need somebody.
SELECT b.id, b.load_id, l.load_number, b.reference, b.state, b.pickup, b.trouble, b.pickup_trouble FROM carrier_bookings b JOIN loads l ON l.id = b.load_id
WHERE b.connection_id = @connection_id AND b.company_id = @company_id AND (b.state = 'UNCLEAR' OR b.state = 'REFUSED' AND b.missing_at IS NOT NULL AND b.tracking_number <> '' OR b.pickup_trouble <> '' AND b.pickup IN ('BOOKED', 'CANCELLING', 'UNCLEAR') AND b.standing = '' OR b.state = 'BOOKED' AND b.trouble <> '') ORDER BY b.id LIMIT 50;

-- name: CarrierOfLoad :one
-- The connection with which a load can be booked.
SELECT s.connection_id, s.carrier_id, s.product_domestic, s.product_abroad, c.name FROM loads l JOIN carrier_settings s ON s.carrier_id = l.carrier_id AND s.company_id = l.company_id AND s.book
JOIN connector_connections c ON c.id = s.connection_id AND c.company_id = s.company_id AND c.status <> 'disabled'
WHERE l.id = @load_id AND l.company_id = @company_id;

-- name: LockLoadToBook :exec
SELECT 1 FROM loads WHERE id = @load_id AND company_id = @company_id FOR NO KEY UPDATE;

-- name: LoadToBook :one
-- After LockLoadToBook, or the state is that from before the lock.
SELECT l.load_number, l.origin_warehouse_id, l.carrier_id, v.state::text AS state FROM loads l JOIN v_loads v ON v.id = l.id WHERE l.id = @load_id AND l.company_id = @company_id;

-- name: LoadDocumentsToBook :many
-- Of a load, what waits and is in no parcel yet.
SELECT d.id, d.stop, d.kind, d.document_id::bigint AS document_id, d.number FROM v_load_documents d
WHERE d.load_id = @load_id AND d.company_id = @company_id AND d.state = 'WAITING' AND NOT EXISTS (SELECT 1 FROM carrier_booking_documents x WHERE x.load_document_id = d.id AND x.open) ORDER BY d.stop, d.id;

-- name: SenderOfWarehouse :one
-- Who sent the last parcels from a warehouse, as somebody has written it.
SELECT COALESCE((SELECT b.asked->'sender' FROM carrier_bookings b JOIN loads l ON l.id = b.load_id WHERE b.company_id = @company_id AND l.origin_warehouse_id = @warehouse_id::bigint AND b.asked ? 'sender' ORDER BY b.id DESC LIMIT 1), 'null')::jsonb AS sender,
    w.name, w.address, c.name AS company FROM warehouses w JOIN branches h ON h.id = w.branch_id JOIN companies c ON c.id = h.company_id WHERE w.id = @warehouse_id::bigint AND c.id = @company_id;

-- name: CustomerOfDelivery :one
SELECT c.name, COALESCE(c.phone, '')::text AS phone, COALESCE(c.email, '')::text AS email, CONCAT_WS(' ', NULLIF(c.address_line1, ''), NULLIF(c.address_line2, ''))::text AS address, COALESCE(c.city, '')::text AS city, COALESCE(c.postal_code, '')::text AS postal, c.country, s.currency, o.doc_number
FROM delivery_orders o JOIN customers c ON c.id = o.customer_id JOIN sales_orders s ON s.id = o.sales_order_id WHERE o.id = @id AND o.company_id = @company_id;

-- name: WarehouseOfTransfer :one
SELECT w.name, w.address, c.name AS company FROM transfer_orders t JOIN warehouses w ON w.id = t.to_warehouse_id JOIN companies c ON c.id = t.company_id WHERE t.id = @id AND t.company_id = @company_id;

-- name: GoodsOfDeliveries :many
-- In the base unit, with the price that the customer pays for each after the discount of the line, in whole cents, and what they weigh together,
-- or nothing if the product has no weight.
SELECT p.name, SUM(l.quantity_to_deliver)::text AS quantity, u.price::text AS price, COALESCE(TRIM_SCALE(SUM(l.quantity_to_deliver * p.weight_kg)), 0)::text AS weight, s.currency
FROM delivery_order_lines l JOIN delivery_orders o ON o.id = l.delivery_order_id JOIN sales_orders s ON s.id = o.sales_order_id JOIN products p ON p.id = l.product_id
JOIN sales_order_lines i ON i.id = l.sales_order_line_id CROSS JOIN LATERAL (SELECT ROUND((COALESCE(i.written_qty * i.written_price, i.quantity * i.unit_price) - i.discount_amount) / i.quantity, 2) AS price) u
WHERE o.id = ANY(@ids::bigint[]) AND o.company_id = @company_id GROUP BY p.id, p.name, u.price, s.currency ORDER BY p.name, u.price;

-- name: WeightOfDocuments :one
SELECT TRIM_SCALE(ROUND(COALESCE((SELECT SUM(l.quantity_to_deliver * p.weight_kg) FROM delivery_order_lines l JOIN delivery_orders o ON o.id = l.delivery_order_id JOIN products p ON p.id = l.product_id WHERE o.id = ANY(@deliveries::bigint[]) AND o.company_id = @company_id), 0)
    + COALESCE((SELECT SUM(COALESCE(l.quantity_shipped, l.quantity_requested) * p.weight_kg) FROM transfer_order_lines l JOIN transfer_orders o ON o.id = l.transfer_order_id JOIN products p ON p.id = l.product_id WHERE o.id = ANY(@transfers::bigint[]) AND o.company_id = @company_id), 0), 3))::text AS weight;

-- name: NextBooking :one
SELECT nextval('carrier_bookings_id_seq')::bigint AS id;

-- name: AddBooking :exec
INSERT INTO carrier_bookings (id, company_id, connection_id, load_id, reference, asked, pickup, created_by) VALUES (@id, @company_id, @connection_id, @load_id, @reference, @asked, @pickup, @created_by);

-- name: AddBookingDocuments :exec
INSERT INTO carrier_booking_documents (booking_id, company_id, load_document_id) SELECT @booking_id, d.company_id, d.id FROM load_documents d WHERE d.id = ANY(@documents::bigint[]) AND d.company_id = @company_id;

-- name: BookingsOfLoad :many
SELECT b.*, COALESCE(b.price::text, '')::text AS price_text, c.name AS connection, COALESCE(NULLIF(u.name, ''), u.email)::text AS creator, ARRAY(SELECT v.number FROM carrier_booking_documents d JOIN v_load_documents v ON v.id = d.load_document_id WHERE d.booking_id = b.id ORDER BY v.id)::text[] AS documents,
    ARRAY(SELECT p.kind FROM carrier_papers p WHERE p.booking_id = b.id ORDER BY p.kind <> 'label', p.kind)::text[] AS papers,
    (b.tracking_number <> '' AND EXISTS (SELECT 1 FROM freight_charges f WHERE f.company_id = b.company_id AND f.load_id = b.load_id AND f.status <> 'CANCELLED' AND POSITION(b.tracking_number IN CONCAT_WS(' ', f.invoice_number, f.notes)) > 0))::boolean AS charged
FROM carrier_bookings b JOIN connector_connections c ON c.id = b.connection_id JOIN users u ON u.id = b.created_by WHERE b.load_id = @load_id AND b.company_id = @company_id ORDER BY b.id DESC;

-- name: NewsOfLoad :many
SELECT n.booking_id, n.happened_at, n.code, n.said, n.place, n.signed_by FROM carrier_news n JOIN carrier_bookings b ON b.id = n.booking_id WHERE b.load_id = @load_id AND b.company_id = @company_id ORDER BY n.happened_at DESC, n.code;

-- name: BookingToChange :one
SELECT * FROM carrier_bookings WHERE id = @id AND company_id = @company_id FOR NO KEY UPDATE;

-- name: Booking :one
SELECT * FROM carrier_bookings WHERE id = @id AND company_id = @company_id;

-- name: BookingPaper :one
SELECT p.format, p.content, b.reference FROM carrier_papers p JOIN carrier_bookings b ON b.id = p.booking_id WHERE p.booking_id = @id AND p.company_id = @company_id AND b.load_id = @load_id AND p.kind = @kind;

-- name: AskCarrier :one
-- Whoever gets the row asks, and nobody else ever does.
UPDATE carrier_bookings SET state = 'ASKING', asked_at = NOW(), pickup = CASE WHEN pickup = 'WAITING' THEN 'ASKING' ELSE pickup END, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state = 'WAITING' RETURNING *;

-- name: CarrierNotAsked :exec
UPDATE carrier_bookings SET state = 'WAITING', pickup = CASE WHEN pickup = 'ASKING' THEN 'WAITING' ELSE pickup END, trouble = @trouble, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state = 'ASKING';

-- name: CarrierRefused :exec
UPDATE carrier_bookings SET state = 'REFUSED', pickup = '', trouble = @trouble, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state IN ('ASKING', 'UNCLEAR');

-- name: CarrierLacks :exec
-- Somebody says so, and may be wrong: it is looked for as before.
UPDATE carrier_bookings SET state = 'REFUSED', pickup = '', trouble = @trouble, missing_at = NOW(), next_look_at = NOW(), updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state = 'UNCLEAR';

-- name: CarrierHasItAfterAll :one
UPDATE carrier_bookings SET tracking_number = @tracking_number, trouble = @trouble, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state = 'REFUSED' AND missing_at IS NOT NULL AND tracking_number = '' RETURNING id;

-- name: BookingDealtWith :exec
UPDATE carrier_bookings SET missing_at = NULL, trouble = '', updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: OpenBookedDocuments :execrows
UPDATE carrier_booking_documents SET open = TRUE WHERE booking_id = @booking_id AND company_id = @company_id;

-- name: CorrectBookingNumber :exec
-- What was known of the wrong one goes with it.
WITH gone AS (DELETE FROM carrier_news n WHERE n.booking_id = @id AND n.company_id = @company_id)
UPDATE carrier_bookings b SET tracking_number = @tracking_number, proven = FALSE, standing = '', standing_at = NULL, recorded_at = NULL, pieces_arrived = 0, trouble = '', next_look_at = NOW(), updated_at = NOW() WHERE b.id = @id AND b.company_id = @company_id;

-- name: CorrectNumberOfDeliveries :exec
-- Of those that have left with the wrong one.
UPDATE delivery_orders o SET tracking_number = @tracking_number::text, updated_at = NOW() FROM carrier_booking_documents d JOIN load_documents t ON t.id = d.load_document_id
WHERE t.delivery_order_id = o.id AND d.booking_id = @booking_id AND d.company_id = @company_id AND o.company_id = @company_id AND d.open AND o.status = 'IN_TRANSIT' AND o.tracking_number = @was::text;

-- name: ForeignParcels :exec
-- The number is that of other parcels: nothing that happens to them is kept here.
WITH gone AS (DELETE FROM carrier_news n WHERE n.booking_id = @id AND n.company_id = @company_id)
UPDATE carrier_bookings b SET proven = FALSE, standing = '', standing_at = NULL, pieces_arrived = 0, updated_at = NOW() WHERE b.id = @id AND b.company_id = @company_id;

-- name: ProvenParcels :exec
UPDATE carrier_bookings SET proven = @proven WHERE id = @id AND company_id = @company_id;

-- name: CarrierUnclear :exec
-- It is looked for soon, because it takes a while until a carrier finds a new one.
UPDATE carrier_bookings SET state = 'UNCLEAR', trouble = @trouble, next_look_at = NOW() + INTERVAL '2 minutes', updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state = 'ASKING';

-- name: LostBookings :many
-- The program stopped before the answer came, which takes a minute at most.
UPDATE carrier_bookings SET state = 'UNCLEAR', trouble = @trouble, next_look_at = NOW(), updated_at = NOW() WHERE state = 'ASKING' AND asked_at < NOW() - INTERVAL '3 minutes' RETURNING id, company_id;

-- name: LostPickups :exec
UPDATE carrier_bookings SET pickup = 'UNCLEAR', pickup_trouble = @trouble, updated_at = NOW() WHERE state = 'BOOKED' AND pickup = 'ASKING' AND asked_at < NOW() - INTERVAL '3 minutes';

-- name: CarrierBooked :one
UPDATE carrier_bookings SET state = 'BOOKED', tracking_number = @tracking_number, proven = @proven, typed = NOT @proven, missing_at = NULL, booked_at = NOW(), price = NULLIF(@price::text, '')::numeric, currency = @currency, trouble = '', pickup = @pickup, pickup_number = @pickup_number, pickup_trouble = @pickup_trouble,
    next_look_at = CASE WHEN @proven THEN NOW() + INTERVAL '1 hour' ELSE NOW() END, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND (state IN ('ASKING', 'UNCLEAR') OR state = 'REFUSED' AND missing_at IS NOT NULL) RETURNING id;

-- name: NumberBookedDocuments :exec
-- The deliveries get it when the load leaves.
UPDATE load_documents t SET tracking_number = @tracking_number FROM carrier_booking_documents d WHERE d.load_document_id = t.id AND d.booking_id = @booking_id AND d.company_id = @company_id AND t.company_id = @company_id AND d.open;

-- name: FreeBookedDocuments :exec
UPDATE carrier_booking_documents SET open = FALSE WHERE booking_id = @booking_id AND company_id = @company_id;

-- name: AddPaper :exec
INSERT INTO carrier_papers (booking_id, company_id, kind, format, content) VALUES (@booking_id, @company_id, @kind, @format, @content) ON CONFLICT (booking_id, kind) DO NOTHING;

-- name: CancelBooking :exec
UPDATE carrier_bookings SET state = 'CANCELLED', pickup = CASE pickup WHEN 'BOOKED' THEN 'CANCELLING' WHEN 'WAITING' THEN 'CANCELLED' ELSE pickup END, pickup_reason = @reason, trouble = @trouble, next_look_at = NOW(), updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: SetPickup :exec
UPDATE carrier_bookings SET pickup = @pickup, pickup_number = @pickup_number, pickup_trouble = @trouble, pickup_reason = @reason, asked = COALESCE(sqlc.narg(asked)::jsonb, asked), next_look_at = CASE WHEN @pickup::text = 'CANCELLING' THEN NOW() ELSE next_look_at END, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: AskForPickup :one
UPDATE carrier_bookings SET pickup = 'ASKING', asked_at = NOW(), updated_at = NOW() WHERE id = @id AND company_id = @company_id AND state = 'BOOKED' AND pickup = 'WAITING' RETURNING *;

-- name: PickupAnswered :exec
UPDATE carrier_bookings SET pickup = @pickup, pickup_number = CASE WHEN @pickup_number::text = '' THEN pickup_number ELSE @pickup_number END, pickup_trouble = @trouble, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND pickup = @was;

-- name: CarriersToWorkFor :many
-- Also those that are switched off, while it is not clear what they have done, or somebody is not to come any more.
SELECT s.connection_id, s.company_id FROM carrier_settings s JOIN connector_connections c ON c.id = s.connection_id AND c.company_id = s.company_id
WHERE c.status <> 'disabled' AND (s.paused_until IS NULL OR s.paused_until <= NOW()) AND (s.book OR s.follow OR EXISTS (SELECT 1 FROM carrier_bookings b WHERE b.connection_id = s.connection_id AND b.company_id = s.company_id AND (b.state = 'UNCLEAR' OR b.pickup = 'CANCELLING' OR b.state = 'REFUSED' AND b.missing_at > NOW() - INTERVAL '7 days' AND b.tracking_number = '')))
ORDER BY s.ran_at NULLS FIRST, s.connection_id LIMIT 500;

-- name: CarrierRan :exec
-- Each failure in a row doubles the pause, up to an hour.
UPDATE carrier_settings SET ran_at = NOW(), trouble = @trouble, failures = CASE WHEN @failed::boolean THEN failures + 1 ELSE 0 END,
    paused_until = CASE WHEN @failed::boolean THEN NOW() + GREATEST(LEAST(INTERVAL '1 minute' * POWER(2, LEAST(failures, 10)), INTERVAL '1 hour'), INTERVAL '1 second' * @pause::float8) END WHERE connection_id = @connection_id AND company_id = @company_id;

-- name: BookingsToWorkFor :many
-- What the carrier is to be asked for now, the oldest first: bookings, then pickups, then how it goes.
SELECT b.id, (CASE WHEN b.state = 'WAITING' THEN 'BOOK' WHEN b.pickup = 'CANCELLING' THEN 'DO_NOT_FETCH' WHEN b.state = 'BOOKED' AND b.pickup = 'WAITING' THEN 'FETCH' WHEN b.state IN ('UNCLEAR', 'REFUSED') THEN 'FIND' ELSE 'TRACK' END)::text AS task
FROM carrier_bookings b JOIN carrier_settings s ON s.connection_id = b.connection_id WHERE b.connection_id = @connection_id AND b.company_id = @company_id AND (s.book AND (b.state = 'WAITING' OR b.state = 'BOOKED' AND b.pickup = 'WAITING') OR b.pickup = 'CANCELLING' AND b.next_look_at <= NOW()
    OR (b.state = 'UNCLEAR' OR b.state = 'REFUSED' AND b.missing_at IS NOT NULL AND b.tracking_number = '') AND b.next_look_at <= NOW() AND b.asked_at > NOW() - INTERVAL '7 days'
    OR s.follow AND b.next_look_at <= NOW() AND b.tracking_number <> '' AND b.standing NOT IN ('DELIVERED', 'RETURNED') AND (b.state = 'BOOKED' AND b.booked_at > NOW() - INTERVAL '90 days' OR b.state = 'CANCELLED' AND b.booked_at > NOW() - INTERVAL '14 days'))
ORDER BY b.state <> 'WAITING', b.pickup NOT IN ('CANCELLING', 'WAITING'), b.next_look_at, b.id LIMIT 200;

-- name: LookAgain :exec
-- Less often as time goes by.
UPDATE carrier_bookings SET next_look_at = NOW() + CASE WHEN asked_at > NOW() - INTERVAL '1 hour' THEN INTERVAL '10 minutes' WHEN asked_at > NOW() - INTERVAL '14 days' THEN INTERVAL '1 hour' ELSE INTERVAL '6 hours' END, trouble = COALESCE(sqlc.narg(trouble), trouble) WHERE id = @id AND company_id = @company_id;

-- name: AddCarrierNews :exec
INSERT INTO carrier_news (booking_id, company_id, happened_at, code, said, place, signed_by) VALUES (@booking_id, @company_id, @happened_at, @code, @said, @place, @signed_by)
ON CONFLICT (booking_id, happened_at, code, place) DO UPDATE SET said = EXCLUDED.said, signed_by = EXCLUDED.signed_by;

-- name: NewsOfBooking :many
SELECT happened_at, code, said, place FROM carrier_news WHERE booking_id = @booking_id AND company_id = @company_id ORDER BY happened_at, code;

-- name: BookingStands :exec
UPDATE carrier_bookings SET standing = @standing, standing_at = @standing_at, pieces = @pieces, pieces_arrived = @pieces_arrived, record_after = CASE WHEN standing_at IS DISTINCT FROM @standing_at OR standing <> @standing THEN NOW() ELSE record_after END, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: BookingsToRecord :many
-- What has got to its place, or not, and is not on the load yet. A load that has not left here waits until it has.
SELECT b.id, b.company_id, b.load_id, b.standing, b.standing_at, b.tracking_number FROM carrier_bookings b JOIN carrier_settings s ON s.connection_id = b.connection_id JOIN v_loads v ON v.id = b.load_id
WHERE b.company_id = @company_id AND b.connection_id = @connection_id AND s.follow AND b.state = 'BOOKED' AND b.proven AND b.standing IN ('DELIVERED', 'FAILED', 'RETURNED') AND b.recorded_at IS DISTINCT FROM b.standing_at AND b.record_after <= NOW() AND v.state <> 'PLANNED' ORDER BY b.standing_at, b.id LIMIT 200;

-- name: DocumentsOfBooking :many
SELECT v.id, v.kind, v.state, v.number, l.actual_dispatch_at FROM carrier_booking_documents d JOIN v_load_documents v ON v.id = d.load_document_id JOIN loads l ON l.id = v.load_id WHERE d.booking_id = @booking_id AND d.company_id = @company_id AND d.open ORDER BY v.id;

-- name: BookingRecorded :exec
UPDATE carrier_bookings SET recorded_at = @standing_at, trouble = '', updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: BookingNotRecorded :exec
UPDATE carrier_bookings SET record_after = NOW() + INTERVAL '30 minutes', trouble = @trouble, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: LookForParcels :exec
-- A notice came about them.
UPDATE carrier_bookings SET next_look_at = NOW() WHERE connection_id = @connection_id AND company_id = @company_id AND tracking_number = ANY(@numbers::text[]) AND state IN ('BOOKED', 'CANCELLED');

-- name: TidyBookings :exec
-- Who gets them goes with the papers and with what the carrier has said about an error, which can quote them, 90 days after it
-- is over, or after nobody has said what became of it.
WITH old AS (
    UPDATE carrier_bookings SET asked = asked - 'receiver', trouble = '', pickup_trouble = '', tidied_at = NOW()
    WHERE id IN (SELECT o.id FROM carrier_bookings o WHERE o.tidied_at IS NULL AND o.updated_at < NOW() - INTERVAL '90 days' AND (o.state IN ('REFUSED', 'CANCELLED', 'UNCLEAR') OR o.standing IN ('DELIVERED', 'RETURNED') OR o.booked_at < NOW() - INTERVAL '180 days') AND o.pickup NOT IN ('CANCELLING', 'ASKING') LIMIT 1000) RETURNING id
), papers AS (
    DELETE FROM carrier_papers p USING old WHERE p.booking_id = old.id
)
UPDATE carrier_news n SET signed_by = '' FROM old WHERE n.booking_id = old.id AND n.signed_by <> '';
