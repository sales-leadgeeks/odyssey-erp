DELETE FROM role_permissions
WHERE permission_id IN (
    SELECT id FROM permissions WHERE name IN ('distribution.transfers.approve', 'system.operations.view')
);
DELETE FROM permissions WHERE name IN ('distribution.transfers.approve', 'system.operations.view');
