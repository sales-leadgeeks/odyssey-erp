-- When a document, product, customer or supplier was last changed, so that a program can ask for what has changed since it last
-- asked. That is the order of the lists of the public API. A document also changes with its lines and with what settles it.
--
-- changed_at is the time of the change, not that of its transaction, which has its number (xid) before. A reader relies on that:
-- whatever a transaction writes that has no number yet is later than now, and one that has a number began before what it
-- writes. So everything before the oldest of those that write has been committed, and nothing is added there any more.
--
-- Existing records have all changed at the time of the migration: programs read too much once, never too little. Adding the
-- column does not write the tables again. Twelve indexes are built; with a million invoices and 100,000 of most other kinds all
-- of it takes about a second and a half. Until it ends, the tables can neither be read nor changed. After 5 seconds of waiting
-- for a lock it gives up and has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

CREATE FUNCTION note_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    PERFORM pg_current_xact_id(); -- first, see above
    NEW.changed_at := clock_timestamp();
    RETURN NEW;
END $$;

-- Programs read a product with its units.
CREATE FUNCTION note_change_of_units() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    UPDATE products SET changed_at = clock_timestamp() WHERE id = COALESCE(NEW.product_id, OLD.product_id);
    RETURN NULL;
END $$;
CREATE TRIGGER new_units AFTER INSERT OR DELETE ON product_units FOR EACH ROW EXECUTE FUNCTION note_change_of_units();
CREATE TRIGGER change_of_units AFTER UPDATE ON product_units FOR EACH ROW
    WHEN ((NEW.num, NEW.den, NEW.buys, NEW.sells, NEW.active) IS DISTINCT FROM (OLD.num, OLD.den, OLD.buys, OLD.sells, OLD.active)) EXECUTE FUNCTION note_change_of_units();

DO $$
DECLARE
    t TEXT;
    op TEXT;
    body TEXT;
    lines RECORD;
BEGIN
    FOREACH t IN ARRAY ARRAY['sales_orders', 'delivery_orders', 'ar_invoices', 'ar_credit_notes', 'ar_payments', 'pos', 'grns', 'ap_invoices', 'ap_payments', 'products', 'customers', 'suppliers'] LOOP
        EXECUTE format('ALTER TABLE %I ADD COLUMN changed_at TIMESTAMPTZ NOT NULL DEFAULT now()', t);
        EXECUTE format('CREATE INDEX %I ON %I (company_id, changed_at, id)', 'idx_' || t || '_changed', t);
        IF t IN ('products', 'customers', 'suppliers') THEN
            -- Saving a page without a change is none: others would be told that it changed (000252).
            EXECUTE format('CREATE TRIGGER changed_first BEFORE INSERT ON %I FOR EACH ROW EXECUTE FUNCTION note_change()', t);
            EXECUTE format('CREATE TRIGGER changed BEFORE UPDATE ON %I FOR EACH ROW WHEN (to_jsonb(NEW) - ''updated_at'' <> to_jsonb(OLD) - ''updated_at'') EXECUTE FUNCTION note_change()', t);
        ELSE
            EXECUTE format('CREATE TRIGGER changed BEFORE INSERT OR UPDATE ON %I FOR EACH ROW EXECUTE FUNCTION note_change()', t);
        END IF;
    END LOOP;
    -- Every table of lines has a function of its own, which keeps its plan: most lines are written one by one. A record that this
    -- transaction has written has changed already, and nobody is shown that before it ends, so a hundred lines do not write it a
    -- hundred times. An allocation is only written with its invoice and its payment locked, in this order.
    FOR lines IN SELECT * FROM (VALUES
        ('sales_order_lines', ARRAY['sales_orders', 'sales_order_id']),
        ('delivery_order_lines', ARRAY['delivery_orders', 'delivery_order_id']),
        ('ar_invoice_lines', ARRAY['ar_invoices', 'ar_invoice_id']),
        ('ar_credit_note_lines', ARRAY['ar_credit_notes', 'ar_credit_note_id']),
        ('ar_payment_allocations', ARRAY['ar_invoices', 'ar_invoice_id', 'ar_payments', 'ar_payment_id']),
        ('ar_credit_note_allocations', ARRAY['ar_invoices', 'ar_invoice_id']),
        ('ar_payments', ARRAY['ar_payments', 'refunds_id', 'ar_payments', 'reverses_id']),
        ('po_lines', ARRAY['pos', 'po_id']),
        ('grn_lines', ARRAY['grns', 'grn_id']),
        ('ap_invoice_lines', ARRAY['ap_invoices', 'ap_invoice_id']),
        ('ap_payment_allocations', ARRAY['ap_invoices', 'ap_invoice_id', 'ap_payments', 'ap_payment_id']),
        ('ap_debit_note_allocations', ARRAY['ap_invoices', 'ap_invoice_id']),
        ('ap_payments', ARRAY['ap_payments', 'refunds_id', 'ap_payments', 'reverses_id'])) x (name, parents) LOOP
        body := '';
        FOR i IN 1 .. ARRAY_LENGTH(lines.parents, 1) BY 2 LOOP
            body := body || format('UPDATE %1$I SET changed_at = clock_timestamp() WHERE id IN (SELECT p.id FROM %1$I p WHERE p.id IN (SELECT %2$I FROM written) AND p.xmin <> pg_current_xact_id()::xid ORDER BY p.id FOR NO KEY UPDATE); ', lines.parents[i], lines.parents[i + 1]);
        END LOOP;
        EXECUTE format('CREATE FUNCTION %I() RETURNS trigger LANGUAGE plpgsql AS %L', 'note_change_by_' || lines.name, 'BEGIN ' || body || 'RETURN NULL; END');
        FOREACH op IN ARRAY CASE WHEN lines.name LIKE '%payments' THEN ARRAY['INSERT'] ELSE ARRAY['INSERT', 'UPDATE', 'DELETE'] END LOOP
            EXECUTE format('CREATE TRIGGER %I AFTER %s ON %I REFERENCING %s TABLE AS written FOR EACH STATEMENT EXECUTE FUNCTION %I()',
                'changes_parent_' || lower(op), op, lines.name, CASE op WHEN 'DELETE' THEN 'OLD' ELSE 'NEW' END, 'note_change_by_' || lines.name);
        END LOOP;
    END LOOP;
END $$;
RESET lock_timeout;
