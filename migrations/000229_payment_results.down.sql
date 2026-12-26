-- The kind of the connections stays: the release before does not look at it.
DROP INDEX idx_payment_executions_on_their_way;
ALTER TABLE payment_executions DROP COLUMN looked_at;
