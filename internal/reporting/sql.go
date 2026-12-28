package reporting

// Lines of a document add up to its header, in its own currency and in that of the company: each line gets the difference
// that it makes to the rounded share of all lines up to it. The journal is posted from the header.
//
// Invoices from before the company kept its books here (opening_id) are open, and so in the lists of what is owed. They
// were sold and bought in the old books, and count as neither here.

const salesSQL = `WITH docs AS (
	SELECT 'INVOICE' AS kind, 1 AS sign, i.id, i.number, i.customer_id, i.currency::text AS currency, i.total, ROUND(i.tax_amount, 2) AS tax, COALESCE(i.posted_at, i.created_at)::date AS day,
		CASE WHEN i.base_amount > 0 THEN i.base_amount WHEN i.base_currency IS NOT NULL AND i.base_currency <> i.currency THEN 0 ELSE i.total END AS base, i.total AS whole
	FROM ar_invoices i JOIN customers c ON c.id = i.customer_id
	WHERE c.company_id = $1 AND i.opening_id IS NULL AND (i.status IN ('POSTED', 'PAID') OR (i.status = 'VOID' AND i.posted_at IS NOT NULL))
	UNION ALL
	SELECT 'VOID', -1, i.id, i.number, i.customer_id, i.currency::text, i.total, ROUND(i.tax_amount, 2), i.voided_at::date,
		CASE WHEN i.base_amount > 0 THEN i.base_amount WHEN i.base_currency IS NOT NULL AND i.base_currency <> i.currency THEN 0 ELSE i.total END, i.total
	FROM ar_invoices i JOIN customers c ON c.id = i.customer_id WHERE c.company_id = $1 AND i.status = 'VOID' AND i.posted_at IS NOT NULL
), invoiced AS (
	SELECT d.kind, d.sign, d.number, d.customer_id, d.currency, d.day, l.product_id, COALESCE(l.quantity, 0) AS quantity,
		d.total - d.tax AS net, d.tax, d.base, d.whole, d.total, COALESCE(l.subtotal, 1) AS part, COALESCE(l.tax_amount, 1) AS tax_part,
		SUM(COALESCE(l.subtotal, 1)) OVER w AS parts, SUM(COALESCE(l.subtotal, 1)) OVER upto AS upto, SUM(COALESCE(l.tax_amount, 1)) OVER w AS tax_parts, SUM(COALESCE(l.tax_amount, 1)) OVER upto AS tax_upto, ROW_NUMBER() OVER upto AS place
	FROM docs d LEFT JOIN ar_invoice_lines l ON l.ar_invoice_id = d.id WHERE d.day BETWEEN $2::date AND $3::date
	WINDOW w AS (PARTITION BY d.kind, d.id), upto AS (PARTITION BY d.kind, d.id ORDER BY l.id)
), notes AS (
	SELECT n.kind, n.sign, n.number, n.customer_id, n.currency, n.day, l.product_id, COALESCE(l.quantity, 0) AS quantity,
		n.total - n.tax AS net, n.tax, n.base, n.whole, n.total, COALESCE(l.subtotal, 1) AS part, COALESCE(l.tax_amount, 1) AS tax_part,
		SUM(COALESCE(l.subtotal, 1)) OVER w AS parts, SUM(COALESCE(l.subtotal, 1)) OVER upto AS upto, SUM(COALESCE(l.tax_amount, 1)) OVER w AS tax_parts, SUM(COALESCE(l.tax_amount, 1)) OVER upto AS tax_upto, ROW_NUMBER() OVER upto AS place
	FROM (
		SELECT k.kind, k.sign, n.id, n.number, n.customer_id, n.currency::text AS currency, n.total, ROUND(n.tax_amount, 2) AS tax, k.day,
			CASE WHEN i.base_amount > 0 THEN i.base_amount WHEN i.base_currency IS NOT NULL AND i.base_currency <> i.currency THEN 0 ELSE i.total END AS base, i.total AS whole
		FROM ar_credit_notes n JOIN customers c ON c.id = n.customer_id JOIN ar_invoices i ON i.id = n.ar_invoice_id
		CROSS JOIN LATERAL (VALUES ('CREDIT', -1, n.posted_at::date, n.status IN ('POSTED', 'VOID')), ('CREDIT_VOID', 1, n.voided_at::date, n.status = 'VOID')) k(kind, sign, day, counts)
		WHERE c.company_id = $1 AND i.opening_id IS NULL AND k.counts AND n.posted_at IS NOT NULL
	) n LEFT JOIN ar_credit_note_lines l ON l.ar_credit_note_id = n.id WHERE n.day BETWEEN $2::date AND $3::date
	WINDOW w AS (PARTITION BY n.kind, n.id), upto AS (PARTITION BY n.kind, n.id ORDER BY l.id)
), shares AS (
	SELECT a.kind, a.sign, a.number, a.customer_id, a.currency, a.day, a.product_id, a.quantity, a.total, a.whole, a.base,
		CASE WHEN a.parts = 0 THEN CASE a.place WHEN 1 THEN a.net ELSE 0 END ELSE ROUND(a.net * a.upto / a.parts, 2) - ROUND(a.net * (a.upto - a.part) / a.parts, 2) END AS net,
		CASE WHEN a.tax_parts = 0 THEN CASE a.place WHEN 1 THEN a.tax ELSE 0 END ELSE ROUND(a.tax * a.tax_upto / a.tax_parts, 2) - ROUND(a.tax * (a.tax_upto - a.tax_part) / a.tax_parts, 2) END AS tax,
		CASE WHEN a.whole = 0 THEN 0 ELSE ROUND(a.total * a.base / a.whole, 2) - ROUND(a.tax * a.base / a.whole, 2) END AS net_base, a.part, a.parts, a.upto, a.place
	FROM (SELECT * FROM invoiced UNION ALL SELECT * FROM notes) a
), sold AS (
	SELECT s.day, s.kind, s.number, c.code AS customer_code, c.name AS customer, s.product_id, s.sign * s.quantity AS quantity, s.sign * s.net AS net, s.sign * s.tax AS tax, s.currency,
		s.sign * CASE WHEN s.parts = 0 THEN CASE s.place WHEN 1 THEN s.net_base ELSE 0 END ELSE ROUND(s.net_base * s.upto / s.parts, 2) - ROUND(s.net_base * (s.upto - s.part) / s.parts, 2) END AS net_base
	FROM shares s JOIN customers c ON c.id = s.customer_id
	UNION ALL
	SELECT COALESCE(t.completed_at, t.created_at)::date, 'TILL', t.number, '', '', l.product_id, l.quantity, ROUND(COALESCE(l.written_qty * l.written_price, l.quantity * l.unit_price) - l.discount, 2), l.tax_amount, t.currency::text, ROUND(COALESCE(l.written_qty * l.written_price, l.quantity * l.unit_price) - l.discount, 2)
	FROM pos_tickets t JOIN pos_ticket_lines l ON l.ticket_id = t.id WHERE $4::boolean AND t.company_id = $1 AND t.status IN ('COMPLETED', 'REFUNDED') AND COALESCE(t.completed_at, t.created_at)::date BETWEEN $2::date AND $3::date
	UNION ALL
	SELECT r.created_at::date, 'TILL_RETURN', t.number, '', '', l.product_id, -b.quantity, -b.amount, -b.tax_amount, t.currency::text, -b.amount
	FROM pos_refunds r JOIN pos_tickets t ON t.id = r.ticket_id JOIN pos_refund_lines b ON b.refund_id = r.id JOIN pos_ticket_lines l ON l.id = b.ticket_line_id
	WHERE $4::boolean AND t.company_id = $1 AND r.created_at::date BETWEEN $2::date AND $3::date
	UNION ALL
	SELECT COALESCE(r.day, t.completed_at::date, t.created_at::date), 'TILL_RETURN', t.number, '', '', l.product_id, -l.quantity, -ROUND(COALESCE(l.written_qty * l.written_price, l.quantity * l.unit_price) - l.discount, 2), -l.tax_amount, t.currency::text, -ROUND(COALESCE(l.written_qty * l.written_price, l.quantity * l.unit_price) - l.discount, 2)
	FROM pos_tickets t JOIN pos_ticket_lines l ON l.ticket_id = t.id LEFT JOIN LATERAL (SELECT MIN(x.created_at)::date AS day FROM pos_refunds x WHERE x.ticket_id = t.id) r ON TRUE
	WHERE $4::boolean AND t.company_id = $1 AND t.status = 'REFUNDED' AND COALESCE(r.day, t.completed_at::date, t.created_at::date) BETWEEN $2::date AND $3::date
		AND NOT EXISTS (SELECT 1 FROM pos_refunds x JOIN pos_refund_lines b ON b.refund_id = x.id WHERE x.ticket_id = t.id)
)
SELECT s.day, TO_CHAR(s.day, 'YYYY-MM'), s.kind, s.number, s.customer_code, s.customer, p.sku, p.name, g.name, s.quantity, u.code, s.net, s.tax, s.currency, s.net_base
FROM sold s LEFT JOIN products p ON p.id = s.product_id LEFT JOIN categories g ON g.id = p.category_id LEFT JOIN units u ON u.id = p.unit_id
ORDER BY s.day, s.number, s.kind, p.sku`

const openOrdersSQL = `SELECT o.doc_number, o.order_date, o.expected_delivery_date, GREATEST(CURRENT_DATE - o.expected_delivery_date, 0), c.code, c.name, p.sku, p.name, g.name,
	l.quantity, l.quantity - l.quantity_delivered, l.uom, ROUND((l.line_total - l.tax_amount) * (l.quantity - l.quantity_delivered) / l.quantity, 2), o.currency
FROM sales_orders o JOIN sales_order_lines l ON l.sales_order_id = o.id JOIN customers c ON c.id = o.customer_id JOIN products p ON p.id = l.product_id LEFT JOIN categories g ON g.id = p.category_id
WHERE o.company_id = $1 AND o.status IN ('CONFIRMED', 'PROCESSING') AND l.quantity > l.quantity_delivered
ORDER BY o.expected_delivery_date NULLS LAST, o.doc_number, l.line_order, l.id`

const purchasesSQL = `WITH docs AS (
	SELECT k.kind, k.sign, i.id, i.number, i.supplier_id, i.currency::text AS currency, i.total, ROUND(i.tax_amount, 2) AS tax, k.day,
		CASE WHEN i.base_amount > 0 THEN i.base_amount WHEN i.base_currency IS NOT NULL AND i.base_currency <> i.currency THEN 0 ELSE i.total END AS base, i.total AS whole
	FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id
	CROSS JOIN LATERAL (VALUES ('INVOICE', 1, COALESCE(i.posted_at::date, i.issued_at), i.status IN ('POSTED', 'PAID') OR (i.status = 'VOID' AND i.posted_at IS NOT NULL)), ('VOID', -1, i.voided_at::date, i.status = 'VOID' AND i.posted_at IS NOT NULL)) k(kind, sign, day, counts)
	WHERE COALESCE(i.company_id, s.company_id) = $1 AND i.opening_id IS NULL AND k.counts AND k.day BETWEEN $2::date AND $3::date
), notes AS (
	SELECT k.kind, k.sign, n.id, n.number, n.supplier_id, n.currency::text AS currency, n.total, ROUND(n.tax_amount, 2) AS tax, k.day,
		CASE WHEN i.base_amount > 0 THEN i.base_amount WHEN i.base_currency IS NOT NULL AND i.base_currency <> i.currency THEN 0 ELSE i.total END AS base, i.total AS whole
	FROM ap_debit_notes n JOIN ap_invoices i ON i.id = n.ap_invoice_id JOIN suppliers s ON s.id = n.supplier_id
	CROSS JOIN LATERAL (VALUES ('DEBIT', -1, n.posted_at::date, n.status IN ('POSTED', 'VOID')), ('DEBIT_VOID', 1, n.voided_at::date, n.status = 'VOID')) k(kind, sign, day, counts)
	WHERE COALESCE(n.company_id, i.company_id, s.company_id) = $1 AND i.opening_id IS NULL AND k.counts AND n.posted_at IS NOT NULL AND k.day BETWEEN $2::date AND $3::date
), lines AS (
	SELECT d.*, l.id AS line, l.product_id, l.quantity, l.subtotal, l.tax_amount FROM docs d LEFT JOIN ap_invoice_lines l ON l.ap_invoice_id = d.id
	UNION ALL
	SELECT n.*, l.id, l.product_id, l.quantity, l.subtotal, l.tax_amount FROM notes n LEFT JOIN ap_debit_note_lines l ON l.ap_debit_note_id = n.id
), counted AS (
	SELECT a.kind, a.sign, a.number, a.supplier_id, a.currency, a.day, a.product_id, COALESCE(a.quantity, 0) AS quantity, a.total - a.tax AS net, a.tax,
		CASE WHEN a.whole = 0 THEN 0 ELSE ROUND(a.total * a.base / a.whole, 2) - ROUND(a.tax * a.base / a.whole, 2) END AS net_base, COALESCE(a.subtotal, 1) AS part, COALESCE(a.tax_amount, 1) AS tax_part,
		SUM(COALESCE(a.subtotal, 1)) OVER w AS parts, SUM(COALESCE(a.subtotal, 1)) OVER upto AS upto, SUM(COALESCE(a.tax_amount, 1)) OVER w AS tax_parts, SUM(COALESCE(a.tax_amount, 1)) OVER upto AS tax_upto, ROW_NUMBER() OVER upto AS place
	FROM lines a WINDOW w AS (PARTITION BY a.kind, a.id), upto AS (PARTITION BY a.kind, a.id ORDER BY a.line)
)
SELECT a.day, TO_CHAR(a.day, 'YYYY-MM'), a.kind, a.number, s.code, s.name, p.sku, p.name, g.name, a.sign * a.quantity, u.code,
	a.sign * CASE WHEN a.parts = 0 THEN CASE a.place WHEN 1 THEN a.net ELSE 0 END ELSE ROUND(a.net * a.upto / a.parts, 2) - ROUND(a.net * (a.upto - a.part) / a.parts, 2) END,
	a.sign * CASE WHEN a.tax_parts = 0 THEN CASE a.place WHEN 1 THEN a.tax ELSE 0 END ELSE ROUND(a.tax * a.tax_upto / a.tax_parts, 2) - ROUND(a.tax * (a.tax_upto - a.tax_part) / a.tax_parts, 2) END,
	a.currency, a.sign * CASE WHEN a.parts = 0 THEN CASE a.place WHEN 1 THEN a.net_base ELSE 0 END ELSE ROUND(a.net_base * a.upto / a.parts, 2) - ROUND(a.net_base * (a.upto - a.part) / a.parts, 2) END
FROM counted a JOIN suppliers s ON s.id = a.supplier_id LEFT JOIN products p ON p.id = a.product_id LEFT JOIN categories g ON g.id = p.category_id LEFT JOIN units u ON u.id = p.unit_id
ORDER BY a.day, a.number, a.kind, p.sku`

// An order that was approved after the day that it was expected says nothing about the supplier, as in the scorecards.
const leadTimeSQL = `SELECT r.day, TO_CHAR(r.day, 'YYYY-MM'), s.code, s.name, r.po, r.number, p.sku, p.name, g.name, r.ordered, r.expected, r.day - r.ordered,
	CASE WHEN r.ordered <= r.expected THEN GREATEST(r.day - r.expected, 0) END, (r.ordered <= r.expected AND r.day <= r.expected)::int, (r.ordered <= r.expected AND r.day > r.expected)::int, r.qty, u.code
FROM (
	SELECT x.received_at::date AS day, x.supplier_id, o.number AS po, x.number, l.product_id, COALESCE(o.approved_at, o.created_at)::date AS ordered, o.expected_date AS expected, l.qty, l.id
	FROM grns x JOIN pos o ON o.id = x.po_id AND o.company_id = x.company_id JOIN grn_lines l ON l.grn_id = x.id
	WHERE x.company_id = $1 AND x.status = 'POSTED' AND x.received_at::date BETWEEN $2::date AND $3::date
) r JOIN suppliers s ON s.id = r.supplier_id JOIN products p ON p.id = r.product_id LEFT JOIN categories g ON g.id = p.category_id LEFT JOIN units u ON u.id = p.unit_id
ORDER BY r.day, r.number, r.id`

// What was used left for a sale, for maintenance, or for production; what came back is taken off. Goods in the hands of
// production were counted when they left the store, and count once.
const stockTurnoverSQL = `WITH moves AS (
	SELECT k.id, k.warehouse_id, k.product_id, k.qty_in, k.qty_out, k.unit_cost, k.balance_cost, k.posted_at::date AS day,
		(t.ref_module IN ('DELIVERY', 'RETURN_DELIVERY', 'SALES.DO', 'POS', 'WMS', 'DISTRIBUTION', 'MAINTENANCE') OR (t.ref_module = 'MRP' AND k.tx_code ~ '^MRP-(ISSUE|RETURN|SCRAP)-'))
			AND NOT EXISTS (SELECT 1 FROM mrp_wip_locations x WHERE x.company_id = $1 AND x.wip_warehouse_id = k.warehouse_id) AS used
	FROM inventory_cards k JOIN inventory_tx t ON t.id = k.tx_id JOIN warehouses w ON w.id = k.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE b.company_id = $1 AND k.posted_at::date <= $3::date
), counted AS (
	SELECT m.warehouse_id, m.product_id, COALESCE(SUM(m.qty_in - m.qty_out) FILTER (WHERE m.day < $2::date), 0) AS opening, COALESCE(SUM(m.qty_in) FILTER (WHERE m.day >= $2::date), 0) AS came_in, COALESCE(SUM(m.qty_out) FILTER (WHERE m.day >= $2::date), 0) AS went_out,
		SUM(m.qty_in - m.qty_out) AS closing, COALESCE(SUM(m.qty_out - m.qty_in) FILTER (WHERE m.used AND m.day >= $2::date), 0) AS used, COALESCE(SUM((m.qty_out - m.qty_in) * m.unit_cost) FILTER (WHERE m.used AND m.day >= $2::date), 0) AS cost,
		COALESCE((ARRAY_AGG(m.balance_cost ORDER BY m.id DESC) FILTER (WHERE m.day < $2::date))[1], 0) AS cost_before, (ARRAY_AGG(m.balance_cost ORDER BY m.id DESC))[1] AS cost_after
	FROM moves m GROUP BY m.warehouse_id, m.product_id
)
SELECT w.name, p.sku, p.name, g.name, m.opening, m.came_in, m.went_out, m.closing, m.used, u.code, ROUND(m.opening * m.cost_before, 2), ROUND(m.closing * m.cost_after, 2), ROUND(m.cost, 2)
FROM counted m JOIN warehouses w ON w.id = m.warehouse_id JOIN products p ON p.id = m.product_id LEFT JOIN categories g ON g.id = p.category_id LEFT JOIN units u ON u.id = p.unit_id
WHERE m.opening <> 0 OR m.came_in <> 0 OR m.went_out <> 0
ORDER BY w.name, p.sku`

const idleStockSQL = `SELECT w.name, p.sku, p.name, g.name, m.qty, u.code, ROUND(m.qty * m.cost, 2), m.last_used, m.last_in, $2::date - COALESCE(m.last_used, m.first_in)
FROM (
	SELECT k.warehouse_id, k.product_id, SUM(k.qty_in - k.qty_out) AS qty, (ARRAY_AGG(k.balance_cost ORDER BY k.id DESC))[1] AS cost, MAX(k.posted_at::date) FILTER (WHERE k.qty_in > 0) AS last_in, MIN(k.posted_at::date) AS first_in,
		MAX(k.posted_at::date) FILTER (WHERE k.qty_out > 0 AND (t.ref_module IN ('DELIVERY', 'SALES.DO', 'POS', 'WMS', 'DISTRIBUTION', 'MAINTENANCE') OR t.ref_module LIKE 'MRP%')) AS last_used
	FROM inventory_cards k JOIN inventory_tx t ON t.id = k.tx_id JOIN warehouses w ON w.id = k.warehouse_id JOIN branches b ON b.id = w.branch_id
	WHERE b.company_id = $1 AND k.posted_at::date <= $2::date GROUP BY k.warehouse_id, k.product_id
) m JOIN warehouses w ON w.id = m.warehouse_id JOIN products p ON p.id = m.product_id LEFT JOIN categories g ON g.id = p.category_id LEFT JOIN units u ON u.id = p.unit_id
WHERE m.qty > 0
ORDER BY w.name, p.sku`

// The same sums as in the ageing report (sql/queries/aging.sql), by document.
const receivablesSQL = `SELECT o.code, o.name, o.number, o.issued, o.due, GREATEST(o.days, 0), CASE WHEN o.number IS NULL THEN '-' WHEN o.days <= 0 THEN '0' WHEN o.days <= 30 THEN '1' WHEN o.days <= 60 THEN '2' WHEN o.days <= 90 THEN '3' ELSE '4' END, o.amount, o.currency, ROUND(o.amount * o.rate, 2)
FROM (
	SELECT c.code, c.name, i.number, COALESCE(i.issued_on, COALESCE(i.posted_at, i.created_at)::date) AS issued, i.due_at::date AS due, $2::date - i.due_at::date AS days, i.currency::text AS currency, COALESCE(i.fx_rate, 1) AS rate,
		GREATEST(CASE WHEN i.status = 'PAID' THEN 0 ELSE i.total - s.amount END + s.later, 0) AS amount
	FROM ar_invoices i JOIN customers c ON c.id = i.customer_id
	CROSS JOIN LATERAL (
		SELECT COALESCE(SUM(x.amount), 0) AS amount, COALESCE(SUM(x.amount) FILTER (WHERE x.day > $2::date), 0) AS later FROM (
			SELECT a.amount, COALESCE(a.applied_on, p.paid_at::date) AS day FROM ar_payment_allocations a JOIN ar_payments p ON p.id = a.ar_payment_id WHERE a.ar_invoice_id = i.id
			UNION ALL SELECT a.amount, COALESCE(n.posted_at, a.created_at)::date FROM ar_credit_note_allocations a JOIN ar_credit_notes n ON n.id = a.ar_credit_note_id WHERE a.ar_invoice_id = i.id
		) x
	) s
	WHERE c.company_id = $1 AND i.status <> 'DRAFT' AND COALESCE(i.posted_at, i.created_at)::date <= $2::date AND (i.status <> 'VOID' OR i.voided_at::date > $2::date)
	UNION ALL
	SELECT c.code, c.name, NULL, NULL, NULL, NULL, m.currency, m.rate, -m.amount FROM unused_money($2::date) m JOIN customers c ON c.id = m.party_id AND c.company_id = m.company_id WHERE m.side = 'ar' AND m.company_id = $1 AND m.advance_account_id IS NULL
) o WHERE o.amount <> 0
ORDER BY o.name, o.due, o.number`

const payablesSQL = `SELECT o.code, o.name, o.number, o.issued, o.due, GREATEST(o.days, 0), CASE WHEN o.number IS NULL THEN '-' WHEN o.days <= 0 THEN '0' WHEN o.days <= 30 THEN '1' WHEN o.days <= 60 THEN '2' WHEN o.days <= 90 THEN '3' ELSE '4' END, o.amount, o.currency, ROUND(o.amount * o.rate, 2)
FROM (
	SELECT v.code, v.name, i.number, CASE WHEN i.opening_id IS NULL THEN COALESCE(i.posted_at::date, i.issued_at) ELSE i.issued_at END AS issued, COALESCE(i.due_at, i.issued_at) AS due, $2::date - COALESCE(i.due_at, i.issued_at) AS days, i.currency::text AS currency, COALESCE(i.fx_rate, 1) AS rate,
		GREATEST(CASE WHEN i.status = 'PAID' THEN 0 ELSE i.total - s.amount END + s.later, 0) AS amount
	FROM ap_invoices i JOIN suppliers v ON v.id = i.supplier_id
	CROSS JOIN LATERAL (
		SELECT COALESCE(SUM(x.amount), 0) AS amount, COALESCE(SUM(x.amount) FILTER (WHERE x.day > $2::date), 0) AS later FROM (
			SELECT a.amount, COALESCE(a.applied_on, p.paid_at) AS day FROM ap_payment_allocations a JOIN ap_payments p ON p.id = a.ap_payment_id WHERE a.ap_invoice_id = i.id
			UNION ALL SELECT a.amount, COALESCE(n.posted_at, a.created_at)::date FROM ap_debit_note_allocations a JOIN ap_debit_notes n ON n.id = a.ap_debit_note_id WHERE a.ap_invoice_id = i.id
		) x
	) s
	WHERE COALESCE(i.company_id, v.company_id) = $1 AND i.status <> 'DRAFT' AND COALESCE(i.posted_at::date, i.issued_at) <= $2::date AND (i.status <> 'VOID' OR i.voided_at::date > $2::date)
	UNION ALL
	SELECT v.code, v.name, NULL, NULL, NULL, NULL, m.currency, m.rate, -m.amount FROM unused_money($2::date) m JOIN suppliers v ON v.id = m.party_id WHERE m.side = 'ap' AND m.company_id = $1 AND m.advance_account_id IS NULL
) o WHERE o.amount <> 0
ORDER BY o.name, o.due, o.number`

const customerAdvancesSQL = `SELECT c.code, c.name, p.number, p.paid_at::date, o.doc_number, a.code || ' ' || a.name, m.amount, m.vat, m.currency, ROUND(m.amount * m.rate, 2) - m.vat_base
FROM unused_money($2::date) m JOIN ar_payments p ON p.id = m.payment_id JOIN customers c ON c.id = m.party_id JOIN accounts a ON a.id = m.advance_account_id LEFT JOIN sales_orders o ON o.id = p.sales_order_id AND o.company_id = m.company_id
WHERE m.side = 'ar' AND m.company_id = $1 AND m.amount <> 0 ORDER BY c.name, p.paid_at, p.number`

const supplierAdvancesSQL = `SELECT v.code, v.name, p.number, p.paid_at, o.number, a.code || ' ' || a.name, m.amount, m.vat, m.currency, ROUND(m.amount * m.rate, 2) - m.vat_base
FROM unused_money($2::date) m JOIN ap_payments p ON p.id = m.payment_id JOIN suppliers v ON v.id = m.party_id JOIN accounts a ON a.id = m.advance_account_id LEFT JOIN pos o ON o.id = p.purchase_order_id AND o.company_id = m.company_id
WHERE m.side = 'ap' AND m.company_id = $1 AND m.amount <> 0 ORDER BY v.name, p.paid_at, p.number`

const ledgerSQL = `SELECT a.code, a.name, a.type::text, l.month, d.name, k.name, l.debit, l.credit, l.debit - l.credit, CASE WHEN a.type IN ('REVENUE', 'EXPENSE') THEN l.credit - l.debit ELSE 0 END
FROM (
	SELECT x.account_id, TO_CHAR(e.date, 'YYYY-MM') AS month, x.department_id, x.cost_center_id, SUM(x.debit) AS debit, SUM(x.credit) AS credit
	FROM journal_entries e JOIN journal_lines x ON x.je_id = e.id WHERE e.company_id = $1 AND e.status = 'POSTED' AND e.date BETWEEN $2::date AND $3::date GROUP BY 1, 2, 3, 4
) l JOIN accounts a ON a.id = l.account_id LEFT JOIN departments d ON d.id = l.department_id AND d.company_id = $1 LEFT JOIN cost_centers k ON k.id = l.cost_center_id AND k.company_id = $1
ORDER BY a.code, l.month, d.name, k.name`

const budgetSQL = `SELECT a.code, a.name, a.type::text, x.month, x.planned, x.actual, x.actual - x.planned
FROM (
	SELECT COALESCE(p.account_id, b.account_id) AS account_id, COALESCE(p.month, b.month) AS month, COALESCE(p.amount, 0) AS planned, COALESCE(b.amount, 0) AS actual
	FROM (
		SELECT g.account_id, TO_CHAR(MAKE_DATE(g.period_year, g.period_month, 1), 'YYYY-MM') AS month, SUM(g.amount) AS amount FROM accounting_budgets g
		WHERE g.company_id = $1 AND MAKE_DATE(g.period_year, g.period_month, 1) BETWEEN DATE_TRUNC('month', $2::date) AND $3::date GROUP BY 1, 2
	) p FULL JOIN (
		SELECT l.account_id, TO_CHAR(e.date, 'YYYY-MM') AS month, SUM(CASE WHEN c.type = 'REVENUE' THEN l.credit - l.debit ELSE l.debit - l.credit END) AS amount
		FROM journal_entries e JOIN journal_lines l ON l.je_id = e.id JOIN accounts c ON c.id = l.account_id AND c.type IN ('REVENUE', 'EXPENSE')
		WHERE e.company_id = $1 AND e.status = 'POSTED' AND e.date >= DATE_TRUNC('month', $2::date) AND e.date < DATE_TRUNC('month', $3::date) + INTERVAL '1 month' GROUP BY 1, 2
	) b ON b.account_id = p.account_id AND b.month = p.month
) x JOIN accounts a ON a.id = x.account_id WHERE a.type IN ('REVENUE', 'EXPENSE')
ORDER BY a.code, x.month`

const productionSQL = `SELECT o.number, s.name, c.name, p.sku, p.name, g.name, s.scheduled_end_at::date, TO_CHAR(s.scheduled_end_at, 'YYYY-MM'), s.completed_at::date,
	(s.completed_at IS NOT NULL AND s.completed_at <= s.scheduled_end_at)::int, (s.completed_at IS NOT NULL AND s.completed_at > s.scheduled_end_at)::int, (s.completed_at IS NULL)::int
FROM mrp_work_order_operations s JOIN mrp_work_orders o ON o.id = s.work_order_id JOIN mrp_work_centers c ON c.id = s.work_center_id JOIN products p ON p.id = o.product_id LEFT JOIN categories g ON g.id = p.category_id
WHERE s.company_id = $1 AND o.company_id = $1 AND o.status <> 'CANCELLED' AND s.scheduled_end_at::date BETWEEN $2::date AND $3::date
ORDER BY s.scheduled_end_at, o.number, s.sequence`

// The department and the employment are those of that day, as in the reports of the personnel department.
const headcountSQL = `SELECT d.name, COALESCE(j.employment_type, e.employment_type), COUNT(*)
FROM hr_employees e
LEFT JOIN LATERAL (
	SELECT h.department_id, h.employment_type, h.status FROM hr_employee_job_history h
	WHERE h.company_id = $1 AND h.employee_id = e.id AND h.valid_from <= $2::date AND (h.valid_to IS NULL OR h.valid_to >= $2::date) ORDER BY h.valid_from DESC LIMIT 1
) j ON TRUE
LEFT JOIN hr_departments d ON d.company_id = $1 AND d.id = CASE WHEN j.status IS NULL THEN e.department_id ELSE j.department_id END
WHERE e.company_id = $1 AND e.hire_date <= $2::date AND (e.termination_date IS NULL OR e.termination_date >= $2::date) AND COALESCE(j.status, e.status) = 'ACTIVE'
GROUP BY 1, 2 ORDER BY 1, 2`

const contractEndsSQL = `SELECT x.day, x.kind, x.employee_number, x.name, d.name
FROM (
	SELECT e.employee_number, e.name, e.department_id, 'CONTRACT' AS kind, e.contract_end_date AS day FROM hr_employees e WHERE e.company_id = $1 AND e.status = 'ACTIVE' AND e.termination_date IS NULL
	UNION ALL SELECT e.employee_number, e.name, e.department_id, 'PROBATION', e.probation_end_date FROM hr_employees e WHERE e.company_id = $1 AND e.status = 'ACTIVE' AND e.termination_date IS NULL
) x LEFT JOIN hr_departments d ON d.id = x.department_id AND d.company_id = $1
WHERE x.day BETWEEN $2::date AND $3::date
ORDER BY x.day, x.name, x.kind`
