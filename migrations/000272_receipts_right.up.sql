-- Whoever orders goods should not have to be the one who says that they came. Roles that could do both keep both, until
-- somebody decides otherwise.
INSERT INTO permissions(name,description) VALUES('procurement.receive','Record and post goods receipts') ON CONFLICT (name) DO NOTHING;
INSERT INTO role_permissions(role_id,permission_id)
SELECT rp.role_id,n.id FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id AND p.name='procurement.edit' CROSS JOIN permissions n WHERE n.name='procurement.receive'
ON CONFLICT DO NOTHING;
