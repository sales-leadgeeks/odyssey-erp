-- name: ListQuotationRequests :many
SELECT r.id, r.number, r.status, r.response_due_at, r.created_at, l.products, l.lines, s.suppliers, s.answers, (r.status = 'ISSUED' AND r.response_due_at < NOW())::boolean AS over
FROM rfqs r
CROSS JOIN LATERAL (
    SELECT COUNT(*) AS lines, COALESCE(STRING_AGG(x.sku || ' × ' || TRIM_SCALE(x.quantity), ', ' ORDER BY x.nr) FILTER (WHERE x.nr <= 3), '')::text AS products
    FROM (SELECT p.sku, y.quantity, ROW_NUMBER() OVER (ORDER BY y.line_order, y.id) AS nr FROM rfq_lines y JOIN products p ON p.id = y.product_id WHERE y.rfq_id = r.id) x
) l
CROSS JOIN LATERAL (SELECT COUNT(*) AS suppliers, COUNT(*) FILTER (WHERE y.status IN ('RESPONDED', 'DECLINED') OR EXISTS (SELECT 1 FROM rfq_bids b WHERE b.rfq_id = r.id AND b.supplier_id = y.supplier_id AND b.status = 'SUBMITTED')) AS answers FROM rfq_suppliers y WHERE y.rfq_id = r.id) s
WHERE r.company_id = @company_id AND (@state::text = '' OR r.status = @state::text)
    AND (@search::text = '' OR POSITION(LOWER(@search::text) IN LOWER(r.number)) > 0
        OR EXISTS (SELECT 1 FROM rfq_lines y JOIN products p ON p.id = y.product_id WHERE y.rfq_id = r.id AND POSITION(LOWER(@search::text) IN LOWER(p.sku || ' ' || p.name)) > 0)
        OR EXISTS (SELECT 1 FROM rfq_suppliers y JOIN suppliers v ON v.id = y.supplier_id WHERE y.rfq_id = r.id AND POSITION(LOWER(@search::text) IN LOWER(v.name)) > 0))
ORDER BY r.created_at DESC, r.id DESC LIMIT @row_limit OFFSET @row_offset;

-- name: GetQuotationRequest :one
SELECT r.id, r.number, r.status, r.response_due_at, r.commercial_terms AS terms, r.state_note, r.created_at, r.updated_at, r.issued_at, COALESCE(NULLIF(u.name, ''), u.email)::text AS maker FROM rfqs r JOIN users u ON u.id = r.created_by WHERE r.id = @id AND r.company_id = @company_id;

-- name: LockQuotationRequest :one
SELECT id, number, status, response_due_at, updated_at FROM rfqs WHERE id = @id AND company_id = @company_id FOR UPDATE;

-- name: RequestedLines :many
-- In the unit that was asked for; base_quantity is the same in that of the product.
SELECT l.id, l.product_id, p.sku, p.name, COALESCE(l.written_unit, u.code)::text AS unit, COALESCE(l.written_qty, l.quantity)::text AS quantity, l.quantity::text AS base_quantity, COALESCE(l.written_unit_id, 0)::bigint AS unit_id, COALESCE(l.written_num, 1)::bigint AS num, COALESCE(l.written_den, 1)::bigint AS den, l.note, COALESCE(p.tax_id, 0)::bigint AS tax_id, COALESCE(l.pr_line_id, 0)::bigint AS pr_line_id, COALESCE(x.pr_id, 0)::bigint AS pr_id, COALESCE(h.number, '')::text AS pr_number
FROM rfq_lines l JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id LEFT JOIN pr_lines x ON x.id = l.pr_line_id LEFT JOIN prs h ON h.id = x.pr_id WHERE l.rfq_id = $1 ORDER BY l.line_order, l.id;

-- name: AskedSuppliers :many
-- Each supplier that is asked, with what it answered. entered says who has written into the answer.
SELECT a.id, a.supplier_id, s.name, s.email, a.status, a.sent_to, a.invited_at, a.answered_on, a.answer_note, COALESCE(b.created_by, 0)::bigint AS first_by, a.entered_by, COALESCE(b.id, 0)::bigint AS bid_id, COALESCE(b.currency, '')::text AS currency,
    COALESCE(b.fx_rate, 0)::text AS rate, b.fx_rate_date AS rate_date, COALESCE(b.payment_terms, '')::text AS payment_terms, COALESCE(b.source_reference, '')::text AS reference, b.valid_until, b.updated_at,
    COALESCE((SELECT n.proposed_price::text FROM portal_rfq_negotiations n WHERE n.rfq_id = a.rfq_id AND n.supplier_id = a.supplier_id ORDER BY n.id DESC LIMIT 1), '')::text AS portal_price
FROM rfq_suppliers a JOIN suppliers s ON s.id = a.supplier_id LEFT JOIN rfq_bids b ON b.rfq_id = a.rfq_id AND b.supplier_id = a.supplier_id AND b.status = 'SUBMITTED' WHERE a.rfq_id = $1 ORDER BY s.name, a.id;

-- name: OfferedLines :many
SELECT l.id, l.bid_id, l.rfq_line_id, COALESCE(l.written_price, l.unit_price)::text AS price, l.lead_time_days AS days, l.note FROM rfq_bid_lines l JOIN rfq_bids b ON b.id = l.bid_id WHERE b.rfq_id = @rfq_id AND b.company_id = @company_id AND b.status = 'SUBMITTED' ORDER BY l.id;

-- name: AddQuotationRequest :one
INSERT INTO rfqs (company_id, number, currency, response_due_at, commercial_terms, created_by) VALUES (@company_id, @number, @currency, @until, @terms, @actor_id) RETURNING id;

-- name: ChangeQuotationRequest :exec
UPDATE rfqs SET response_due_at = @until, commercial_terms = @terms, version = version + 1, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: DropRequestedLines :exec
DELETE FROM rfq_lines WHERE rfq_id = $1;

-- name: DropAskedSuppliers :exec
DELETE FROM rfq_suppliers WHERE rfq_id = $1;

-- name: AddRequestedLine :many
-- No row when the product belongs to another company. It is tied to the line of a purchase request that asks for the same
-- product, whatever became of that: the award refuses to order a second time.
INSERT INTO rfq_lines (rfq_id, product_id, quantity, note, line_order, pr_line_id)
SELECT r.id, p.id, (@quantity::text)::numeric, @note::text, @place::int, (SELECT x.id FROM pr_lines x JOIN prs h ON h.id = x.pr_id WHERE x.id = @pr_line_id::bigint AND x.product_id = p.id AND h.company_id = r.company_id)
FROM rfqs r JOIN products p ON p.company_id = r.company_id OR p.company_id IS NULL WHERE r.id = @rfq_id AND r.company_id = @company_id AND p.id = @product_id RETURNING rfq_lines.id;

-- name: PurchaseRequestOfLine :one
SELECT h.number, h.status FROM pr_lines x JOIN prs h ON h.id = x.pr_id WHERE x.id = @id AND x.product_id = @product_id AND h.company_id = @company_id::bigint;

-- name: OrderedMeanwhile :one
-- The purchase requests of a request that somebody has ordered since it was written.
SELECT COALESCE(STRING_AGG(DISTINCT h.number, ', '), '')::text FROM rfqs r JOIN rfq_lines l ON l.rfq_id = r.id JOIN pr_lines x ON x.id = l.pr_line_id JOIN prs h ON h.id = x.pr_id WHERE r.id = @rfq_id AND r.company_id = @company_id AND h.status <> 'SUBMITTED';

-- name: AskSupplier :execrows
INSERT INTO rfq_suppliers (rfq_id, supplier_id) SELECT r.id, s.id FROM rfqs r JOIN suppliers s ON (s.company_id = r.company_id OR s.company_id IS NULL) AND s.is_active WHERE r.id = @rfq_id AND r.company_id = @company_id AND s.id = @supplier_id ON CONFLICT DO NOTHING;

-- name: MoveQuotationRequest :exec
UPDATE rfqs SET status = @to_status::text, state_note = @reason, version = version + 1, updated_at = NOW(), issued_at = CASE WHEN @to_status::text = 'ISSUED' THEN NOW() ELSE issued_at END, awarded_at = CASE WHEN @to_status::text = 'AWARDED' THEN NOW() ELSE awarded_at END WHERE id = @id AND company_id = @company_id;

-- name: RequestWasSent :exec
-- invited_at stays the first time: that is when the supplier could begin to answer.
UPDATE rfq_suppliers a SET sent_to = @sent_to, invited_at = CASE WHEN a.sent_to = '' THEN NOW() ELSE a.invited_at END, status = CASE WHEN a.status = 'INVITED' THEN 'SENT' ELSE a.status END FROM rfqs r WHERE a.id = @id AND r.id = a.rfq_id AND r.company_id = @company_id;

-- name: SaveOffer :one
INSERT INTO rfq_bids (rfq_id, supplier_id, company_id, status, currency, fx_rate, fx_rate_date, payment_terms, source_reference, valid_until, submitted_at, created_by)
VALUES (@rfq_id, @supplier_id, @company_id, 'SUBMITTED', @currency, (@rate::text)::numeric, @rate_date, @payment_terms, @reference, sqlc.narg(valid_until), NOW(), @actor_id)
ON CONFLICT (rfq_id, supplier_id) DO UPDATE SET status = 'SUBMITTED', currency = EXCLUDED.currency, fx_rate = EXCLUDED.fx_rate, fx_rate_date = EXCLUDED.fx_rate_date, payment_terms = EXCLUDED.payment_terms, source_reference = EXCLUDED.source_reference, valid_until = EXCLUDED.valid_until,
    submitted_at = NOW(), version = rfq_bids.version + 1, updated_at = NOW()
RETURNING id;

-- name: DropOfferedLines :exec
DELETE FROM rfq_bid_lines WHERE bid_id = $1;

-- name: AddOfferedLine :execrows
-- The price is for the unit that was asked for.
INSERT INTO rfq_bid_lines (bid_id, rfq_line_id, quantity, unit_price, unit_price_base, written_price, lead_time_days, note)
SELECT b.id, l.id, l.quantity, ROUND((@price::text)::numeric * COALESCE(l.written_den, 1) / COALESCE(l.written_num, 1), 4), ROUND((@price::text)::numeric * COALESCE(l.written_den, 1) / COALESCE(l.written_num, 1) * b.fx_rate, 4), CASE WHEN l.written_unit_id IS NOT NULL THEN (@price::text)::numeric END, @days::int, @note::text FROM rfq_bids b JOIN rfq_lines l ON l.rfq_id = b.rfq_id WHERE b.id = @bid_id AND b.company_id = @company_id AND l.id = @rfq_line_id;

-- name: SupplierAnswered :execrows
-- With an offer, or without one when it says no. Who writes it is remembered, whoever wrote before.
WITH withdrawn AS (
    UPDATE rfq_bids b SET status = 'WITHDRAWN', version = version + 1, updated_at = NOW() WHERE @declined::boolean AND b.rfq_id = @rfq_id AND b.supplier_id = @supplier_id AND b.company_id = @company_id AND b.status <> 'WITHDRAWN'
)
UPDATE rfq_suppliers a SET status = CASE WHEN @declined::boolean THEN 'DECLINED' ELSE 'RESPONDED' END, answered_on = @answered_on, answer_note = @note, entered_by = CASE WHEN @actor_id::bigint = ANY(a.entered_by) THEN a.entered_by ELSE a.entered_by || @actor_id::bigint END
FROM rfqs r WHERE a.rfq_id = @rfq_id AND a.supplier_id = @supplier_id AND r.id = a.rfq_id AND r.company_id = @company_id;

-- name: AskedOnce :one
SELECT EXISTS (SELECT 1 FROM rfq_suppliers a JOIN rfqs r ON r.id = a.rfq_id WHERE a.rfq_id = @rfq_id AND a.supplier_id = @supplier_id AND r.company_id = @company_id);

-- name: ValueOffersAt :exec
-- The rate of the day of the award stays with the offers.
UPDATE rfq_bids SET fx_rate = (@rate::text)::numeric, fx_rate_date = @rate_date, updated_at = NOW() WHERE rfq_id = @rfq_id AND company_id = @company_id AND currency = @currency AND status = 'SUBMITTED';

-- name: ValueOfferedLines :exec
UPDATE rfq_bid_lines l SET unit_price_base = ROUND(COALESCE(l.written_price * q.written_den / q.written_num, l.unit_price) * b.fx_rate, 4) FROM rfq_bids b, rfq_lines q WHERE q.id = l.rfq_line_id AND b.id = l.bid_id AND b.rfq_id = @rfq_id AND b.company_id = @company_id AND b.status = 'SUBMITTED';

-- name: AwardOfRequest :one
-- One of an earlier release that was rejected, or never submitted, chose nobody.
SELECT a.id, a.status, a.kind, a.note, a.created_at, COALESCE(NULLIF(u.name, ''), u.email)::text AS awarder FROM rfq_awards a JOIN users u ON u.id = a.created_by WHERE a.rfq_id = @rfq_id AND a.company_id = @company_id AND a.status NOT IN ('DRAFT', 'REJECTED');

-- name: DropUselessAward :exec
-- One that was rejected in an earlier release, or never submitted there, makes room for another.
DELETE FROM rfq_awards WHERE rfq_id = @rfq_id AND company_id = @company_id AND status IN ('DRAFT', 'REJECTED');

-- name: AddAward :one
INSERT INTO rfq_awards (rfq_id, company_id, kind, status, expected_warehouse_id, note, created_by, approved_by, approved_at)
VALUES (@rfq_id, @company_id, @kind, 'APPROVED', NULLIF(@warehouse_id::bigint, 0), @note, @actor_id, @actor_id::bigint, NOW()) RETURNING id;

-- name: AddAwardedLine :one
INSERT INTO rfq_award_lines (award_id, rfq_line_id, bid_line_id, supplier_id, quantity, unit_price, written_price)
SELECT @award_id::bigint, l.rfq_line_id, l.id, b.supplier_id, l.quantity, l.unit_price, l.written_price FROM rfq_bid_lines l JOIN rfq_bids b ON b.id = l.bid_id WHERE l.id = @bid_line_id AND b.company_id = @company_id RETURNING id;

-- name: OrderCameFromAward :exec
UPDATE pos SET rfq_award_id = @award_id::bigint WHERE id = @id AND company_id = @company_id::bigint;

-- name: LineCameFromAward :exec
WITH line AS (UPDATE po_lines l SET rfq_award_line_id = @award_line_id::bigint FROM pos o WHERE l.id = @id AND o.id = l.po_id AND o.company_id = @company_id::bigint RETURNING l.id, l.po_id)
UPDATE rfq_award_lines a SET po_id = line.po_id, po_line_id = line.id FROM line WHERE a.id = @award_line_id::bigint;

-- name: LinesOfNewOrder :many
SELECT l.id FROM po_lines l JOIN pos o ON o.id = l.po_id WHERE o.id = @id AND o.company_id = @company_id::bigint ORDER BY l.id;

-- name: ContractCameFromAward :exec
-- Whoever entered the answer has written its prices.
UPDATE supplier_contracts SET rfq_award_id = @award_id::bigint, written_by = ARRAY(SELECT DISTINCT w FROM UNNEST(written_by || @writers::bigint[]) w ORDER BY w) WHERE id = @id AND company_id = @company_id;

-- name: CloseOrderedRequests :many
-- The purchase requests whose lines were awarded are ordered now. One that somebody has ordered already comes back with
-- its status, unchanged.
WITH wanted AS (
    SELECT h.id, h.number, h.status FROM prs h WHERE h.company_id = @company_id::bigint AND h.id IN (SELECT x.pr_id FROM rfq_award_lines a JOIN rfq_lines l ON l.id = a.rfq_line_id JOIN pr_lines x ON x.id = l.pr_line_id WHERE a.award_id = @award_id) ORDER BY h.id FOR UPDATE
), closed AS (
    UPDATE prs h SET status = 'CLOSED' FROM wanted WHERE h.id = wanted.id AND wanted.status = 'SUBMITTED'
)
SELECT number, status FROM wanted ORDER BY id;

-- name: ResultsOfAward :many
SELECT 'ORDER'::text AS kind, o.id, o.number, s.name AS supplier, o.status FROM pos o JOIN suppliers s ON s.id = o.supplier_id WHERE o.rfq_award_id = @award_id::bigint AND o.company_id = @company_id::bigint
UNION ALL
SELECT 'CONTRACT', c.id, c.number, s.name, c.status FROM supplier_contracts c JOIN suppliers s ON s.id = c.supplier_id WHERE c.rfq_award_id = @award_id::bigint AND c.company_id = @company_id::bigint
ORDER BY 1 DESC, 2;

-- name: AwardedOffers :many
SELECT a.bid_line_id FROM rfq_award_lines a JOIN rfq_awards w ON w.id = a.award_id WHERE w.id = @award_id AND w.company_id = @company_id;

-- name: RequestOfOrder :one
-- The request that an order was awarded for. A draft can be changed after that: other_supplier says that the order goes to
-- somebody who was not chosen, and changed names the products that were chosen at another price or quantity or not at all, and those that were chosen and are missing.
SELECT r.id, r.number, EXISTS (SELECT 1 FROM po_lines l JOIN rfq_award_lines x ON x.id = l.rfq_award_line_id WHERE l.po_id = o.id AND x.supplier_id <> o.supplier_id) AS other_supplier,
    COALESCE((SELECT STRING_AGG(z.sku, ', ' ORDER BY z.missing, z.id) FROM (
        SELECT l.id, p.sku, FALSE AS missing FROM po_lines l JOIN products p ON p.id = l.product_id LEFT JOIN (rfq_award_lines x JOIN rfq_bid_lines y ON y.id = x.bid_line_id JOIN rfq_bids b ON b.id = y.bid_id) ON x.id = l.rfq_award_line_id
        WHERE l.po_id = o.id AND (x.id IS NULL OR l.price <> x.unit_price OR l.written_price IS DISTINCT FROM x.written_price OR l.qty <> x.quantity OR b.currency <> o.currency)
        UNION ALL
        SELECT x.id, p.sku, TRUE FROM rfq_award_lines x JOIN rfq_lines q ON q.id = x.rfq_line_id JOIN products p ON p.id = q.product_id
        WHERE x.award_id = o.rfq_award_id AND x.supplier_id = o.supplier_id AND NOT EXISTS (SELECT 1 FROM po_lines l WHERE l.po_id = o.id AND l.rfq_award_line_id = x.id)) z), '')::text AS changed
FROM pos o JOIN rfq_awards a ON a.id = o.rfq_award_id JOIN rfqs r ON r.id = a.rfq_id WHERE o.id = @order_id AND o.company_id = @company_id::bigint;

-- name: QuotationRequestChanged :exec
-- So that nobody awards on answers other than those they saw.
UPDATE rfqs SET updated_at = NOW() WHERE id = @id AND company_id = @company_id;
