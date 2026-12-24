-- Every payable belongs to a company. Rows written before the application
-- stamped it take the company of the goods receipt, else of the order, else of
-- the supplier; with a single company there is only one answer.
--
-- Pre-check (read-only): what will still have no company, and is therefore
-- shown to nobody until an administrator sets it:
--   SELECT i.id, i.number FROM ap_invoices i
--   LEFT JOIN grns g ON g.id = i.grn_id LEFT JOIN warehouses w ON w.id = g.warehouse_id
--   LEFT JOIN branches b ON b.id = w.branch_id LEFT JOIN pos p ON p.id = i.po_id
--   LEFT JOIN suppliers s ON s.id = i.supplier_id
--   WHERE COALESCE(i.company_id, g.company_id, b.company_id, p.company_id, s.company_id) IS NULL
--     AND (SELECT COUNT(*) FROM companies) > 1;
UPDATE ap_invoices i
SET company_id = src.company_id
FROM (
    SELECT i2.id, COALESCE(g.company_id, b.company_id, p.company_id, s.company_id,
                           (SELECT MIN(id) FROM companies HAVING COUNT(*) = 1)) AS company_id
    FROM ap_invoices i2
    LEFT JOIN grns g ON g.id = i2.grn_id
    LEFT JOIN warehouses w ON w.id = g.warehouse_id
    LEFT JOIN branches b ON b.id = w.branch_id
    LEFT JOIN pos p ON p.id = i2.po_id
    LEFT JOIN suppliers s ON s.id = i2.supplier_id
    WHERE i2.company_id IS NULL
) src
WHERE src.id = i.id AND src.company_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_ap_invoices_company_status ON ap_invoices (company_id, status);
