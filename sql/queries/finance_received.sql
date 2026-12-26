-- name: ReceivedNotInvoicedInLedger :one
-- What the account has in all, with entries that belong to no order.
SELECT ROUND(COALESCE(SUM(l.credit - l.debit), 0), 2)::text
FROM journal_lines l JOIN journal_entries e ON e.id = l.je_id
WHERE e.status = 'POSTED' AND l.dim_company_id = @company_id::bigint
    AND l.account_id = (SELECT m.account_id FROM account_mappings m WHERE m.module = 'GRN' AND m.key = 'grn.grir' AND (m.company_id = @company_id::bigint OR m.company_id IS NULL) ORDER BY m.company_id NULLS LAST LIMIT 1);

-- name: LockOrderForClearing :one
-- An invoice that is being posted for the order holds the same lock.
-- Orders of the first releases may have no company; their documents have. first_receipt is zero when nothing has arrived.
SELECT COALESCE((SELECT MIN(g.id) FROM grns g WHERE g.po_id = o.id AND g.status = 'POSTED'), 0)::bigint AS first_receipt FROM pos o
WHERE o.id = @id AND (o.company_id = @company_id::bigint OR o.company_id IS NULL) FOR NO KEY UPDATE;

-- name: LockReceiptForClearing :one
SELECT g.id FROM grns g JOIN warehouses w ON w.id = g.warehouse_id JOIN branches b ON b.id = w.branch_id
WHERE g.id = @id AND COALESCE(g.company_id, b.company_id) = @company_id::bigint AND g.po_id IS NULL FOR NO KEY UPDATE OF g;

-- name: AddClearing :one
INSERT INTO grir_clearings (company_id, po_id, grn_id, amount, cleared_on, reason, cleared_by)
VALUES (@company_id, NULLIF(@po_id::bigint, 0), @grn_id, (@amount::text)::numeric, @cleared_on, @reason, @cleared_by) RETURNING id;

-- name: Clearings :many
SELECT c.id, COALESCE(c.po_id, 0)::bigint AS po_id, c.grn_id, COALESCE(o.number, g.number)::text AS number, c.amount::text AS amount, c.cleared_on, c.reason, u.name AS cleared_by, c.cleared_at, c.undone_at, COALESCE(x.name, '')::text AS undone_by, c.undone_reason
FROM grir_clearings c JOIN users u ON u.id = c.cleared_by JOIN grns g ON g.id = c.grn_id LEFT JOIN pos o ON o.id = c.po_id LEFT JOIN users x ON x.id = c.undone_by
WHERE c.company_id = $1 ORDER BY c.id DESC LIMIT 50;

-- name: UndoClearing :one
UPDATE grir_clearings SET undone_by = @undone_by::bigint, undone_at = NOW(), undone_reason = @reason
WHERE id = @id AND company_id = @company_id AND undone_at IS NULL RETURNING grn_id, cleared_on;
