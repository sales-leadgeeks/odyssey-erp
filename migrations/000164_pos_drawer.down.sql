-- The drawers of the refunds are lost. The permission goes with its grants; the
-- earlier release lets everybody sell who holds pos.view.
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name = 'pos.sell');
DELETE FROM permissions WHERE name = 'pos.sell';
DROP INDEX idx_pos_tickets_session;
DROP TABLE pos_refunds;
