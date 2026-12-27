-- name: LetterheadOfCompany :one
SELECT c.name, COALESCE(c.address, '')::text AS address, COALESCE(c.tax_id, '')::text AS tax_id, COALESCE(l.kind, '')::text AS kind, l.content
FROM companies c LEFT JOIN company_logos l ON l.company_id = c.id WHERE c.id = @company_id;

-- name: LogoOfCompany :one
SELECT kind, content FROM company_logos WHERE company_id = @company_id;

-- name: SaveCompanyLogo :exec
INSERT INTO company_logos (company_id, kind, content, uploaded_by) VALUES (@company_id, @kind, @content, @uploaded_by)
ON CONFLICT (company_id) DO UPDATE SET kind = EXCLUDED.kind, content = EXCLUDED.content, uploaded_by = EXCLUDED.uploaded_by, uploaded_at = NOW();

-- name: RemoveCompanyLogo :execrows
DELETE FROM company_logos WHERE company_id = @company_id;
