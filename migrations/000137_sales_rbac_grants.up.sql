-- 000137: grant the sales permissions whose routes now enforce them.
--
-- Until this release /sales/orders/{id}/confirm and /cancel were guarded by
-- sales.order.edit, /sales/quotations/{id}/reject by sales.quotation.approve
-- and /sales/quotations/{id}/convert by sales.order.create. The routes now
-- require sales.order.confirm, sales.order.cancel, sales.quotation.reject and
-- sales.quotation.convert (convert also keeps sales.order.create). Each role
-- that held the old guard receives the new permission so nobody loses an
-- action on deploy. The permission rows exist since 000013.
--
-- Idempotent: every grant is ON CONFLICT DO NOTHING, so re-running changes
-- nothing. Deploy together with the route change (a user with only
-- sales.order.edit is refused confirm/cancel by the new code until this runs).

-- confirm + cancel for roles holding sales.order.edit
INSERT INTO role_permissions (role_id, permission_id)
SELECT rp.role_id, np.id
FROM role_permissions rp
JOIN permissions sp ON sp.id = rp.permission_id
CROSS JOIN permissions np
WHERE sp.name = 'sales.order.edit'
  AND np.name IN ('sales.order.confirm', 'sales.order.cancel')
ON CONFLICT DO NOTHING;

-- reject for roles holding sales.quotation.approve
INSERT INTO role_permissions (role_id, permission_id)
SELECT rp.role_id, np.id
FROM role_permissions rp
JOIN permissions sp ON sp.id = rp.permission_id
CROSS JOIN permissions np
WHERE sp.name = 'sales.quotation.approve'
  AND np.name = 'sales.quotation.reject'
ON CONFLICT DO NOTHING;

-- convert for roles holding sales.order.create
INSERT INTO role_permissions (role_id, permission_id)
SELECT rp.role_id, np.id
FROM role_permissions rp
JOIN permissions sp ON sp.id = rp.permission_id
CROSS JOIN permissions np
WHERE sp.name = 'sales.order.create'
  AND np.name = 'sales.quotation.convert'
ON CONFLICT DO NOTHING;
