-- Two permissions the routes need and no migration defined:
-- approving a distribution transfer is a duty of its own, and the job queue
-- and metrics pages are for operators, not for every signed-in user.
INSERT INTO permissions (name, description) VALUES
    ('distribution.transfers.approve', 'Approve a transfer order created by someone else'),
    ('system.operations.view', 'View the background job queue and application metrics')
ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description;

INSERT INTO role_permissions (role_id, permission_id)
SELECT r.id, p.id
FROM roles r
JOIN permissions p ON p.name IN ('distribution.transfers.approve', 'system.operations.view')
WHERE LOWER(TRIM(r.name)) IN ('admin', 'administrator')
ON CONFLICT DO NOTHING;
