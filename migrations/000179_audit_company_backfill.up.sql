-- The company of the audit records from before 000178: that of the journal, the one that
-- the record names, the one in which the user of an account works, that of the document or
-- the warehouse, or the only company there is. Nothing is guessed. What leads to none is
-- shown to administrators of the whole installation only. These records, read-only:
--   SELECT entity, action, COUNT(*) FROM audit_logs WHERE company_id IS NULL GROUP BY 1, 2 ORDER BY 3 DESC;
--
-- Locks: nothing waits for the updates; new records wait while the index is built. Records
-- that a program of the earlier release still writes have no company: the updates may be
-- repeated.
UPDATE audit_logs a SET company_id = e.company_id
FROM journal_entries e
WHERE a.company_id IS NULL AND a.entity IN ('journal_entry', 'journal_entries') AND a.entity_id = e.id::text AND e.company_id IS NOT NULL;

UPDATE audit_logs a SET company_id = e.company_id
FROM source_links l JOIN journal_entries e ON e.id = l.je_id
WHERE a.company_id IS NULL AND a.entity = l.module AND a.entity_id = l.ref_id::text AND e.company_id IS NOT NULL;

UPDATE audit_logs a SET company_id = c.id
FROM companies c
WHERE a.company_id IS NULL AND a.meta->>'company_id' = c.id::text;

UPDATE audit_logs a SET company_id = w.company
FROM (SELECT user_id, MIN(company_id) AS company FROM rbac_user_role_assignments GROUP BY user_id HAVING COUNT(DISTINCT company_id) = 1) w
WHERE a.company_id IS NULL AND a.entity = 'account_security' AND a.actor_id = w.user_id;

UPDATE audit_logs a SET company_id = d.company
FROM (
    SELECT 'ar_invoice' AS entity, i.id, c.company_id AS company FROM ar_invoices i JOIN customers c ON c.id = i.customer_id
    UNION ALL SELECT 'ar_payment', p.id, c.company_id FROM ar_payments p JOIN ar_invoices i ON i.id = p.ar_invoice_id JOIN customers c ON c.id = i.customer_id
    UNION ALL SELECT 'ap_invoice', i.id, COALESCE(i.company_id, s.company_id) FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id
    UNION ALL SELECT 'ap_payment', p.id, MIN(COALESCE(i.company_id, s.company_id)) FROM ap_payments p JOIN ap_payment_allocations l ON l.ap_payment_id = p.id
        JOIN ap_invoices i ON i.id = l.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id GROUP BY p.id HAVING COUNT(DISTINCT COALESCE(i.company_id, s.company_id)) = 1
) d
WHERE a.company_id IS NULL AND a.entity = d.entity AND a.entity_id = d.id::text;

UPDATE audit_logs a SET company_id = d.company_id
FROM (
    SELECT 'PR_' AS action, id, company_id FROM prs
    UNION ALL SELECT 'PO_', id, company_id FROM pos
    UNION ALL SELECT 'GRN_', g.id, COALESCE(g.company_id, b.company_id) FROM grns g JOIN warehouses w ON w.id = g.warehouse_id JOIN branches b ON b.id = w.branch_id
    UNION ALL SELECT 'GOODS_RETURN_', id, company_id FROM goods_return_grns
) d
WHERE a.company_id IS NULL AND a.entity = 'procurement' AND STARTS_WITH(a.action, d.action) AND a.entity_id = d.id::text;

UPDATE audit_logs a SET company_id = b.company_id
FROM warehouses w JOIN branches b ON b.id = w.branch_id
WHERE a.company_id IS NULL AND a.entity = 'inventory_tx' AND a.meta->>'warehouse_id' = w.id::text;

UPDATE audit_logs a SET company_id = c.id
FROM (SELECT MIN(id) AS id FROM companies HAVING COUNT(*) = 1) c
WHERE a.company_id IS NULL;

CREATE INDEX idx_audit_logs_company ON audit_logs(company_id, occurred_at DESC);
