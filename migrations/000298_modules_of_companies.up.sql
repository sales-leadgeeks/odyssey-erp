-- Whether a company uses a part of the program. It does until somebody switches it off (company_module_features, which
-- nothing has read or written until now; a row that somebody put there by hand with enabled = FALSE begins to count).
CREATE FUNCTION company_uses(p_company BIGINT, p_module TEXT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT COALESCE((SELECT f.enabled FROM company_module_features f WHERE f.company_id = p_company AND f.module = p_module), TRUE)
$$;
