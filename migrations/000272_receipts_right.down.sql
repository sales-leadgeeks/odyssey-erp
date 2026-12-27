-- Receipts go with procurement.edit again: who had the new right alone can receive nothing.
DELETE FROM permissions WHERE name='procurement.receive';
