-- name: AdvanceSettings :one
-- What the accountant of a company has chosen about advances. Without a row they keep their rate and have no VAT.
SELECT revalued, customer_vat_from, supplier_vat_from FROM company_advance_settings WHERE company_id = @company_id;

-- name: SetAdvanceSettings :exec
INSERT INTO company_advance_settings (company_id, revalued, customer_vat_from, supplier_vat_from, changed_by) VALUES (@company_id, @revalued, @customer_vat_from, @supplier_vat_from, @changed_by)
ON CONFLICT (company_id) DO UPDATE SET revalued = EXCLUDED.revalued, customer_vat_from = EXCLUDED.customer_vat_from, supplier_vat_from = EXCLUDED.supplier_vat_from, changed_by = EXCLUDED.changed_by, changed_at = NOW();
