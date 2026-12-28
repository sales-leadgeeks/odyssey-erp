-- name: SupplierFacts :many
-- What suppliers of a company did in a month, one row for each document, with how good that was from 0 to 100. Of all
-- suppliers, or of one.
--   DELIVERY: orders of goods expected in the month; good when all of it had arrived by that day. One that was approved
--   after that day says nothing about the supplier, who could not have kept to it.
--   QUALITY: receipts of the month; the part that did not go back, on average over their lines, and nothing if an
--   inspection of the receipt found something wrong.
--   PRICE: orders approved in the month; the part of their lines that cost no more than their contract with its
--   tolerance, or without one than the same product cost the last time in the same currency. Lines that can be compared
--   with nothing do not count. Prices are compared for the unit that the line was written in.
--   ANSWERS: requests for quotation that ended in the month and were sent to the supplier, or that it has answered; good
--   when it answered, be it with a no. Who had no address, or whose email never left, was not asked.
WITH due AS (
    SELECT o.id, o.supplier_id, o.number, o.expected_date FROM pos o
    WHERE o.company_id = @company_id::bigint AND (@supplier_id::bigint = 0 OR o.supplier_id = @supplier_id::bigint) AND NOT o.is_service AND o.status IN ('APPROVED', 'CLOSED') AND o.expected_date >= @from_day::date AND o.expected_date < @until_day::date
        AND ((o.approved_at AT TIME ZONE 'Asia/Jakarta')::date <= o.expected_date OR o.approved_at IS NULL)
), needed AS (
    SELECT d.id, l.product_id, SUM(l.qty) AS qty FROM due d JOIN po_lines l ON l.po_id = d.id GROUP BY d.id, l.product_id
), came AS (
    SELECT d.id, x.product_id, SUM(x.qty) AS qty, SUM(x.qty) FILTER (WHERE (g.received_at AT TIME ZONE 'Asia/Jakarta')::date <= d.expected_date) AS in_time
    FROM due d JOIN grns g ON g.po_id = d.id AND g.status = 'POSTED' JOIN grn_lines x ON x.grn_id = g.id GROUP BY d.id, x.product_id
), arrived AS (
    SELECT g.id, g.supplier_id, g.number, g.po_id, (g.received_at AT TIME ZONE 'Asia/Jakarta')::date AS day FROM grns g
    WHERE g.company_id = @company_id::bigint AND (@supplier_id::bigint = 0 OR g.supplier_id = @supplier_id::bigint) AND g.status = 'POSTED'
        AND (g.received_at AT TIME ZONE 'Asia/Jakarta')::date >= @from_day::date AND (g.received_at AT TIME ZONE 'Asia/Jakarta')::date < @until_day::date
), kept AS (
    SELECT a.id, AVG(1 - LEAST(1, COALESCE(b.qty, 0) / x.qty)) AS part FROM arrived a JOIN grn_lines x ON x.grn_id = a.id AND x.qty > 0
    LEFT JOIN LATERAL (SELECT SUM(r.quantity_returned) AS qty FROM goods_return_grn_lines r JOIN goods_return_grns h ON h.id = r.goods_return_grn_id AND h.status = 'CONFIRMED' WHERE r.grn_line_id = x.id) b ON TRUE
    GROUP BY a.id
), refused AS (
    SELECT DISTINCT a.id FROM arrived a JOIN qms_inspections i ON i.company_id = @company_id::bigint AND i.reference_id = a.id AND UPPER(TRIM(i.reference_module)) IN ('GRN', 'PROCUREMENT')
    WHERE i.status = 'FAILED' OR EXISTS (SELECT 1 FROM qms_inspection_results r WHERE r.inspection_id = i.id AND NOT r.is_conforming)
), bought AS (
    SELECT o.id, o.supplier_id, o.number, (o.approved_at AT TIME ZONE 'Asia/Jakarta')::date AS day, COALESCE(l.written_price, l.price) AS price, CASE WHEN l.contract_line_id IS NULL THEN before.price WHEN c.currency = o.currency THEN ROUND(t.unit_price * COALESCE(l.written_num, 1) / COALESCE(l.written_den, 1), 4) * (1 + t.tolerance_percent / 100) END AS agreed
    FROM pos o JOIN po_lines l ON l.po_id = o.id LEFT JOIN contract_price_lines t ON t.id = l.contract_line_id LEFT JOIN supplier_contracts c ON c.id = t.contract_id
    LEFT JOIN LATERAL (SELECT ROUND(COALESCE(y.written_price * y.written_den / y.written_num, y.price) * COALESCE(l.written_num, 1) / COALESCE(l.written_den, 1), 4) AS price FROM pos z JOIN po_lines y ON y.po_id = z.id WHERE z.company_id = o.company_id AND z.supplier_id = o.supplier_id AND z.currency = o.currency AND y.product_id = l.product_id AND z.status IN ('APPROVED', 'CLOSED') AND z.approved_at < o.approved_at AND y.price > 0
        ORDER BY z.approved_at DESC, y.id DESC LIMIT 1) before ON TRUE
    WHERE o.company_id = @company_id::bigint AND (@supplier_id::bigint = 0 OR o.supplier_id = @supplier_id::bigint) AND o.status IN ('APPROVED', 'CLOSED')
        AND (o.approved_at AT TIME ZONE 'Asia/Jakarta')::date >= @from_day::date AND (o.approved_at AT TIME ZONE 'Asia/Jakarta')::date < @until_day::date
), facts AS (
    SELECT d.supplier_id, 'DELIVERY' AS kind, d.id AS order_id, d.id AS document_id, d.number, d.expected_date AS day, CASE WHEN BOOL_AND(COALESCE(c.in_time, 0) >= n.qty) THEN 100 ELSE 0 END::numeric AS good,
        CASE WHEN BOOL_AND(COALESCE(c.in_time, 0) >= n.qty) THEN '' WHEN BOOL_AND(COALESCE(c.qty, 0) >= n.qty) THEN 'LATE' ELSE 'INCOMPLETE' END AS note
    FROM due d JOIN needed n ON n.id = d.id LEFT JOIN came c ON c.id = d.id AND c.product_id = n.product_id GROUP BY d.id, d.supplier_id, d.number, d.expected_date
    UNION ALL
    SELECT a.supplier_id, 'QUALITY', COALESCE(a.po_id, 0), a.id, a.number, a.day, CASE WHEN f.id IS NOT NULL THEN 0 ELSE ROUND(k.part * 100, 2) END, CASE WHEN f.id IS NOT NULL THEN 'REJECTED' WHEN k.part < 1 THEN 'RETURNED' ELSE '' END
    FROM arrived a JOIN kept k ON k.id = a.id LEFT JOIN refused f ON f.id = a.id
    UNION ALL
    SELECT b.supplier_id, 'PRICE', b.id, b.id, b.number, b.day, ROUND(100.0 * COUNT(*) FILTER (WHERE b.price <= b.agreed) / COUNT(*), 2), CASE WHEN BOOL_AND(b.price <= b.agreed) THEN '' ELSE 'DEARER' END
    FROM bought b WHERE b.agreed IS NOT NULL GROUP BY b.id, b.supplier_id, b.number, b.day
    UNION ALL
    SELECT s.supplier_id, 'ANSWERS', 0, r.id, r.number, (r.response_due_at AT TIME ZONE 'Asia/Jakarta')::date, CASE WHEN x.answered THEN 100 ELSE 0 END, CASE WHEN x.answered THEN '' ELSE 'SILENT' END
    FROM rfqs r JOIN rfq_suppliers s ON s.rfq_id = r.id
    CROSS JOIN LATERAL (SELECT s.status = 'DECLINED' OR EXISTS (SELECT 1 FROM rfq_bids b WHERE b.rfq_id = r.id AND b.supplier_id = s.supplier_id AND b.status = 'SUBMITTED')
        OR EXISTS (SELECT 1 FROM portal_rfq_negotiations n WHERE n.company_id = r.company_id AND n.rfq_id = r.id AND n.supplier_id = s.supplier_id) AS answered) x
    WHERE r.company_id = @company_id::bigint AND (@supplier_id::bigint = 0 OR s.supplier_id = @supplier_id::bigint) AND r.status NOT IN ('DRAFT', 'CANCELLED') AND (x.answered OR s.sent_to <> '' AND s.invited_at < r.response_due_at)
        AND (r.response_due_at AT TIME ZONE 'Asia/Jakarta')::date >= @from_day::date AND (r.response_due_at AT TIME ZONE 'Asia/Jakarta')::date < @until_day::date
)
SELECT f.supplier_id::bigint AS supplier_id, f.kind::text AS kind, f.order_id::bigint AS order_id, f.document_id::bigint AS document_id, f.number::text AS number, f.day::date AS day, f.good::numeric(5,2)::text AS good, f.note::text AS note
FROM facts f ORDER BY f.supplier_id, ARRAY_POSITION(ARRAY['DELIVERY', 'QUALITY', 'PRICE', 'ANSWERS'], f.kind), f.day, f.document_id;

-- name: CompaniesWithSuppliers :many
-- Those that have ordered something or asked for prices, for the worker.
SELECT c.id FROM companies c WHERE EXISTS (SELECT 1 FROM pos o WHERE o.company_id = c.id) OR EXISTS (SELECT 1 FROM rfqs r WHERE r.company_id = c.id) ORDER BY c.id;

-- name: SuppliersWithScorecard :many
SELECT supplier_id FROM supplier_scorecards WHERE company_id = @company_id AND month = @month::date;

-- name: LockSupplierForScorecard :exec
-- Versions of scorecards count by supplier.
SELECT 1 FROM suppliers WHERE id = @id AND (company_id = @company_id::bigint OR company_id IS NULL) FOR NO KEY UPDATE;

-- name: AddScorecard :execrows
-- No row when there is one for the month.
INSERT INTO supplier_scorecards (company_id, supplier_id, version, period_start, period_end, month, facts, orders,
    delivery_otif_score, delivery_otif_weight, delivery_otif_sample_size, quality_score, quality_weight, quality_sample_size, price_adherence_score, price_adherence_weight, price_adherence_sample_size,
    rfq_responsiveness_score, rfq_responsiveness_weight, rfq_responsiveness_sample_size, reviewer_assessment_score, reviewer_assessment_weight, overall_score)
SELECT @company_id::bigint, @supplier_id::bigint, (SELECT COALESCE(MAX(x.version), 0) + 1 FROM supplier_scorecards x WHERE x.company_id = @company_id::bigint AND x.supplier_id = @supplier_id::bigint), @month::date, @last_day::date, @month::date, @facts::jsonb, @orders::int,
    NULLIF(@delivery::text, '')::numeric, @weight_delivery::int, @delivery_count::int, NULLIF(@quality::text, '')::numeric, @weight_quality::int, @quality_count::int, NULLIF(@price::text, '')::numeric, @weight_price::int, @price_count::int,
    NULLIF(@answers::text, '')::numeric, @weight_answers::int, @answers_count::int, NULL, @weight_judgement::int, NULLIF(@total::text, '')::numeric
ON CONFLICT (company_id, supplier_id, month) DO NOTHING;

-- name: LockScorecard :one
SELECT s.id, s.supplier_id, s.month, s.status, s.updated_at, COALESCE(s.reviewer_assessment_score::text, '')::text AS judgement,
    COALESCE(s.delivery_otif_score::text, '')::text AS delivery, s.delivery_otif_weight AS weight_delivery, COALESCE(s.quality_score::text, '')::text AS quality, s.quality_weight AS weight_quality, COALESCE(s.price_adherence_score::text, '')::text AS price, s.price_adherence_weight AS weight_price,
    COALESCE(s.rfq_responsiveness_score::text, '')::text AS answers, s.rfq_responsiveness_weight AS weight_answers, s.reviewer_assessment_weight AS weight_judgement
FROM supplier_scorecards s WHERE s.id = @id AND s.company_id = @company_id AND s.month IS NOT NULL FOR UPDATE;

-- name: MeasureScorecard :exec
UPDATE supplier_scorecards SET facts = @facts::jsonb, orders = @orders::int, delivery_otif_score = NULLIF(@delivery::text, '')::numeric, delivery_otif_weight = @weight_delivery::int, delivery_otif_sample_size = @delivery_count::int,
    quality_score = NULLIF(@quality::text, '')::numeric, quality_weight = @weight_quality::int, quality_sample_size = @quality_count::int, price_adherence_score = NULLIF(@price::text, '')::numeric, price_adherence_weight = @weight_price::int, price_adherence_sample_size = @price_count::int,
    rfq_responsiveness_score = NULLIF(@answers::text, '')::numeric, rfq_responsiveness_weight = @weight_answers::int, rfq_responsiveness_sample_size = @answers_count::int, reviewer_assessment_weight = @weight_judgement::int, overall_score = NULLIF(@total::text, '')::numeric, updated_at = NOW()
WHERE id = @id AND company_id = @company_id;

-- name: JudgeScorecard :exec
UPDATE supplier_scorecards SET reviewer_assessment_score = NULLIF(@judgement::text, '')::numeric, note = @note::text, judged_by = @actor_id::bigint, judged_at = NOW(), overall_score = NULLIF(@total::text, '')::numeric, updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: PublishScorecard :exec
UPDATE supplier_scorecards SET status = 'PUBLISHED', published_by = @actor_id::bigint, published_at = NOW(), updated_at = NOW() WHERE id = @id AND company_id = @company_id;

-- name: GetScorecard :one
SELECT s.id, s.supplier_id, v.name AS supplier, s.month, s.status, s.facts, s.orders, s.note, s.updated_at, s.created_at, s.judged_at, s.published_at, COALESCE(NULLIF(j.name, ''), j.email, '')::text AS judge, COALESCE(NULLIF(p.name, ''), p.email, '')::text AS publisher,
    COALESCE(s.reviewer_assessment_score::text, '')::text AS judgement, s.reviewer_assessment_weight AS weight_judgement, COALESCE(s.overall_score::text, '')::text AS total,
    COALESCE(s.delivery_otif_score::text, '')::text AS delivery, s.delivery_otif_weight AS weight_delivery, s.delivery_otif_sample_size AS delivery_count, COALESCE(s.quality_score::text, '')::text AS quality, s.quality_weight AS weight_quality, s.quality_sample_size AS quality_count,
    COALESCE(s.price_adherence_score::text, '')::text AS price, s.price_adherence_weight AS weight_price, s.price_adherence_sample_size AS price_count, COALESCE(s.rfq_responsiveness_score::text, '')::text AS answers, s.rfq_responsiveness_weight AS weight_answers, s.rfq_responsiveness_sample_size AS answers_count
FROM supplier_scorecards s JOIN suppliers v ON v.id = s.supplier_id LEFT JOIN users j ON j.id = s.judged_by LEFT JOIN users p ON p.id = s.published_by
WHERE s.id = @id AND s.company_id = @company_id AND s.month IS NOT NULL;

-- name: ListScorecards :many
SELECT s.id, s.supplier_id, v.name AS supplier, s.month, s.status, s.orders, COALESCE(s.delivery_otif_score::text, '')::text AS delivery, COALESCE(s.quality_score::text, '')::text AS quality, COALESCE(s.price_adherence_score::text, '')::text AS price,
    COALESCE(s.rfq_responsiveness_score::text, '')::text AS answers, COALESCE(s.reviewer_assessment_score::text, '')::text AS judgement, COALESCE(s.overall_score::text, '')::text AS total
FROM supplier_scorecards s JOIN suppliers v ON v.id = s.supplier_id
WHERE s.company_id = @company_id AND s.month IS NOT NULL AND (@supplier_id::bigint = 0 OR s.supplier_id = @supplier_id::bigint) AND (sqlc.narg(month)::date IS NULL OR s.month = sqlc.narg(month)::date) AND (@state::text = '' OR s.status = @state::text)
ORDER BY s.month DESC, v.name, s.id LIMIT @row_limit OFFSET @row_offset;
