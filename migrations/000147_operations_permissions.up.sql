-- Routes that used to answer every signed-in user now require a permission.
--
-- Two of those permissions are new: approving a distribution transfer is a duty
-- of its own, and the job queue and metrics pages are for operators.
INSERT INTO permissions (name, description) VALUES
    ('distribution.transfers.approve', 'Approve a transfer order created by someone else'),
    ('system.operations.view', 'View the background job queue and application metrics')
ON CONFLICT (name) DO NOTHING;

-- The others exist only where a seed or bootstrap-admin created them, and an
-- administrator provisioned by an earlier release may not hold them. Define
-- them, so that upgrading does not take pages away from administrators.
INSERT INTO permissions (name, description) VALUES
    ('report.view', 'Odyssey application permission'),
    ('finance.gl.view', 'Odyssey application permission'),
    ('finance.gl.edit', 'Odyssey application permission'),
    ('finance.payment.view', 'Odyssey application permission'),
    ('finance.payment.propose', 'Odyssey application permission'),
    ('finance.payment.approve', 'Odyssey application permission'),
    ('finance.payment.export', 'Odyssey application permission'),
    ('finance.payment.execute', 'Odyssey application permission'),
    ('finance.forecast.view', 'Odyssey application permission'),
    ('finance.forecast.manage', 'Odyssey application permission'),
    ('logistics.fleet.view', 'Odyssey application permission'),
    ('logistics.fleet.manage', 'Odyssey application permission'),
    ('logistics.plan.view', 'Odyssey application permission'),
    ('logistics.plan.manage', 'Odyssey application permission'),
    ('logistics.freight.view', 'Odyssey application permission'),
    ('logistics.freight.manage', 'Odyssey application permission'),
    ('pos.view', 'Odyssey application permission'),
    ('pos.manage', 'Odyssey application permission'),
    ('wms.view', 'Odyssey application permission'),
    ('wms.manage', 'Odyssey application permission'),
    ('projects.view', 'Odyssey application permission'),
    ('projects.manage', 'Odyssey application permission'),
    ('documents.view', 'Odyssey application permission'),
    ('org.view', 'Odyssey application permission')
ON CONFLICT (name) DO NOTHING;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
CROSS JOIN permissions p
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator')
  AND (p.name LIKE 'distribution.%' OR p.name IN (
    'system.operations.view',
    'report.view', 'finance.gl.view', 'finance.gl.edit', 'finance.payment.view', 'finance.payment.propose', 'finance.payment.approve', 'finance.payment.export', 'finance.payment.execute', 'finance.forecast.view', 'finance.forecast.manage', 'logistics.fleet.view', 'logistics.fleet.manage', 'logistics.plan.view', 'logistics.plan.manage', 'logistics.freight.view', 'logistics.freight.manage', 'pos.view', 'pos.manage', 'wms.view', 'wms.manage', 'projects.view', 'projects.manage', 'documents.view', 'org.view'
  ))
ON CONFLICT DO NOTHING;
