-- Units per product: bought by the carton and sold by the piece. The unit of a product stays its base unit. Stock, planning,
-- costs and reports count in it, and so does every quantity that a line has had so far. A further unit is num/den of it.
--
-- A line that is written in such a unit has it in the columns written_*: the unit, its name and factor of that day, the
-- quantity in it and the price per unit. They are what people read and what money is made of: written_qty *
-- written_price. The old columns have the same in the base unit, the quantity exactly and the price rounded, to compare
-- with. Lines without a written_unit_id are written in the base unit, as all lines of earlier releases are.
--
-- A receipt of goods that were ordered in such a unit has a value: its part of what the order costs. The last part has the
-- rest, so that all of them together cost what was ordered.
--
-- Once a line has used a unit, its factor does not change any more; and the base unit of a product does not once anything
-- counts in it. Read-only, before the upgrade: nothing to look at, no row is changed.
--
-- Locks: seven tables of lines, products and wms_barcode_aliases entirely. The new columns rewrite nothing, but the lines are
-- read once for the checks, a second or two for a million rows. After 5 seconds of waiting it gives up and has changed
-- nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

CREATE TABLE product_units (
    id BIGSERIAL PRIMARY KEY,
    product_id BIGINT NOT NULL REFERENCES products(id),
    unit_id BIGINT NOT NULL REFERENCES units(id),
    num BIGINT NOT NULL CHECK (num BETWEEN 1 AND 1000000000),
    den BIGINT NOT NULL DEFAULT 1 CHECK (den BETWEEN 1 AND 1000000000),
    buys BOOLEAN NOT NULL DEFAULT TRUE,
    sells BOOLEAN NOT NULL DEFAULT TRUE,
    active BOOLEAN NOT NULL DEFAULT TRUE,
    used BOOLEAN NOT NULL DEFAULT FALSE, -- by a line of a document or, since 000304, of a price list
    created_by BIGINT NOT NULL REFERENCES users(id),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (product_id, unit_id),
    UNIQUE (product_id, id)
);

CREATE FUNCTION keep_unit_factor() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.used AND (NEW.num, NEW.den, NEW.unit_id, NEW.product_id, NEW.used) IS DISTINCT FROM (OLD.num, OLD.den, OLD.unit_id, OLD.product_id, TRUE) THEN
        RAISE EXCEPTION 'unit % was used and keeps its factor', OLD.id USING ERRCODE = 'check_violation', CONSTRAINT = 'product_units_used';
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER product_units_factor BEFORE UPDATE ON product_units FOR EACH ROW EXECUTE FUNCTION keep_unit_factor();

-- The unit is that of the product, with the factor that it has. The first line that uses it says so. Whoever changes the
-- factor at the same moment waits, or this line does and is refused then.
CREATE FUNCTION written_in_unit() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    unit product_units%ROWTYPE;
BEGIN
    IF TG_OP = 'UPDATE' AND (NEW.written_unit_id, NEW.written_num, NEW.written_den, NEW.product_id) IS NOT DISTINCT FROM (OLD.written_unit_id, OLD.written_num, OLD.written_den, OLD.product_id) THEN
        RETURN NEW;
    END IF;
    SELECT * INTO unit FROM product_units WHERE id = NEW.written_unit_id;
    IF NOT unit.used THEN
        UPDATE product_units SET used = TRUE WHERE id = NEW.written_unit_id RETURNING * INTO unit;
    END IF;
    IF (unit.product_id, unit.num, unit.den) IS DISTINCT FROM (NEW.product_id, NEW.written_num, NEW.written_den) THEN
        RAISE EXCEPTION 'unit % is not % / % of product %', NEW.written_unit_id, NEW.written_num, NEW.written_den, NEW.product_id USING ERRCODE = 'check_violation', CONSTRAINT = 'written_in_unit';
    END IF;
    RETURN NEW;
END;
$$;

-- What stands against another base unit of a product, NULL for nothing.
CREATE FUNCTION counts_in_base_unit(product BIGINT) RETURNS TEXT LANGUAGE sql STABLE AS $$
    SELECT CASE
        WHEN EXISTS (SELECT 1 FROM inventory_tx_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM inventory_balances WHERE product_id = product AND qty <> 0) THEN 'STOCK'
        WHEN EXISTS (SELECT 1 FROM pr_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM po_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM grn_lines WHERE product_id = product)
            OR EXISTS (SELECT 1 FROM rfq_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM contract_price_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM ap_invoice_lines WHERE product_id = product) THEN 'PURCHASE'
        WHEN EXISTS (SELECT 1 FROM quotation_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM sales_order_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM delivery_order_lines WHERE product_id = product)
            OR EXISTS (SELECT 1 FROM ar_invoice_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM pos_ticket_lines WHERE product_id = product) OR EXISTS (SELECT 1 FROM price_list_lines WHERE product_id = product) THEN 'SALE'
        WHEN EXISTS (SELECT 1 FROM mrp_bom_lines WHERE component_product_id = product) OR EXISTS (SELECT 1 FROM mrp_boms WHERE product_id = product) OR EXISTS (SELECT 1 FROM mrp_work_orders WHERE product_id = product) THEN 'PRODUCTION'
        WHEN EXISTS (SELECT 1 FROM product_units WHERE product_id = product) THEN 'UNIT'
    END
$$;

CREATE FUNCTION keep_base_unit() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    against TEXT := counts_in_base_unit(OLD.id);
BEGIN
    IF against IS NOT NULL THEN
        RAISE EXCEPTION 'product % keeps its base unit', OLD.id USING ERRCODE = 'check_violation', CONSTRAINT = 'products_base_unit', DETAIL = against, HINT = OLD.sku;
    END IF;
    RETURN NEW;
END;
$$;
CREATE TRIGGER products_base_unit BEFORE UPDATE OF unit_id ON products FOR EACH ROW WHEN (NEW.unit_id IS DISTINCT FROM OLD.unit_id) EXECUTE FUNCTION keep_base_unit();

-- A barcode can be that of a carton.
ALTER TABLE wms_barcode_aliases
    ADD COLUMN product_unit_id BIGINT,
    ADD CONSTRAINT wms_barcode_aliases_unit_fkey FOREIGN KEY (product_id, product_unit_id) REFERENCES product_units (product_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT wms_barcode_aliases_unit_check CHECK (product_unit_id IS NULL OR product_id IS NOT NULL);

ALTER TABLE pr_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT pr_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE qty * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER pr_lines_written BEFORE INSERT OR UPDATE ON pr_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE po_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT po_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE qty * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER po_lines_written BEFORE INSERT OR UPDATE ON po_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE grn_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT grn_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE qty * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER grn_lines_written BEFORE INSERT OR UPDATE ON grn_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE goods_return_grn_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT goods_return_grn_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity_returned * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER goods_return_grn_lines_written BEFORE INSERT OR UPDATE ON goods_return_grn_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE ap_invoice_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT ap_invoice_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER ap_invoice_lines_written BEFORE INSERT OR UPDATE ON ap_invoice_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE ap_debit_note_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT ap_debit_note_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER ap_debit_note_lines_written BEFORE INSERT OR UPDATE ON ap_debit_note_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE rfq_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT rfq_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER rfq_lines_written BEFORE INSERT OR UPDATE ON rfq_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();

ALTER TABLE rfq_bid_lines ADD COLUMN written_price NUMERIC(18,4); -- for the unit of the line that was asked for
ALTER TABLE rfq_award_lines ADD COLUMN written_price NUMERIC(18,4);
ALTER TABLE grn_lines ADD COLUMN value NUMERIC(18,2) CHECK (value >= 0), ADD COLUMN value_typed BOOLEAN NOT NULL DEFAULT FALSE; -- somebody has typed the cost, it is no part of the order
ALTER TABLE goods_return_grn_lines ADD COLUMN value NUMERIC(18,2) CHECK (value >= 0);
SELECT keep_numbers_finite('pr_lines');
SELECT keep_numbers_finite('po_lines');
SELECT keep_numbers_finite('grn_lines');
SELECT keep_numbers_finite('goods_return_grn_lines');
SELECT keep_numbers_finite('ap_invoice_lines');
SELECT keep_numbers_finite('ap_debit_note_lines');
SELECT keep_numbers_finite('rfq_lines');
SELECT keep_numbers_finite('rfq_bid_lines');
SELECT keep_numbers_finite('rfq_award_lines');


CREATE OR REPLACE VIEW po_matching_facts AS
SELECT l.po_id, l.id AS po_line_id, l.product_id, l.price, COALESCE(l.tax_rate, 0)::numeric(5,2) AS tax_pct, COALESCE(o.is_service, FALSE) AS is_service,
       SUM(l.qty) OVER (PARTITION BY l.po_id, l.product_id) AS ordered_qty,
       COALESCE(r.qty, 0)::numeric(18,4) AS received_qty,
       COALESCE(b.qty, 0)::numeric(18,4) AS billed_qty,
       l.qty AS line_ordered_qty,
       COALESCE(b.line_qty, 0)::numeric(18,4) AS line_billed_qty,
       l.written_unit_id, l.written_unit, l.written_num, l.written_den, l.written_price, w.value AS line_value, COALESCE(b.line_net, 0)::numeric(18,2) AS line_billed_net
FROM po_lines l
JOIN pos o ON o.id = l.po_id
LEFT JOIN LATERAL (
    SELECT SUM(gl.qty - COALESCE((SELECT SUM(x.quantity_returned) FROM goods_return_grn_lines x JOIN goods_return_grns h ON h.id = x.goods_return_grn_id
                                  WHERE x.grn_line_id = gl.id AND h.status = 'CONFIRMED'), 0)) AS qty
    FROM grns g JOIN grn_lines gl ON gl.grn_id = g.id
    WHERE g.po_id = l.po_id AND g.status = 'POSTED' AND gl.product_id = l.product_id
) r ON TRUE
LEFT JOIN LATERAL (
    SELECT SUM(x.qty) AS qty, SUM(x.qty) FILTER (WHERE x.po_line_id = l.id) AS line_qty, SUM(x.net) FILTER (WHERE x.po_line_id = l.id) AS line_net
    FROM (SELECT v.id FROM ap_invoices v WHERE v.po_id = l.po_id AND v.status IN ('POSTED', 'PAID')
          UNION ALL
          SELECT v.id FROM grns g JOIN ap_invoices v ON v.grn_id = g.id WHERE g.po_id = l.po_id AND v.po_id IS NULL AND v.status IN ('POSTED', 'PAID')) i
    CROSS JOIN LATERAL (
        SELECT al.po_line_id, al.quantity AS qty, al.subtotal AS net FROM ap_invoice_lines al WHERE al.ap_invoice_id = i.id AND al.product_id = l.product_id
        UNION ALL
        SELECT al.po_line_id, -nl.quantity, -nl.subtotal FROM ap_debit_notes n JOIN ap_debit_note_lines nl ON nl.ap_debit_note_id = n.id LEFT JOIN ap_invoice_lines al ON al.id = nl.ap_invoice_line_id
        WHERE n.ap_invoice_id = i.id AND n.status = 'POSTED' AND nl.product_id = l.product_id
    ) x
) b ON TRUE
CROSS JOIN LATERAL (SELECT ROUND(l.written_qty * l.written_price, 2) AS value) w;

-- What an order costs, also for reports of others: the program does not read this one.
CREATE OR REPLACE VIEW po_line_progress AS
 SELECT pol.id AS po_line_id,
    pol.po_id,
    pol.product_id,
    pol.qty AS ordered_qty,
    pol.price AS unit_price,
    COALESCE(pol.written_qty * pol.written_price, pol.qty * pol.price) AS ordered_amount,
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

RESET lock_timeout;
