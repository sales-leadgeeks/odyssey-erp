-- When a provider was last asked about a payment, so that all of them have their turn.
-- Locks: ACCESS EXCLUSIVE on payment_intents while the index is built, without a rewrite.
ALTER TABLE payment_intents ADD COLUMN looked_up_at TIMESTAMPTZ;
CREATE INDEX idx_payment_intents_lookup ON payment_intents(looked_up_at NULLS FIRST, id)
    WHERE provider_reference IS NOT NULL AND status NOT IN ('EXPIRED', 'CANCELLED', 'REFUNDED', 'DISPUTED');
