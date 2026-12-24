-- The companies stay: which rows had none is not recorded, and the earlier
-- release reads the column the same way.
DROP INDEX IF EXISTS idx_ap_invoices_company_status;
