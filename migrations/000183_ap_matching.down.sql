-- Quantities and prices are cut to two decimals again.
DROP VIEW po_matching_facts;
DROP VIEW po_line_progress;
ALTER TABLE ap_invoice_lines ALTER COLUMN quantity TYPE NUMERIC(15,2), ALTER COLUMN unit_price TYPE NUMERIC(15,2);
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

ALTER TABLE ap_matching_run_lines DROP COLUMN prior_qty, DROP COLUMN invoice_tax_pct, DROP COLUMN po_tax_pct;
ALTER TABLE ap_matching_policies DROP CONSTRAINT ap_matching_policies_tolerances, DROP COLUMN require_receipt, DROP COLUMN auto_post, DROP COLUMN created_by;
