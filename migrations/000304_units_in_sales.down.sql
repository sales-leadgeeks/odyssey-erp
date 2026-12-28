-- The older release reads the base unit: quantities stay exact, and prices are those per base unit, rounded. The amounts of
-- lines and totals stay as they are until somebody changes a line. What a line was written in is lost, and the
-- prices of lists for further units are, too. Save them first if somebody needs them:
--   SELECT * FROM price_list_lines WHERE product_unit_id IS NOT NULL;
-- Locks: as the way up. After 5 seconds of waiting it gives up and has changed nothing.
SET lock_timeout = '5s';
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
            SELECT SUM((quantity * unit_price) - discount_amount)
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
            SELECT SUM((quantity * unit_price) - discount_amount)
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
DROP TRIGGER quotation_lines_written ON quotation_lines;
ALTER TABLE quotation_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER sales_order_lines_written ON sales_order_lines;
ALTER TABLE sales_order_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER delivery_order_lines_written ON delivery_order_lines;
ALTER TABLE delivery_order_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER return_delivery_order_lines_written ON return_delivery_order_lines;
ALTER TABLE return_delivery_order_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER ar_invoice_lines_written ON ar_invoice_lines;
ALTER TABLE ar_invoice_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER ar_credit_note_lines_written ON ar_credit_note_lines;
ALTER TABLE ar_credit_note_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER pos_ticket_lines_written ON pos_ticket_lines;
ALTER TABLE pos_ticket_lines DROP COLUMN written_unit_id, DROP COLUMN written_unit, DROP COLUMN written_num, DROP COLUMN written_den, DROP COLUMN written_qty, DROP COLUMN written_price;
DROP TRIGGER price_list_lines_unit ON price_list_lines;
DROP FUNCTION priced_in_unit();
DELETE FROM price_list_lines WHERE product_unit_id IS NOT NULL;
ALTER TABLE price_list_lines DROP CONSTRAINT price_list_lines_once;
ALTER TABLE price_list_lines DROP COLUMN product_unit_id;
ALTER TABLE price_list_lines ADD CONSTRAINT price_list_lines_period_id_product_id_min_quantity_key UNIQUE (period_id, product_id, min_quantity);
SELECT keep_numbers_finite('quotation_lines');
SELECT keep_numbers_finite('sales_order_lines');
SELECT keep_numbers_finite('delivery_order_lines');
SELECT keep_numbers_finite('return_delivery_order_lines');
SELECT keep_numbers_finite('ar_invoice_lines');
SELECT keep_numbers_finite('ar_credit_note_lines');
SELECT keep_numbers_finite('pos_ticket_lines');
RESET lock_timeout;
