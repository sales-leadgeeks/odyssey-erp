-- The company of the journals that were posted before 000175.
--
-- It comes from the lines, their departments and branches, the document, the accounts of a
-- manual entry, the entry that a reversal takes back, or the only company there is, in
-- this order. Nothing is guessed: what leads to none
-- or to several stays without one. These entries, read-only, after the upgrade:
--   SELECT id, number, date, source_module, memo FROM journal_entries WHERE company_id IS NULL ORDER BY date, id;
-- Eliminations are among them; they are between companies. For the others, decide and run
--   UPDATE journal_entries SET company_id = <company> WHERE id = <id>;
--   UPDATE journal_lines SET dim_company_id = <company> WHERE je_id = <id> AND dim_company_id IS NULL;
--
-- It also adds the index that finds the lines of an entry; there was none.
--
-- Locks: writes to the ledger wait until it is done, some fifteen to thirty seconds for
-- 400,000 entries; reading goes on. Entries that an old
-- program posts afterwards have no company: the UPDATE statements may be repeated.
CREATE EXTENSION IF NOT EXISTS "uuid-ossp"; -- repeats the ids that documents give their journals

LOCK TABLE journal_entries, journal_lines IN SHARE ROW EXCLUSIVE MODE;

UPDATE journal_entries e SET company_id = l.company
FROM (SELECT je_id, MIN(dim_company_id) AS company FROM journal_lines WHERE dim_company_id IS NOT NULL GROUP BY je_id HAVING COUNT(DISTINCT dim_company_id) = 1) l
WHERE e.company_id IS NULL AND l.je_id = e.id;

UPDATE journal_entries e SET company_id = l.company
FROM (SELECT je_id, MIN(company) AS company FROM (
        SELECT l.je_id, d.company_id AS company FROM journal_lines l JOIN departments d ON d.id = l.department_id
        UNION ALL SELECT l.je_id, c.company_id FROM journal_lines l JOIN cost_centers c ON c.id = l.cost_center_id
        UNION ALL SELECT l.je_id, b.company_id FROM journal_lines l JOIN branches b ON b.id = l.dim_branch_id
    ) named GROUP BY je_id HAVING COUNT(DISTINCT company) = 1) l
WHERE e.company_id IS NULL AND l.je_id = e.id AND NOT EXISTS (SELECT 1 FROM journal_lines o WHERE o.je_id = e.id AND o.dim_company_id IS NOT NULL);

WITH documents(module, key, company) AS (
    SELECT 'AR.INVOICE', 'ARINV:' || d.id, c.company_id FROM ar_invoices d JOIN customers c ON c.id = d.customer_id
    UNION ALL SELECT 'AR.PAYMENT', 'ARPAY:' || d.id, c.company_id FROM ar_payments d JOIN ar_invoices i ON i.id = d.ar_invoice_id JOIN customers c ON c.id = i.customer_id
    UNION ALL SELECT 'AR.PAYMENT.FX', 'AR_PAYMENT_FX:' || a.ar_payment_id || ':' || a.ar_invoice_id, c.company_id FROM ar_payment_allocations a JOIN ar_invoices i ON i.id = a.ar_invoice_id JOIN customers c ON c.id = i.customer_id
    UNION ALL SELECT 'AR.CREDIT_NOTE', 'ARCN:' || d.id, c.company_id FROM ar_credit_notes d JOIN customers c ON c.id = d.customer_id
    UNION ALL SELECT 'PROCUREMENT.AP_INVOICE', 'APINV:' || d.id, COALESCE(d.company_id, s.company_id) FROM ap_invoices d JOIN suppliers s ON s.id = d.supplier_id
    UNION ALL SELECT 'PROCUREMENT.AP_DEBIT_NOTE', 'APDN:' || d.id, COALESCE(i.company_id, s.company_id) FROM ap_debit_notes d JOIN ap_invoices i ON i.id = d.ap_invoice_id JOIN suppliers s ON s.id = d.supplier_id
    UNION ALL SELECT 'PROCUREMENT.AP_PAYMENT', 'APPAY:' || d.id, COALESCE(i.company_id, s.company_id) FROM ap_payments d LEFT JOIN ap_payment_allocations a ON a.ap_payment_id = d.id
        LEFT JOIN ap_invoices i ON i.id = COALESCE(a.ap_invoice_id, d.ap_invoice_id) LEFT JOIN suppliers s ON s.id = COALESCE(d.supplier_id, i.supplier_id)
    UNION ALL SELECT 'AP.PAYMENT.FX', 'AP_PAYMENT_FX:' || a.ap_payment_id || ':' || a.ap_invoice_id, COALESCE(i.company_id, s.company_id) FROM ap_payment_allocations a JOIN ap_invoices i ON i.id = a.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id
    UNION ALL SELECT 'PROCUREMENT.GRN', 'GRN:' || d.id, COALESCE(d.company_id, o.company_id, b.company_id) FROM grns d LEFT JOIN pos o ON o.id = d.po_id JOIN warehouses w ON w.id = d.warehouse_id JOIN branches b ON b.id = w.branch_id
    UNION ALL SELECT 'POS.SALE', 'POS:' || d.id, d.company_id FROM pos_tickets d
    UNION ALL SELECT 'POS.REFUND', 'POS:REFUND:' || d.id, d.company_id FROM pos_tickets d
    UNION ALL SELECT 'MRP.MATERIAL', 'MRP-MATERIAL:' || d.id, d.company_id FROM mrp_material_movements d
    UNION ALL SELECT 'MRP.PRODUCTION_RECEIPT', 'MRP-RECEIPT:' || d.id, d.company_id FROM mrp_production_events d
    UNION ALL SELECT 'FIXED_ASSET_DEPRECIATION', 'asset-depreciation:' || d.id || ':' || TO_CHAR(m, 'YYYY-MM'), d.company_id FROM fixed_assets d
        CROSS JOIN LATERAL GENERATE_SERIES(DATE_TRUNC('month', d.in_service_date), COALESCE(d.last_depreciated_on, d.in_service_date), INTERVAL '1 month') m
    UNION ALL SELECT 'FIXED_ASSET_DISPOSAL', 'asset-disposal:' || d.id, d.company_id FROM fixed_assets d
    UNION ALL SELECT x.module, x.prefix || t.code || ':' || l.product_id, b.company_id
        FROM inventory_tx t JOIN inventory_tx_lines l ON l.tx_id = t.id
        JOIN warehouses w ON w.id = COALESCE(t.warehouse_id, l.src_warehouse_id, l.dst_warehouse_id) JOIN branches b ON b.id = w.branch_id
        CROSS JOIN LATERAL (VALUES ('INVENTORY.ADJUSTMENT', 'ADJ:'), ('PROCUREMENT.GOODS_RETURN', 'ADJ:')) x(module, prefix)
    UNION ALL SELECT 'SALES.RETURN_INVENTORY', 'RETURN:' || r.id || ':' || t.code || ':' || l.product_id, r.company_id
        FROM return_delivery_orders r JOIN inventory_tx t ON t.ref_module = 'RETURN_DELIVERY' AND STARTS_WITH(t.code, 'RDO-' || r.number || '-') JOIN inventory_tx_lines l ON l.tx_id = t.id
)
UPDATE journal_entries e SET company_id = d.company
FROM (SELECT module, uuid_generate_v5(uuid_nil(), key) AS source, MIN(company) AS company FROM documents WHERE company IS NOT NULL GROUP BY 1, 2 HAVING COUNT(DISTINCT company) = 1) d
WHERE e.company_id IS NULL AND e.source_module = d.module AND e.source_id = d.source;

UPDATE journal_entries e SET company_id = i.company
FROM (SELECT 'FX_REVALUATION:' || p.id || ':' || x.kind || ':' || x.id AS key, x.company FROM periods p CROSS JOIN (
        SELECT 'AR_INVOICE' AS kind, d.id, c.company_id AS company FROM ar_invoices d JOIN customers c ON c.id = d.customer_id WHERE d.fx_rate IS NOT NULL
        UNION ALL SELECT 'AP_INVOICE', d.id, COALESCE(d.company_id, s.company_id) FROM ap_invoices d JOIN suppliers s ON s.id = d.supplier_id WHERE d.fx_rate IS NOT NULL) x) i
WHERE e.company_id IS NULL AND e.source_module = 'FX.REVALUATION' AND e.memo = i.key AND i.company IS NOT NULL;

UPDATE journal_entries e SET company_id = b.company
FROM (SELECT entry, MIN(company_id) AS company FROM (
        SELECT t.gl_journal_id AS entry, a.company_id FROM bank_transactions t JOIN bank_accounts a ON a.id = t.bank_account_id
        UNION ALL SELECT j.id, a.company_id FROM journal_entries j JOIN bank_transactions t ON t.id = j.source_id JOIN bank_accounts a ON a.id = t.bank_account_id WHERE j.source_module = 'FINANCE.BANKING'
    ) named GROUP BY entry HAVING COUNT(DISTINCT company_id) = 1) b
WHERE e.company_id IS NULL AND b.entry = e.id;

-- Only what a person entered: the account mapping has one account for the whole
-- installation, so an automatic posting says nothing by its accounts.
UPDATE journal_entries e SET company_id = a.company
FROM (SELECT l.je_id, MIN(a.company_id) AS company FROM journal_lines l JOIN accounts a ON a.id = l.account_id WHERE a.company_id IS NOT NULL GROUP BY l.je_id HAVING COUNT(DISTINCT a.company_id) = 1) a
WHERE e.company_id IS NULL AND e.source_module IN ('MANUAL', 'MANUAL:REVERSAL') AND a.je_id = e.id AND NOT EXISTS (SELECT 1 FROM journal_lines l WHERE l.je_id = e.id AND l.dim_company_id IS NOT NULL);

UPDATE journal_entries e SET company_id = o.company_id
FROM journal_entries o
WHERE e.company_id IS NULL AND o.company_id IS NOT NULL AND e.source_module = o.source_module || ':REVERSAL' AND e.source_id = uuid_generate_v5(uuid_nil(), 'journal-reversal:' || o.id);

-- Earlier releases gave a reversal an id of its own; the audit record knows both entries.
UPDATE journal_entries e SET company_id = o.company_id
FROM audit_logs a JOIN journal_entries o ON o.id::text = a.entity_id
WHERE e.company_id IS NULL AND o.company_id IS NOT NULL AND a.action = 'journal.reverse' AND a.meta->>'reversal_id' = e.id::text;

UPDATE journal_entries e SET company_id = c.id
FROM (SELECT MIN(id) AS id FROM companies HAVING COUNT(*) = 1) c
WHERE e.company_id IS NULL;

UPDATE journal_lines l SET dim_company_id = e.company_id
FROM journal_entries e
WHERE e.id = l.je_id AND l.dim_company_id IS NULL AND e.company_id IS NOT NULL;

CREATE INDEX idx_journal_entries_company ON journal_entries(company_id, date);
CREATE INDEX idx_journal_lines_entry ON journal_lines(je_id);
