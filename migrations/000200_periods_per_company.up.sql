-- Every company closes its own months. A month of the ledger (periods) stays one row for all, because
-- consolidation compares the same month of several companies. Its closing row (accounting_periods) was
-- one for all as well: only the first company could keep a month, and its close locked everybody.
--
-- What this does to existing data:
-- * A closing row without a company becomes one row for each company, in the same state. Close runs, tax
--   periods, board packs and variance rules move to the row of their company.
-- * A month that one company has closed for good was locked for all. It stays locked for the companies
--   that exist now. One that is closed provisionally is so for its own company only.
-- * To see both before migrating:
--     SELECT p.code, a.company_id, a.status FROM accounting_periods a JOIN periods p ON p.id = a.period_id
--      WHERE a.company_id IS NULL OR a.status <> 'OPEN' ORDER BY p.start_date;
--
-- Migrate while the release before is stopped: it closes a month for everybody.
CREATE FUNCTION ledger_period_status(p_period bigint, p_companies bigint[]) RETURNS text LANGUAGE sql STABLE AS $$
    -- OPEN, CLOSED (provisionally) or LOCKED for the companies together; for all without a company.
    SELECT CASE
        WHEN p.status <> 'OPEN' THEN p.status::text
        WHEN EXISTS (SELECT 1 FROM accounting_periods a WHERE a.period_id = p.id AND a.status = 'HARD_CLOSED'
            AND (COALESCE(CARDINALITY(p_companies), 0) = 0 OR a.company_id = ANY (p_companies))) THEN 'LOCKED'
        WHEN EXISTS (SELECT 1 FROM accounting_periods a WHERE a.period_id = p.id AND a.status = 'SOFT_CLOSED'
            AND (COALESCE(CARDINALITY(p_companies), 0) = 0 OR a.company_id = ANY (p_companies))) THEN 'CLOSED'
        ELSE 'OPEN' END
    FROM periods p WHERE p.id = p_period
$$;

CREATE FUNCTION ledger_period_kept(p_period bigint) RETURNS boolean LANGUAGE sql STABLE AS $$
    -- Whether any company keeps the month. One that only stands in the ledger was put there by hand.
    SELECT EXISTS (SELECT 1 FROM accounting_periods a WHERE a.period_id = p_period)
$$;

ALTER TABLE accounting_periods DROP CONSTRAINT accounting_periods_period_id_key;

INSERT INTO accounting_periods (period_id, company_id, name, start_date, end_date, status, soft_closed_by, soft_closed_at, closed_by, closed_at, metadata, created_at)
SELECT a.period_id, c.id,
    a.name || CASE WHEN EXISTS (SELECT 1 FROM accounting_periods o WHERE o.company_id = c.id AND o.name = a.name) THEN ' #' || a.id ELSE '' END,
    a.start_date, a.end_date, a.status, a.soft_closed_by, a.soft_closed_at, a.closed_by, a.closed_at, a.metadata || jsonb_build_object('copied_from', a.id), a.created_at
FROM accounting_periods a CROSS JOIN companies c
WHERE (a.company_id IS NULL OR (a.status = 'HARD_CLOSED' AND a.company_id <> c.id))
ORDER BY a.start_date, c.id;

UPDATE period_close_runs r SET period_id = own.id
FROM accounting_periods shared JOIN accounting_periods own ON own.period_id = shared.period_id AND own.company_id IS NOT NULL
WHERE shared.company_id IS NULL AND r.period_id = shared.id AND own.company_id = r.company_id;
UPDATE tax_periods r SET accounting_period_id = own.id
FROM accounting_periods shared JOIN accounting_periods own ON own.period_id = shared.period_id AND own.company_id IS NOT NULL
WHERE shared.company_id IS NULL AND r.accounting_period_id = shared.id AND own.company_id = r.company_id;
UPDATE board_packs r SET period_id = own.id
FROM accounting_periods shared JOIN accounting_periods own ON own.period_id = shared.period_id AND own.company_id IS NOT NULL
WHERE shared.company_id IS NULL AND r.period_id = shared.id AND own.company_id = r.company_id;
UPDATE variance_rules r SET base_period_id = own.id
FROM accounting_periods shared JOIN accounting_periods own ON own.period_id = shared.period_id AND own.company_id IS NOT NULL
WHERE shared.company_id IS NULL AND r.base_period_id = shared.id AND own.company_id = r.company_id;
UPDATE variance_rules r SET compare_period_id = own.id
FROM accounting_periods shared JOIN accounting_periods own ON own.period_id = shared.period_id AND own.company_id IS NOT NULL
WHERE shared.company_id IS NULL AND r.compare_period_id = shared.id AND own.company_id = r.company_id;
UPDATE variance_snapshots r SET period_id = own.id
FROM variance_rules v, accounting_periods shared JOIN accounting_periods own ON own.period_id = shared.period_id AND own.company_id IS NOT NULL
WHERE shared.company_id IS NULL AND r.period_id = shared.id AND v.id = r.rule_id AND own.company_id = v.company_id;
-- Eliminations are between companies; any row of the month will do.
UPDATE elimination_runs r SET period_id = (SELECT MIN(own.id) FROM accounting_periods own WHERE own.period_id = shared.period_id AND own.company_id IS NOT NULL)
FROM accounting_periods shared
WHERE shared.company_id IS NULL AND r.period_id = shared.id AND EXISTS (SELECT 1 FROM companies);

DELETE FROM accounting_periods WHERE company_id IS NULL;

-- The state is in the closing rows now. A month that somebody closed in the ledger alone stays closed.
UPDATE periods p SET status = 'OPEN', updated_at = NOW()
WHERE (p.status = 'LOCKED' AND EXISTS (SELECT 1 FROM accounting_periods a WHERE a.period_id = p.id AND a.status = 'HARD_CLOSED'))
   OR (p.status = 'CLOSED' AND EXISTS (SELECT 1 FROM accounting_periods a WHERE a.period_id = p.id AND a.status <> 'OPEN'));

ALTER TABLE accounting_periods ALTER COLUMN company_id SET NOT NULL;
ALTER TABLE accounting_periods ADD CONSTRAINT uq_accounting_periods_book UNIQUE (period_id, company_id);
