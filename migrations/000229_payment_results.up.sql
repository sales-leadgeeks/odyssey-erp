-- The worker asks providers what has become of payments that are on their way, those first that it has not asked about
-- for the longest time. Existing payments are asked about at once.
ALTER TABLE payment_executions ADD COLUMN looked_at TIMESTAMPTZ;
CREATE INDEX idx_payment_executions_on_their_way ON payment_executions (looked_at NULLS FIRST, id) WHERE state IN ('SUBMITTED', 'AMBIGUOUS', 'PARTIALLY_SETTLED');

-- Connections of providers that pay suppliers have a kind of their own. Before, people wrote them by hand.
-- Read-only check: SELECT id, company_id, type FROM connector_connections WHERE provider IN ('midtrans_iris', 'midtrans-iris', 'midtransiris', 'iris') AND type <> 'payout';
UPDATE connector_connections SET type = 'payout', updated_at = NOW() WHERE provider IN ('midtrans_iris', 'midtrans-iris', 'midtransiris', 'iris') AND type <> 'payout';
