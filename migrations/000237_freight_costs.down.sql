-- The earlier release does not know what freight has done to the ledger, and has no place for what charges are for. It
-- would lose that without a word, so somebody has to take it away first, and keep a copy.
DO $$
DECLARE
    lost TEXT;
BEGIN
    IF EXISTS (SELECT 1 FROM freight_charges WHERE status = 'POSTED') OR EXISTS (SELECT 1 FROM ap_invoice_lines WHERE freight_charge_id IS NOT NULL) THEN
        RAISE EXCEPTION 'freight charges are in the ledger or on supplier invoices, which the earlier release cannot take back; undo them first, and remove the lines of invoices that were voided';
    END IF;
    SELECT CONCAT_WS(', ',
        CASE WHEN EXISTS (SELECT 1 FROM freight_charge_goods) OR EXISTS (SELECT 1 FROM freight_charges WHERE num_nonnulls(po_id, trip_id) > 0) THEN 'what freight charges are for (freight_charge_goods, po_id and trip_id of freight_charges)' END,
        CASE WHEN EXISTS (SELECT 1 FROM products WHERE weight_kg IS NOT NULL) THEN 'weights of products (weight_kg of products)' END,
        CASE WHEN EXISTS (SELECT 1 FROM rate_cards WHERE minimum_charge IS NOT NULL) THEN 'lowest charges of rate cards (minimum_charge of rate_cards)' END) INTO lost;
    IF lost <> '' THEN
        RAISE EXCEPTION 'the earlier release would lose: %; keep a copy and empty it first', lost;
    END IF;
END $$;

ALTER TABLE trip_costs DROP COLUMN freight_charge_id;
ALTER TABLE ap_invoice_lines
    DROP CONSTRAINT ap_invoice_lines_for_something,
    DROP COLUMN freight_charge_id,
    ALTER COLUMN product_id SET NOT NULL;
DROP TABLE freight_allocations;
DROP TABLE freight_charge_goods;
ALTER TABLE freight_charges DROP CONSTRAINT freight_charges_status_check;
UPDATE freight_charges SET status = 'INVOICED' WHERE status = 'CANCELLED';
ALTER TABLE freight_charges
    DROP CONSTRAINT freight_charges_posted_check,
    DROP COLUMN number,
    DROP COLUMN source,
    DROP COLUMN purpose,
    DROP COLUMN basis,
    DROP COLUMN po_id,
    DROP COLUMN trip_id,
    DROP COLUMN tax_pct,
    DROP COLUMN reason,
    DROP COLUMN postings,
    DROP COLUMN posted_on,
    DROP COLUMN posted_by,
    DROP COLUMN base_amount,
    DROP COLUMN fx_rate,
    DROP COLUMN credit_account_id,
    DROP COLUMN cost_account_id,
    DROP COLUMN warehouse_id;
SELECT keep_numbers_finite('freight_charges');
ALTER TABLE freight_charges DROP CONSTRAINT uq_freight_charges_company_id;
ALTER TABLE rate_cards DROP COLUMN minimum_charge;
SELECT keep_numbers_finite('rate_cards');
ALTER TABLE products DROP COLUMN weight_kg;
SELECT keep_numbers_finite('products');
