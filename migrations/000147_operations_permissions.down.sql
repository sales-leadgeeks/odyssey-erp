-- Removes the two permissions the up migration introduced, recognised by their
-- description: a row that already existed kept its own and stays, with its
-- grants. The other definitions and the administrator grants stay too, because
-- nothing tells them from ones that were there before, and earlier releases
-- check the same names.
DELETE FROM permissions
WHERE (name, description) IN (
    ('distribution.transfers.approve', 'Approve a transfer order created by someone else'),
    ('system.operations.view', 'View the background job queue and application metrics')
);
