-- name: ListContracts :many
-- The contracts of a company, the newest version of each first. State is a status, or ENDING for those that end within
-- their days of notice.
SELECT c.id, c.number, c.version, c.status, c.currency, c.effective_from, c.effective_to, s.name AS supplier, l.products, l.lines,
    COALESCE(c.status = 'ACTIVE' AND c.effective_to - c.renewal_notice_days <= @today::date AND NOT EXISTS (SELECT 1 FROM supplier_contracts n WHERE n.company_id = c.company_id AND n.replaces_id = c.id AND n.status = 'ACTIVE'), FALSE)::boolean AS ending
FROM supplier_contracts c JOIN suppliers s ON s.id = c.supplier_id
CROSS JOIN LATERAL (
    SELECT COUNT(*) AS lines, COALESCE(STRING_AGG(x.sku, ', ' ORDER BY x.sku) FILTER (WHERE x.nr <= 3), '')::text AS products
    FROM (SELECT p.sku, ROW_NUMBER() OVER (ORDER BY p.sku) AS nr FROM contract_price_lines y JOIN products p ON p.id = y.product_id WHERE y.contract_id = c.id GROUP BY p.sku) x
) l
WHERE c.company_id = @company_id AND (@supplier_id::bigint = 0 OR c.supplier_id = @supplier_id::bigint)
    AND (@state::text = '' OR c.status = @state::text
        OR @state::text = 'ENDING' AND c.status = 'ACTIVE' AND c.effective_to - c.renewal_notice_days <= @today::date AND NOT EXISTS (SELECT 1 FROM supplier_contracts n WHERE n.company_id = c.company_id AND n.replaces_id = c.id AND n.status = 'ACTIVE'))
    AND (@search::text = '' OR POSITION(LOWER(@search::text) IN LOWER(c.number || ' ' || s.name)) > 0
        OR EXISTS (SELECT 1 FROM contract_price_lines y JOIN products p ON p.id = y.product_id WHERE y.contract_id = c.id AND POSITION(LOWER(@search::text) IN LOWER(p.sku || ' ' || p.name)) > 0))
ORDER BY c.created_at DESC, c.id DESC LIMIT @row_limit OFFSET @row_offset;

-- name: GetContract :one
SELECT c.*, s.name AS supplier, COALESCE(d.document_number, '')::text AS document, COALESCE(NULLIF(m.name, ''), m.email)::text AS maker, COALESCE(NULLIF(h.name, ''), h.email, '')::text AS changer,
    COALESCE(NULLIF(a.name, ''), a.email, '')::text AS approver, COALESCE(NULLIF(b.name, ''), b.email, '')::text AS mover
FROM supplier_contracts c JOIN suppliers s ON s.id = c.supplier_id JOIN users m ON m.id = c.created_by
LEFT JOIN users h ON h.id = c.changed_by LEFT JOIN users a ON a.id = c.approved_by LEFT JOIN users b ON b.id = c.state_by LEFT JOIN documents d ON d.id = c.document_id
WHERE c.id = @id AND c.company_id = @company_id;

-- name: ContractLines :many
SELECT l.id, l.product_id, p.sku, p.name, u.code AS unit, GREATEST(l.min_quantity, l.moq)::text AS from_quantity, l.unit_price::text AS price, l.lead_time_days AS days,
    COALESCE(l.agreed_quantity::text, '')::text AS agreed_quantity, COALESCE(l.agreed_value::text, '')::text AS agreed_value, l.tolerance_percent::text AS tolerance
FROM contract_price_lines l JOIN products p ON p.id = l.product_id JOIN units u ON u.id = p.unit_id WHERE l.contract_id = $1 ORDER BY p.sku, l.min_quantity, l.id;

-- name: LockContract :one
SELECT * FROM supplier_contracts WHERE id = @id AND company_id = @company_id FOR UPDATE;

-- name: AddContract :one
-- No row when the supplier belongs to another company or is not used any more.
INSERT INTO supplier_contracts (company_id, supplier_id, number, version, replaces_id, currency, effective_from, effective_to, payment_terms, incoterms, renewal_notice_days, document_id, note, created_by, changed_by, written_by)
SELECT @company_id::bigint, s.id, @number::text, @version::int, NULLIF(@replaces_id::bigint, 0), @currency::text, @effective_from::date, sqlc.narg(effective_to)::date, @payment_terms::text, @incoterms::text, @notice_days::int, NULLIF(@document_id::bigint, 0), @note::text, @actor_id::bigint, @actor_id::bigint, ARRAY[@actor_id::bigint]
FROM suppliers s WHERE s.id = @supplier_id AND (s.company_id = @company_id::bigint OR s.company_id IS NULL) AND s.is_active
RETURNING id;

-- name: ChangeContract :execrows
UPDATE supplier_contracts c SET supplier_id = s.id, currency = @currency, effective_from = @effective_from, effective_to = sqlc.narg(effective_to), payment_terms = @payment_terms, incoterms = @incoterms,
    renewal_notice_days = @notice_days, document_id = NULLIF(@document_id::bigint, 0), note = @note, changed_by = @actor_id::bigint,
    written_by = CASE WHEN @actor_id::bigint = ANY(c.written_by) THEN c.written_by ELSE c.written_by || @actor_id::bigint END, updated_at = NOW()
FROM suppliers s
WHERE c.id = @id AND c.company_id = @company_id AND c.status = 'DRAFT' AND s.id = @supplier_id AND (s.company_id = c.company_id OR s.company_id IS NULL) AND (s.is_active OR s.id = c.supplier_id);

-- name: DropContractLines :exec
DELETE FROM contract_price_lines WHERE contract_id = $1;

-- name: AddContractLine :execrows
-- No row when the product belongs to another company.
INSERT INTO contract_price_lines (contract_id, product_id, min_quantity, unit_price, lead_time_days, agreed_quantity, agreed_value, tolerance_percent)
SELECT c.id, p.id, (@from_quantity::text)::numeric, (@price::text)::numeric, @days::int, NULLIF(@agreed_quantity::text, '')::numeric, NULLIF(@agreed_value::text, '')::numeric, (@tolerance::text)::numeric
FROM supplier_contracts c JOIN products p ON p.company_id = c.company_id OR p.company_id IS NULL WHERE c.id = @contract_id AND c.company_id = @company_id AND p.id = @product_id;

-- name: MoveContract :exec
UPDATE supplier_contracts SET status = @to_status::text, state_by = NULLIF(@actor_id::bigint, 0), state_note = @reason, updated_at = NOW(),
    approved_by = CASE WHEN @to_status::text = 'ACTIVE' THEN @actor_id::bigint ELSE approved_by END, approved_at = CASE WHEN @to_status::text = 'ACTIVE' THEN NOW() ELSE approved_at END,
    terminated_at = CASE WHEN @to_status::text = 'TERMINATED' THEN NOW() ELSE terminated_at END
WHERE id = @id AND company_id = @company_id;

-- name: EndContractBefore :exec
-- The version before ends on the day before the new one begins.
UPDATE supplier_contracts SET effective_to = (@day::date) - 1, updated_at = NOW() WHERE id = @id AND company_id = @company_id AND effective_from < @day::date AND (effective_to IS NULL OR effective_to >= @day::date);

-- name: ContractVersions :many
SELECT id, version, status, effective_from, effective_to FROM supplier_contracts WHERE company_id = @company_id AND number = @number ORDER BY version DESC;

-- name: CalledOff :many
-- What orders took from all versions of a contract, by product. Of an order that was closed only what arrived counts. Its
-- value counts in the currency of the contract; orders in another one are told apart.
SELECT l.product_id, SUM(q.qty)::text AS quantity, COALESCE(SUM(ROUND(q.qty * COALESCE(pl.written_price * pl.written_den / pl.written_num, pl.price), 2)) FILTER (WHERE o.currency = c.currency), 0)::text AS value,
    COUNT(DISTINCT o.id) AS orders, (COUNT(*) FILTER (WHERE o.currency <> c.currency))::bigint AS other_currency
FROM supplier_contracts c JOIN contract_price_lines l ON l.contract_id = c.id JOIN po_lines pl ON pl.contract_line_id = l.id
JOIN pos o ON o.id = pl.po_id AND o.company_id = c.company_id AND o.status IN ('APPROVAL', 'APPROVED', 'CLOSED')
LEFT JOIN po_matching_facts f ON f.po_line_id = pl.id AND f.po_id = o.id
CROSS JOIN LATERAL (SELECT CASE WHEN o.status = 'CLOSED' AND NOT o.is_service THEN pl.qty * LEAST(1, COALESCE(f.received_qty, 0) / NULLIF(f.ordered_qty, 0)) ELSE pl.qty END AS qty) q
WHERE c.company_id = @company_id AND c.number = @number GROUP BY l.product_id;

-- name: OrdersOfContract :many
SELECT o.id, o.number, o.status, o.created_at, o.currency, SUM(ROUND(COALESCE(pl.written_qty * pl.written_price, pl.qty * pl.price), 2))::text AS value
FROM supplier_contracts c JOIN contract_price_lines l ON l.contract_id = c.id JOIN po_lines pl ON pl.contract_line_id = l.id JOIN pos o ON o.id = pl.po_id AND o.company_id = c.company_id
WHERE c.company_id = @company_id AND c.number = @number GROUP BY o.id ORDER BY o.id DESC LIMIT 50;

-- name: ContractTerms :many
-- For each product and quantity, by their place in the lists, the line of a contract that counts on a day: one with the
-- supplier if there is any, and otherwise one with somebody else. A line that begins at a larger quantity than is asked
-- for does not apply, and comes only if no other does.
SELECT DISTINCT ON (a.place) a.place::int AS place, l.id AS line_id, c.id AS contract_id, c.number, c.version, c.supplier_id, s.name AS supplier, c.currency, l.unit_price::text AS price, l.lead_time_days AS days,
    l.tolerance_percent::text AS tolerance, step.quantity::text AS from_quantity, step.applies::boolean AS applies
FROM (SELECT p.place, p.product_id, q.quantity::numeric AS quantity FROM UNNEST(@products::bigint[]) WITH ORDINALITY AS p(product_id, place) JOIN UNNEST(@quantities::text[]) WITH ORDINALITY AS q(quantity, place) ON q.place = p.place) a
JOIN contract_price_lines l ON l.product_id = a.product_id
JOIN supplier_contracts c ON c.id = l.contract_id AND c.company_id = @company_id AND c.status = 'ACTIVE' AND c.effective_from <= @day::date AND (c.effective_to IS NULL OR c.effective_to >= @day::date)
JOIN suppliers s ON s.id = c.supplier_id
CROSS JOIN LATERAL (SELECT GREATEST(l.min_quantity, l.moq) AS quantity, GREATEST(l.min_quantity, l.moq) <= a.quantity AS applies) step
ORDER BY a.place, (step.applies AND c.supplier_id = @supplier_id::bigint) DESC, step.applies DESC, (c.supplier_id = @supplier_id::bigint) DESC, (c.currency = @currency::text) DESC,
    c.effective_from DESC, c.id DESC, CASE WHEN step.applies THEN -step.quantity ELSE step.quantity END, l.id;

-- name: DocumentByNumber :one
SELECT id FROM documents WHERE company_id = @company_id AND LOWER(document_number) = LOWER(@number::text);

-- name: EndContracts :many
-- Contracts that are over, for the worker: of all companies.
UPDATE supplier_contracts SET status = 'EXPIRED', state_by = NULL, state_note = '', updated_at = NOW() WHERE status = 'ACTIVE' AND effective_to < @today::date RETURNING id, company_id, number;

-- name: ContractsAboutToEnd :many
-- Those that end within their days of notice, that nothing replaces, and about whose last day nobody has been told.
SELECT c.id, c.company_id, c.number, c.effective_to, s.name AS supplier FROM supplier_contracts c JOIN suppliers s ON s.id = c.supplier_id
WHERE c.status = 'ACTIVE' AND c.effective_to >= @today::date AND c.effective_to - c.renewal_notice_days <= @today::date AND c.notice_for IS DISTINCT FROM c.effective_to
    AND NOT EXISTS (SELECT 1 FROM supplier_contracts n WHERE n.company_id = c.company_id AND n.replaces_id = c.id AND n.status = 'ACTIVE')
ORDER BY c.company_id, c.effective_to, c.id;

-- name: ToldAboutContract :exec
UPDATE supplier_contracts SET notice_for = effective_to WHERE id = @id AND company_id = @company_id;

-- name: GetProcurementSettings :one
SELECT * FROM procurement_settings WHERE company_id = $1;

-- name: SaveProcurementSettings :exec
INSERT INTO procurement_settings (company_id, contract_rule, weight_delivery, weight_quality, weight_price, weight_answers, weight_judgement, updated_by) VALUES (@company_id, @contract_rule, @weight_delivery, @weight_quality, @weight_price, @weight_answers, @weight_judgement, @actor_id)
ON CONFLICT (company_id) DO UPDATE SET contract_rule = EXCLUDED.contract_rule, weight_delivery = EXCLUDED.weight_delivery, weight_quality = EXCLUDED.weight_quality, weight_price = EXCLUDED.weight_price, weight_answers = EXCLUDED.weight_answers, weight_judgement = EXCLUDED.weight_judgement,
    updated_by = EXCLUDED.updated_by, updated_at = NOW();

-- name: SupplierOfOrder :one
SELECT supplier_id FROM pos WHERE id = @id AND company_id = @company_id::bigint;

-- name: OrderToCompare :many
-- The lines of an order, with how many of each product all of them order.
SELECT l.id, l.product_id, p.sku, p.name, COALESCE(l.written_price, l.price)::text AS price, COALESCE(l.written_unit_id, 0)::bigint AS unit_id, COALESCE(l.written_unit, '')::text AS unit, COALESCE(l.written_num, 1)::bigint AS num, COALESCE(l.written_den, 1)::bigint AS den, (SUM(l.qty) OVER (PARTITION BY l.product_id))::text AS quantity, o.supplier_id, o.currency, o.status, o.written_by
FROM pos o JOIN po_lines l ON l.po_id = o.id JOIN products p ON p.id = l.product_id WHERE o.id = @id AND o.company_id = @company_id::bigint ORDER BY l.id;

-- name: OrderUnderContract :exec
UPDATE po_lines l SET contract_line_id = @contract_line_id::bigint FROM pos o WHERE l.id = @id AND o.id = l.po_id AND o.company_id = @company_id::bigint;

-- name: AddOrderDifference :exec
INSERT INTO po_contract_variances (company_id, po_id, po_line_id, contract_id, variance_type, variance_percentage, variance_reason, raised_by)
SELECT o.company_id, o.id, l.id, @contract_id::bigint, @kind::text, NULLIF(@percentage::text, '')::numeric, @reason::text, @actor_id::bigint FROM pos o JOIN po_lines l ON l.po_id = o.id WHERE o.id = @order_id AND l.id = @line_id AND o.company_id = @company_id::bigint;

-- name: OrderDifferences :many
SELECT v.id, v.po_line_id, v.variance_type AS kind, COALESCE(v.variance_percentage::text, '')::text AS percentage, v.variance_reason AS reason, v.approval_status AS status, v.approved_at, v.note,
    COALESCE(v.raised_by, 0)::bigint AS raised_by, COALESCE(NULLIF(u.name, ''), u.email, '')::text AS accepted_by, p.sku, p.name, COALESCE(c.id, 0)::bigint AS contract_id, COALESCE(c.number, '')::text AS contract
FROM po_contract_variances v JOIN po_lines l ON l.id = v.po_line_id JOIN products p ON p.id = l.product_id LEFT JOIN supplier_contracts c ON c.id = v.contract_id LEFT JOIN users u ON u.id = v.approved_by
WHERE v.po_id = @order_id AND v.company_id = @company_id ORDER BY v.id;

-- name: ContractLinesOfOrder :many
SELECT pl.id AS order_line_id, c.id AS contract_id, c.number, c.currency, l.unit_price::text AS price, l.lead_time_days AS days
FROM pos o JOIN po_lines pl ON pl.po_id = o.id JOIN contract_price_lines l ON l.id = pl.contract_line_id JOIN supplier_contracts c ON c.id = l.contract_id WHERE o.id = @order_id AND o.company_id = @company_id::bigint;

-- name: LockOrderToAccept :one
SELECT number, status, written_by FROM pos WHERE id = @id AND company_id = @company_id::bigint FOR UPDATE;

-- name: AcceptOrderDifferences :execrows
UPDATE po_contract_variances SET approval_status = 'APPROVED', approved_by = @actor_id::bigint, approved_at = NOW(), note = @reason, updated_at = NOW() WHERE po_id = @order_id AND company_id = @company_id AND approval_status = 'PENDING';

-- name: ListOrderDifferences :many
-- Orders that differ from contracts and wait to be approved, or that somebody has accepted.
SELECT o.id, o.number, o.status, o.created_at, s.name AS supplier, (COUNT(*) FILTER (WHERE v.approval_status = 'PENDING'))::bigint AS waiting, ARRAY_AGG(v.variance_reason ORDER BY v.id)::text[] AS reasons,
    COALESCE(MAX(NULLIF(u.name, '')), '')::text AS accepted_by, COALESCE(MAX(v.note), '')::text AS note
FROM po_contract_variances v JOIN pos o ON o.id = v.po_id JOIN suppliers s ON s.id = o.supplier_id LEFT JOIN users u ON u.id = v.approved_by
WHERE v.company_id = @company_id AND (@accepted::boolean AND v.approval_status = 'APPROVED' OR NOT @accepted::boolean AND v.approval_status = 'PENDING' AND o.status IN ('DRAFT', 'APPROVAL'))
GROUP BY o.id, s.name ORDER BY o.id DESC LIMIT 200;
