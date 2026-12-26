-- What happens to documents and master data is told to those who have subscribed to it, in the transaction that makes it
-- happen and whichever way that goes. Without a subscription this costs one look at an empty table.
--
-- Read-only, before the upgrade: subscriptions to events that do not exist. They stay, and are shown as such.
--   SELECT id, company_id, event_type FROM webhook_subscriptions;
CREATE FUNCTION announce_event() RETURNS trigger LANGUAGE plpgsql AS $$
-- The first argument is the kind of thing. The others say which state is which event, as POSTED=posted, in the order in
-- which they follow each other. Going back to an earlier one is not that event again: it is called reopened, if that is
-- among the arguments. A payment has no state, nor has master data.
DECLARE
    verb TEXT;
    place BIGINT;
    earlier TEXT;
    after JSONB;
    party JSONB;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM webhook_subscriptions WHERE active) THEN
        RETURN NULL;
    END IF;
    after := to_jsonb(NEW);
    IF TG_NARGS > 1 THEN
        IF TG_OP = 'UPDATE' THEN
            earlier := to_jsonb(OLD)->>'status';
            IF after->>'status' IS NOT DISTINCT FROM earlier THEN
                RETURN NULL;
            END IF;
        END IF;
        SELECT split_part(a, '=', 2), n INTO verb, place FROM unnest(TG_ARGV[1:]) WITH ORDINALITY x(a, n) WHERE split_part(a, '=', 1) = after->>'status';
        IF EXISTS (SELECT 1 FROM unnest(TG_ARGV[1:]) WITH ORDINALITY x(a, n) WHERE split_part(a, '=', 1) = earlier AND n > place) THEN
            verb := CASE WHEN 'reopened' = ANY (TG_ARGV[1:]) THEN 'reopened' END;
        END IF;
    ELSIF after ? 'reverses_id' THEN
        verb := CASE WHEN after->>'reverses_id' IS NOT NULL THEN 'reversed' WHEN after->>'refunds_id' IS NOT NULL THEN 'refunded' ELSE 'recorded' END;
    ELSIF TG_OP = 'INSERT' THEN
        verb := 'created';
    ELSIF after - 'updated_at' <> to_jsonb(OLD) - 'updated_at' THEN
        verb := 'changed';
    END IF;
    IF verb IS NULL THEN
        RETURN NULL;
    END IF;
    IF after->>'ar_invoice_id' IS NOT NULL AND after->>'customer_id' IS NULL THEN
        SELECT after || jsonb_build_object('customer_id', i.customer_id) INTO after FROM ar_invoices i WHERE i.id = (after->>'ar_invoice_id')::bigint;
    END IF;
    IF after->>'customer_id' IS NOT NULL THEN
        SELECT jsonb_build_object('customer', jsonb_build_object('id', c.id, 'code', c.code, 'name', c.name)) INTO party FROM customers c WHERE c.id = (after->>'customer_id')::bigint;
    ELSIF after->>'supplier_id' IS NOT NULL THEN
        SELECT jsonb_build_object('supplier', jsonb_build_object('id', s.id, 'code', s.code, 'name', s.name)) INTO party FROM suppliers s WHERE s.id = (after->>'supplier_id')::bigint;
    END IF;
    SELECT COALESCE(party, '{}') || jsonb_object_agg(f.key, f.value) INTO after FROM jsonb_each(after) f WHERE f.key IN (
        'id', 'number', 'doc_number', 'code', 'sku', 'name', 'status', 'currency', 'subtotal', 'tax_amount', 'total', 'total_amount', 'amount', 'price', 'method', 'is_active', 'email', 'phone',
        'order_date', 'expected_delivery_date', 'expected_date', 'delivery_date', 'issued_at', 'due_at', 'posted_at', 'paid_at', 'received_at', 'created_at',
        'sales_order_id', 'so_id', 'po_id', 'grn_id', 'ar_invoice_id', 'ap_invoice_id', 'delivery_order_id', 'warehouse_id', 'reverses_id', 'refunds_id', 'tracking_number');
    -- Products and suppliers without a company are shared by all. Other things without one belong to nobody.
    -- Somebody may be removing a subscription. The document does not wait for that, and does not fail because of it.
    INSERT INTO webhook_deliveries (subscription_id, event_id, payload, next_attempt_at)
    SELECT w.id, x.event, jsonb_build_object('event_id', x.event, 'event_type', w.event_type, 'occurred_at', x.at, 'company_id', w.company_id, 'schema_version', '1.0', 'aggregate', after), NOW()
    FROM webhook_subscriptions w CROSS JOIN (SELECT gen_random_uuid() AS event, clock_timestamp() AS at) x
    WHERE w.active AND w.event_type = TG_ARGV[0] || '.' || verb
        AND (w.company_id = (to_jsonb(NEW)->>'company_id')::bigint OR to_jsonb(NEW)->>'company_id' IS NULL AND TG_ARGV[0] IN ('product', 'supplier'))
    FOR KEY SHARE OF w SKIP LOCKED;
    RETURN NULL;
END $$;

CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON sales_orders FOR EACH ROW EXECUTE FUNCTION announce_event('sales_order', 'CONFIRMED=confirmed', 'COMPLETED=completed', 'CANCELLED=cancelled');
CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON delivery_orders FOR EACH ROW EXECUTE FUNCTION announce_event('delivery', 'IN_TRANSIT=shipped', 'DELIVERED=delivered', 'CANCELLED=cancelled');
CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON ar_invoices FOR EACH ROW EXECUTE FUNCTION announce_event('invoice', 'POSTED=posted', 'PAID=paid', 'VOID=voided', 'reopened');
CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON ar_credit_notes FOR EACH ROW EXECUTE FUNCTION announce_event('credit_note', 'POSTED=posted', 'VOID=voided');
CREATE TRIGGER announce AFTER INSERT ON ar_payments FOR EACH ROW EXECUTE FUNCTION announce_event('payment');
CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON pos FOR EACH ROW EXECUTE FUNCTION announce_event('purchase_order', 'APPROVED=approved', 'CLOSED=closed', 'CANCELLED=cancelled');
CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON grns FOR EACH ROW EXECUTE FUNCTION announce_event('goods_receipt', 'POSTED=posted');
CREATE TRIGGER announce AFTER INSERT OR UPDATE OF status ON ap_invoices FOR EACH ROW EXECUTE FUNCTION announce_event('supplier_invoice', 'POSTED=posted', 'PAID=paid', 'VOID=voided', 'reopened');
CREATE TRIGGER announce AFTER INSERT ON ap_payments FOR EACH ROW EXECUTE FUNCTION announce_event('supplier_payment');
CREATE TRIGGER announce AFTER INSERT OR UPDATE ON products FOR EACH ROW EXECUTE FUNCTION announce_event('product');
CREATE TRIGGER announce AFTER INSERT OR UPDATE ON customers FOR EACH ROW EXECUTE FUNCTION announce_event('customer');
CREATE TRIGGER announce AFTER INSERT OR UPDATE ON suppliers FOR EACH ROW EXECUTE FUNCTION announce_event('supplier');
CREATE TRIGGER announce AFTER INSERT OR UPDATE ON projects FOR EACH ROW EXECUTE FUNCTION announce_event('project');

CREATE INDEX idx_webhook_subscriptions_active ON webhook_subscriptions (event_type, company_id) WHERE active;
CREATE INDEX idx_webhook_deliveries_subscription ON webhook_deliveries (subscription_id, id DESC);
CREATE INDEX idx_webhook_deliveries_delivered ON webhook_deliveries (delivered_at) WHERE delivered_at IS NOT NULL;
CREATE INDEX idx_webhook_deliveries_given_up ON webhook_deliveries (dead_lettered_at) WHERE dead_lettered_at IS NOT NULL;
-- The next one for an address is found without looking at those of others.
UPDATE webhook_deliveries SET next_attempt_at = created_at WHERE next_attempt_at IS NULL;
ALTER TABLE webhook_deliveries ALTER COLUMN next_attempt_at SET DEFAULT NOW(), ALTER COLUMN next_attempt_at SET NOT NULL;
CREATE INDEX idx_webhook_deliveries_waiting ON webhook_deliveries (subscription_id, next_attempt_at, id) WHERE delivered_at IS NULL AND dead_lettered_at IS NULL;
-- An address that does not answer is left alone for a while, so that others do not wait for it.
ALTER TABLE webhook_subscriptions ADD COLUMN failures INT NOT NULL DEFAULT 0, ADD COLUMN quiet_until TIMESTAMPTZ, ADD COLUMN failing_since TIMESTAMPTZ;
-- Nothing ever compared it, and it says whether two subscriptions have the same secret.
ALTER TABLE webhook_subscriptions ALTER COLUMN secret_hash SET DEFAULT '';
UPDATE webhook_subscriptions SET secret_hash = '';

-- A key that another key has made ends with that one.
ALTER TABLE api_keys ADD COLUMN last_used_at TIMESTAMPTZ, ADD COLUMN parent_id BIGINT REFERENCES api_keys(id) ON DELETE CASCADE;
CREATE INDEX idx_api_keys_parent ON api_keys (parent_id) WHERE parent_id IS NOT NULL;
