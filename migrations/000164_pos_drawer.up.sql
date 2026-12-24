-- A refund at the till did not say which drawer the money came out of, so closing
-- a session after one showed a difference. And whoever could look at the point of
-- sale could also sell; that is a permission of its own now, granted to every role
-- that could until today.
--
-- Read-only checks.
-- Products that cannot be sold at the till until somebody chooses their tax; one
-- of 0% says that there is none:
--   SELECT id, sku FROM products WHERE is_active AND deleted_at IS NULL AND tax_id IS NULL;
-- Terminals with more than one open session; close the ones nobody uses:
--   SELECT terminal_id, ARRAY_AGG(id) FROM pos_sessions WHERE status = 'OPEN' GROUP BY terminal_id HAVING COUNT(*) > 1;
-- Tickets that an earlier release completed or refunded without their journal,
-- or, on a terminal with a warehouse, without their stock:
--   SELECT t.id, t.number, t.status FROM pos_tickets t JOIN pos_sessions s ON s.id = t.session_id JOIN pos_terminals m ON m.id = s.terminal_id
--   WHERE t.status IN ('COMPLETED', 'REFUNDED') AND (
--     NOT EXISTS (SELECT 1 FROM journal_entries e WHERE e.source_module = 'POS.SALE' AND e.memo = 'POS sale ' || t.id)
--     OR m.warehouse_id IS NOT NULL AND EXISTS (SELECT 1 FROM pos_ticket_lines l WHERE l.ticket_id = t.id
--        AND NOT EXISTS (SELECT 1 FROM inventory_tx x WHERE x.code = 'POS-SALE-' || t.id || '-' || l.id)));
--
-- Tickets paid in part, which keep their session from being closed until they are
-- completed or refunded:
--   SELECT t.id, t.number, t.session_id FROM pos_tickets t WHERE t.status = 'DRAFT' AND EXISTS (SELECT 1 FROM pos_payments p WHERE p.ticket_id = t.id);
-- Refunds that did not take back the journal or the stock of the sale; these need a
-- manual journal and adjustment:
--   SELECT t.id, t.number FROM pos_tickets t WHERE t.status = 'REFUNDED' AND (
--     EXISTS (SELECT 1 FROM journal_entries e WHERE e.source_module = 'POS.SALE' AND e.memo = 'POS sale ' || t.id)
--       AND NOT EXISTS (SELECT 1 FROM journal_entries e WHERE e.source_module = 'POS.REFUND' AND e.memo = 'POS refund ' || t.id
--         OR e.source_module = 'POS.SALE:REVERSAL' AND e.memo = 'Void POS sale ' || t.id)
--     OR EXISTS (SELECT 1 FROM pos_ticket_lines l JOIN inventory_tx x ON x.code = 'POS-SALE-' || t.id || '-' || l.id WHERE l.ticket_id = t.id
--       AND NOT EXISTS (SELECT 1 FROM inventory_tx b WHERE b.code = 'POS-REFUND-' || t.id || '-' || l.id)));
-- Sessions that are open. An earlier release opened one for whoever looked at the
-- page first, and only that person or a manager can close it:
--   SELECT s.id, m.code, u.email, s.opened_at FROM pos_sessions s JOIN pos_terminals m ON m.id = s.terminal_id JOIN users u ON u.id = s.cashier_id WHERE s.status = 'OPEN';
--
-- Run it before the new release is started: until then nobody but managers sells.
-- Locks: the foreign keys and the index stop writes to pos_tickets, pos_sessions
-- and users for a moment. After 5 seconds of waiting for them it gives up and has
-- changed nothing; run "migrate force 163" and then the migration again.
SET lock_timeout = '5s';
CREATE TABLE pos_refunds (
    ticket_id   BIGINT PRIMARY KEY REFERENCES pos_tickets(id) ON DELETE CASCADE,
    session_id  BIGINT NOT NULL REFERENCES pos_sessions(id) ON DELETE RESTRICT,
    cash_amount NUMERIC(20, 2) NOT NULL CHECK (cash_amount >= 0 AND cash_amount <> 'NaN'),
    reason      TEXT NOT NULL,
    created_by  BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX idx_pos_refunds_session ON pos_refunds (session_id);
CREATE INDEX idx_pos_tickets_session ON pos_tickets (session_id);

INSERT INTO permissions (name, description) VALUES ('pos.sell', 'Open a till, sell and take payments') ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions (role_id, permission_id)
SELECT DISTINCT rp.role_id, sell.id
FROM role_permissions rp JOIN permissions p ON p.id = rp.permission_id AND p.name IN ('pos.view', 'pos.manage')
CROSS JOIN permissions sell WHERE sell.name = 'pos.sell'
ON CONFLICT DO NOTHING;

RESET lock_timeout;
