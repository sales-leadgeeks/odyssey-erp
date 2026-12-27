-- What a company has of the things that it needs before its first posting, see internal/gettingstarted.

-- name: CompanySetup :one
SELECT ARRAY(SELECT DISTINCT a.type::text FROM accounts a WHERE a.is_active AND (a.company_id = @company_id::bigint OR a.company_id IS NULL))::text[] AS account_types,
    EXISTS (SELECT 1 FROM accounting_periods p JOIN periods l ON l.id = p.period_id WHERE p.company_id = @company_id::bigint AND p.status = 'OPEN' AND l.status = 'OPEN' AND @today::date BETWEEN p.start_date AND p.end_date) AS period,
    EXISTS (SELECT 1 FROM taxes) AS tax_rate,
    EXISTS (SELECT 1 FROM company_tax_identities i WHERE i.company_id = @company_id::bigint AND i.effective_from <= @today::date AND (i.effective_to IS NULL OR i.effective_to >= @today::date)) AS tax_identity,
    EXISTS (SELECT 1 FROM branches b WHERE b.company_id = @company_id::bigint) AS branch,
    EXISTS (SELECT 1 FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE b.company_id = @company_id::bigint) AS warehouse,
    EXISTS (SELECT 1 FROM units) AS unit,
    (SELECT COUNT(DISTINCT a.user_id) FROM rbac_user_role_assignments a JOIN users u ON u.id = a.user_id AND u.is_active
        WHERE a.company_id = @company_id::bigint AND a.user_id <> @worker::bigint AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())) AS people,
    EXISTS (SELECT 1 FROM users u WHERE u.id = @worker::bigint AND u.is_active) AS worker,
    ARRAY(SELECT n.step FROM setup_steps_not_needed n WHERE n.company_id = @company_id::bigint)::text[] AS not_needed;

-- name: MappedPostings :many
-- The keys with an account that takes postings. The choice of a company counts before that for all of them, as in the postings.
SELECT m.posting::text FROM (SELECT DISTINCT ON (x.module, x.key) x.key AS posting, x.account_id FROM account_mappings x
    WHERE x.company_id = @company_id::bigint OR x.company_id IS NULL ORDER BY x.module, x.key, x.company_id NULLS LAST) m JOIN accounts a ON a.id = m.account_id AND a.is_active;

-- name: SetupStepNotNeeded :execrows
INSERT INTO setup_steps_not_needed(company_id, step, said_by) VALUES (@company_id, @step, @said_by) ON CONFLICT DO NOTHING;

-- name: SetupStepNeeded :execrows
DELETE FROM setup_steps_not_needed WHERE company_id = @company_id AND step = @step;
