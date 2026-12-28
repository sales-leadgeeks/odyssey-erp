-- Selling by the carton: the documents of sales, the till and price lists take the further units of 000303 in the same
-- columns. Lines without a written_unit_id are in the base unit, as all lines of earlier releases are. The totals of
-- quotations and orders are made of what was written. A price of a list can be for a further unit; without one it is
-- the price of the base unit times the factor.
--
-- Read-only, before the upgrade: nothing to look at, no row is changed.
--
-- Locks: seven tables of lines and price_list_lines entirely, and product_units against changes. The new columns rewrite
-- nothing, but the lines are read once for the checks, a second or two for a million rows. After 5 seconds of waiting it gives up
-- and has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE quotation_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT quotation_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER quotation_lines_written BEFORE INSERT OR UPDATE ON quotation_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE sales_order_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT sales_order_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER sales_order_lines_written BEFORE INSERT OR UPDATE ON sales_order_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE delivery_order_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT delivery_order_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity_to_deliver * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER delivery_order_lines_written BEFORE INSERT OR UPDATE ON delivery_order_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE return_delivery_order_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT return_delivery_order_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity_returned * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER return_delivery_order_lines_written BEFORE INSERT OR UPDATE ON return_delivery_order_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE ar_invoice_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT ar_invoice_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER ar_invoice_lines_written BEFORE INSERT OR UPDATE ON ar_invoice_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE ar_credit_note_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT ar_credit_note_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER ar_credit_note_lines_written BEFORE INSERT OR UPDATE ON ar_credit_note_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();
ALTER TABLE pos_ticket_lines
    ADD COLUMN written_unit_id BIGINT REFERENCES product_units(id), ADD COLUMN written_unit TEXT, ADD COLUMN written_num BIGINT, ADD COLUMN written_den BIGINT,
    ADD COLUMN written_qty NUMERIC(18,4), ADD COLUMN written_price NUMERIC(18,4),
    ADD CONSTRAINT pos_ticket_lines_written CHECK (CASE WHEN written_unit_id IS NULL THEN COALESCE(written_unit, written_num::text, written_den::text, written_qty::text) IS NULL ELSE quantity * written_den = written_qty * written_num AND written_unit <> '' END IS TRUE);
CREATE TRIGGER pos_ticket_lines_written BEFORE INSERT OR UPDATE ON pos_ticket_lines FOR EACH ROW WHEN (NEW.written_unit_id IS NOT NULL) EXECUTE FUNCTION written_in_unit();

ALTER TABLE price_list_lines ADD COLUMN product_unit_id BIGINT, -- min_quantity and price are for this unit
    ADD CONSTRAINT price_list_lines_unit_fkey FOREIGN KEY (product_id, product_unit_id) REFERENCES product_units (product_id, id);
ALTER TABLE price_list_lines DROP CONSTRAINT price_list_lines_period_id_product_id_min_quantity_key;
ALTER TABLE price_list_lines ADD CONSTRAINT price_list_lines_once UNIQUE NULLS NOT DISTINCT (period_id, product_id, product_unit_id, min_quantity);

-- A price is for what the unit is now, so the unit keeps its factor as it does for a line of a document.
CREATE FUNCTION priced_in_unit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE product_units SET used = TRUE WHERE id = NEW.product_unit_id AND NOT used;
    RETURN NEW;
END;
$$;
CREATE TRIGGER price_list_lines_unit BEFORE INSERT OR UPDATE ON price_list_lines FOR EACH ROW WHEN (NEW.product_unit_id IS NOT NULL) EXECUTE FUNCTION priced_in_unit();
SELECT keep_numbers_finite('quotation_lines');
SELECT keep_numbers_finite('sales_order_lines');
SELECT keep_numbers_finite('delivery_order_lines');
SELECT keep_numbers_finite('return_delivery_order_lines');
SELECT keep_numbers_finite('ar_invoice_lines');
SELECT keep_numbers_finite('ar_credit_note_lines');
SELECT keep_numbers_finite('pos_ticket_lines');

CREATE OR REPLACE FUNCTION public.update_quotation_totals()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    v_quotation_id BIGINT;
BEGIN
    -- Get quotation_id from the affected row
    IF TG_OP = 'DELETE' THEN
        v_quotation_id := OLD.quotation_id;
    ELSE
        v_quotation_id := NEW.quotation_id;
    END IF;

    -- Recalculate totals
    UPDATE quotations
    SET
        subtotal = COALESCE((
            SELECT SUM(COALESCE(written_qty * written_price, quantity * unit_price) - discount_amount)
            FROM quotation_lines
            WHERE quotation_id = v_quotation_id
        ), 0),
        tax_amount = COALESCE((
            SELECT SUM(tax_amount)
            FROM quotation_lines
            WHERE quotation_id = v_quotation_id
        ), 0),
        total_amount = COALESCE((
            SELECT SUM(line_total)
            FROM quotation_lines
            WHERE quotation_id = v_quotation_id
        ), 0),
        updated_at = NOW()
    WHERE id = v_quotation_id;

    RETURN NULL;
END;
$function$;
CREATE OR REPLACE FUNCTION public.update_sales_order_totals()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    v_sales_order_id BIGINT;
BEGIN
    -- Get sales_order_id from the affected row
    IF TG_OP = 'DELETE' THEN
        v_sales_order_id := OLD.sales_order_id;
    ELSE
        v_sales_order_id := NEW.sales_order_id;
    END IF;

    -- Recalculate totals
    UPDATE sales_orders
    SET
        subtotal = COALESCE((
            SELECT SUM(COALESCE(written_qty * written_price, quantity * unit_price) - discount_amount)
            FROM sales_order_lines
            WHERE sales_order_id = v_sales_order_id
        ), 0),
        tax_amount = COALESCE((
            SELECT SUM(tax_amount)
            FROM sales_order_lines
            WHERE sales_order_id = v_sales_order_id
        ), 0),
        total_amount = COALESCE((
            SELECT SUM(line_total)
            FROM sales_order_lines
            WHERE sales_order_id = v_sales_order_id
        ), 0),
        updated_at = NOW()
    WHERE id = v_sales_order_id;

    RETURN NULL;
END;
$function$;

RESET lock_timeout;
