-- name: AdvancesRevalued :one
-- Whether a company revalues advances at the end of a month. Without a choice they keep their rate.
SELECT COALESCE((SELECT s.revalued FROM company_advance_settings s WHERE s.company_id = @company_id), FALSE)::boolean AS revalued;

-- name: SetAdvancesRevalued :exec
INSERT INTO company_advance_settings (company_id, revalued, changed_by) VALUES (@company_id, @revalued, @changed_by)
ON CONFLICT (company_id) DO UPDATE SET revalued = EXCLUDED.revalued, changed_by = EXCLUDED.changed_by, changed_at = NOW();
