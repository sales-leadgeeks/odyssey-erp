-- What a supplier billed is compared with what arrived.
--
-- Read-only, before the upgrade: drafts that were matched by the earlier rules. They can be
-- posted as before; matching them again applies the new ones.
--   SELECT i.id, i.number FROM ap_invoices i JOIN ap_matching_runs r ON r.ap_invoice_id = i.id WHERE i.status = 'DRAFT';
--
-- Locks: ACCESS EXCLUSIVE on ap_invoice_lines while it is rewritten with four decimals, as
-- purchase orders and receipts have them; on the other tables for a moment.
ALTER TABLE ap_matching_policies
    ADD COLUMN require_receipt BOOLEAN NOT NULL DEFAULT TRUE,
    -- Existing policies meant that; the page starts with FALSE.
    ADD COLUMN auto_post BOOLEAN NOT NULL DEFAULT TRUE,
    ADD COLUMN created_by BIGINT REFERENCES users(id),
    ADD CONSTRAINT ap_matching_policies_tolerances CHECK (
        qty_tolerance_pct BETWEEN 0 AND 100 AND price_tolerance_pct BETWEEN 0 AND 100 AND tax_tolerance_pct BETWEEN 0 AND 100
        AND total_tolerance_amt >= 0 AND total_tolerance_amt <> 'NaN'::numeric) NOT VALID;

ALTER TABLE ap_matching_run_lines
    ADD COLUMN prior_qty NUMERIC(15,4), -- billed before, for the same product of the order
    ADD COLUMN invoice_tax_pct NUMERIC(5,2),
    ADD COLUMN po_tax_pct NUMERIC(5,2);

DROP VIEW po_line_progress;
ALTER TABLE ap_invoice_lines ALTER COLUMN quantity TYPE NUMERIC(15,4), ALTER COLUMN unit_price TYPE NUMERIC(15,4);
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

-- The lines of an order with what was ordered, received and billed of their product. An
-- order may name a product twice, and receipts say only which product came. What went back
-- to the supplier has not been received, and what a debit note took off has not been billed.
CREATE VIEW po_matching_facts AS
SELECT l.po_id, l.id AS po_line_id, l.product_id, l.price, COALESCE(t.rate, 0)::numeric(5,2) AS tax_pct, COALESCE(o.is_service, FALSE) AS is_service,
       SUM(l.qty) OVER (PARTITION BY l.po_id, l.product_id) AS ordered_qty,
       COALESCE(r.qty, 0)::numeric(18,4) AS received_qty,
       COALESCE(b.qty, 0)::numeric(18,4) AS billed_qty
FROM po_lines l
JOIN pos o ON o.id = l.po_id
LEFT JOIN taxes t ON t.id = l.tax_id
LEFT JOIN LATERAL (
    SELECT SUM(gl.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id
                                  WHERE x.grn_line_id = gl.id AND h.status = 'CONFIRMED'), 0)) AS qty
    FROM grns g JOIN grn_lines gl ON gl.grn_id = g.id
    WHERE g.po_id = l.po_id AND g.status = 'POSTED' AND gl.product_id = l.product_id
) r ON TRUE
LEFT JOIN LATERAL (
    SELECT SUM(al.quantity) AS qty FROM (
        SELECT al.product_id, al.quantity, i.po_id, i.grn_id FROM ap_invoices i JOIN ap_invoice_lines al ON al.ap_invoice_id = i.id WHERE i.status IN ('POSTED', 'PAID')
        UNION ALL
        SELECT nl.product_id, -nl.quantity, i.po_id, i.grn_id FROM ap_debit_notes n JOIN ap_debit_note_lines nl ON nl.ap_debit_note_id = n.id JOIN ap_invoices i ON i.id = n.ap_invoice_id WHERE n.status = 'POSTED'
    ) al
    WHERE al.product_id = l.product_id
      AND (al.po_id = l.po_id OR (al.po_id IS NULL AND al.grn_id IN (SELECT g.id FROM grns g WHERE g.po_id = l.po_id)))
) b ON TRUE;
