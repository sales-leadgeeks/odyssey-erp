-- The older release reads the base unit: quantities stay exact, and prices are those per base unit, rounded. What a line was
-- written in, the values of receipts and the units themselves are lost. Save them first if somebody needs them:
--   SELECT u.*, p.sku FROM product_units u JOIN products p ON p.id = u.product_id;
-- Locks: as the way up. After 5 seconds of waiting it gives up and has changed nothing.
SET lock_timeout = '5s';
DROP VIEW po_matching_facts;
DROP VIEW po_line_progress;
CREATE VIEW po_line_progress AS
 SELECT pol.id AS po_line_id,
    pol.po_id,
    pol.product_id,
    pol.qty AS ordered_qty,
    pol.price AS unit_price,
    (pol.qty * pol.price) AS ordered_amount,
    COALESCE(grn_agg.received_qty, (0)::numeric) AS received_qty,
    COALESCE(ap_agg.invoiced_qty, (0)::numeric) AS invoiced_qty,
    COALESCE(ap_agg.invoiced_amount, (0)::numeric) AS invoiced_amount,
    COALESCE(ap_agg.tax_amount, (0)::numeric) AS invoiced_tax,
    COALESCE(pay_agg.paid_amount, (0)::numeric) AS paid_amount
   FROM (((po_lines pol
     LEFT JOIN ( SELECT gl.product_id,
            g.po_id,
            sum(gl.qty) AS received_qty
           FROM (grn_lines gl
             JOIN grns g ON ((gl.grn_id = g.id)))
          WHERE (g.status = 'POSTED'::text)
          GROUP BY gl.product_id, g.po_id) grn_agg ON (((grn_agg.po_id = pol.po_id) AND (grn_agg.product_id = pol.product_id))))
     LEFT JOIN ( SELECT COALESCE(al.po_line_id, ( SELECT pl2.id
                   FROM ((po_lines pl2
                     JOIN grns g2 ON ((g2.po_id = pl2.po_id)))
                     JOIN grn_lines gl2 ON (((gl2.grn_id = g2.id) AND (gl2.product_id = pl2.product_id))))
                  WHERE (gl2.id = al.grn_line_id)
                 LIMIT 1)) AS po_line_id,
            sum(al.quantity) AS invoiced_qty,
            sum(al.subtotal) AS invoiced_amount,
            sum(al.tax_amount) AS tax_amount
           FROM (ap_invoice_lines al
             JOIN ap_invoices ai ON ((al.ap_invoice_id = ai.id)))
          WHERE (ai.status = ANY (ARRAY['POSTED'::text, 'PAID'::text]))
          GROUP BY COALESCE(al.po_line_id, ( SELECT pl2.id
                   FROM ((po_lines pl2
                     JOIN grns g2 ON ((g2.po_id = pl2.po_id)))
                     JOIN grn_lines gl2 ON (((gl2.grn_id = g2.id) AND (gl2.product_id = pl2.product_id))))
                  WHERE (gl2.id = al.grn_line_id)
                 LIMIT 1))) ap_agg ON ((ap_agg.po_line_id = pol.id)))
     LEFT JOIN ( SELECT COALESCE(al2.po_line_id, ( SELECT pl2.id
                   FROM ((po_lines pl2
                     JOIN grns g2 ON ((g2.po_id = pl2.po_id)))
                     JOIN grn_lines gl2 ON (((gl2.grn_id = g2.id) AND (gl2.product_id = pl2.product_id))))
                  WHERE (gl2.id = al2.grn_line_id)
                 LIMIT 1)) AS po_line_id,
            sum((pa.amount * (al2.total / NULLIF(ai2.total, (0)::numeric)))) AS paid_amount
           FROM ((ap_payment_allocations pa
             JOIN ap_invoices ai2 ON ((pa.ap_invoice_id = ai2.id)))
             JOIN ap_invoice_lines al2 ON ((al2.ap_invoice_id = ai2.id)))
          GROUP BY COALESCE(al2.po_line_id, ( SELECT pl2.id
                   FROM ((po_lines pl2
                     JOIN grns g2 ON ((g2.po_id = pl2.po_id)))
                     JOIN grn_lines gl2 ON (((gl2.grn_id = g2.id) AND (gl2.product_id = pl2.product_id))))
                  WHERE (gl2.id = al2.grn_line_id)
                 LIMIT 1))) pay_agg ON ((pay_agg.po_line_id = pol.id)));
CREATE VIEW po_matching_facts AS
SELECT l.po_id, l.id AS po_line_id, l.product_id, l.price, COALESCE(l.tax_rate, 0)::numeric(5,2) AS tax_pct, COALESCE(o.is_service, FALSE) AS is_service,
       SUM(l.qty) OVER (PARTITION BY l.po_id, l.product_id) AS ordered_qty,
       COALESCE(r.qty, 0)::numeric(18,4) AS received_qty,
       COALESCE(b.qty, 0)::numeric(18,4) AS billed_qty,
       l.qty AS line_ordered_qty,
       COALESCE(b.line_qty, 0)::numeric(18,4) AS line_billed_qty
FROM po_lines l
JOIN pos o ON o.id = l.po_id
LEFT JOIN LATERAL (
    SELECT SUM(gl.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id
                                  WHERE x.grn_line_id = gl.id AND h.status = 'CONFIRMED'), 0)) AS qty
    FROM grns g JOIN grn_lines gl ON gl.grn_id = g.id
    WHERE g.po_id = l.po_id AND g.status = 'POSTED' AND gl.product_id = l.product_id
) r ON TRUE
LEFT JOIN LATERAL (
    SELECT SUM(x.qty) AS qty, SUM(x.qty) FILTER (WHERE x.po_line_id = l.id) AS line_qty
    FROM (SELECT v.id FROM ap_invoices v WHERE v.po_id = l.po_id AND v.status IN ('POSTED', 'PAID')
          UNION ALL
          SELECT v.id FROM grns g JOIN ap_invoices v ON v.grn_id = g.id WHERE g.po_id = l.po_id AND v.po_id IS NULL AND v.status IN ('POSTED', 'PAID')) i
    CROSS JOIN LATERAL (
        SELECT al.po_line_id, al.quantity AS qty FROM ap_invoice_lines al WHERE al.ap_invoice_id = i.id AND al.product_id = l.product_id
        UNION ALL
        SELECT al.po_line_id, -nl.quantity FROM ap_debit_notes n JOIN ap_debit_note_lines nl ON nl.ap_debit_note_id = n.id LEFT JOIN ap_invoice_lines al ON al.id = nl.ap_invoice_line_id
        WHERE n.ap_invoice_id = i.id AND n.status = 'POSTED' AND nl.product_id = l.product_id
    ) x
) b ON TRUE;
DROP TRIGGER pr_lines_written ON pr_lines;
ALTER TABLE pr_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER po_lines_written ON po_lines;
ALTER TABLE po_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER grn_lines_written ON grn_lines;
ALTER TABLE grn_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER goods_return_grn_lines_written ON goods_return_grn_lines;
ALTER TABLE goods_return_grn_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER ap_invoice_lines_written ON ap_invoice_lines;
ALTER TABLE ap_invoice_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER ap_debit_note_lines_written ON ap_debit_note_lines;
ALTER TABLE ap_debit_note_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER rfq_lines_written ON rfq_lines;
ALTER TABLE rfq_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
ALTER TABLE rfq_bid_lines DROP COLUMN written_price;
ALTER TABLE rfq_award_lines DROP COLUMN written_price;
ALTER TABLE grn_lines DROP COLUMN value, DROP COLUMN value_typed;
ALTER TABLE goods_return_grn_lines DROP COLUMN value;
DELETE FROM wms_barcode_aliases WHERE product_unit_id IS NOT NULL; -- a carton is no piece
ALTER TABLE wms_barcode_aliases DROP COLUMN product_unit_id;
DROP TRIGGER products_base_unit ON products;
DROP FUNCTION keep_base_unit();
DROP FUNCTION counts_in_base_unit(BIGINT);
DROP TABLE product_units;
DROP FUNCTION written_in_unit();
DROP FUNCTION keep_unit_factor();
SELECT keep_numbers_finite('pr_lines');
SELECT keep_numbers_finite('po_lines');
SELECT keep_numbers_finite('grn_lines');
SELECT keep_numbers_finite('goods_return_grn_lines');
SELECT keep_numbers_finite('ap_invoice_lines');
SELECT keep_numbers_finite('ap_debit_note_lines');
SELECT keep_numbers_finite('rfq_lines');
SELECT keep_numbers_finite('rfq_bid_lines');
SELECT keep_numbers_finite('rfq_award_lines');
RESET lock_timeout;
