-- Whether a company uses a part of the program. It does until somebody switches it off on /settings/modules.
--
-- company_module_features exists since 000082, and nothing has read or written it. A row that is there was put in by hand, and
-- with its default (enabled = FALSE) it would now take the module away. So every row that is there says that the module is in
-- use from now on, as it was, and so does the default. If you had plans with these rows, look at them before:
--     SELECT * FROM company_module_features WHERE NOT enabled;
UPDATE company_module_features SET enabled = TRUE WHERE NOT enabled;
ALTER TABLE company_module_features ALTER COLUMN enabled SET DEFAULT TRUE;

CREATE FUNCTION company_uses(p_company BIGINT, p_module TEXT) RETURNS BOOLEAN LANGUAGE sql STABLE AS $$
    SELECT COALESCE((SELECT f.enabled FROM company_module_features f WHERE f.company_id = p_company AND f.module = p_module), TRUE)
$$;
