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
-- * Companies could keep months with different dates, and still can if they do already. A company that
--   keeps none for a day posts into the month of another. Months that overlap:
--     SELECT p.id, p.code, p.start_date, p.end_date, o.id, o.code, o.start_date, o.end_date FROM periods p
--       JOIN periods o ON o.id > p.id AND o.start_date <= p.end_date AND o.end_date >= p.start_date;
--
-- Migrate while the release before is stopped: it closes a month for everybody.
CREATE FUNCTION ledger_period_status(p_period bigint, p_companies bigint[]) RETURNS text LANGUAGE sql STABLE AS $$
    -- OPEN, CLOSED (provisionally) or LOCKED for the companies together; for all without a company. The
    -- strictest wins, be it in the ledger or in a closing row. A month with other dates than a company
    -- keeps is as closed for it as its own months on those days.
    SELECT CASE
        WHEN p.status = 'LOCKED' OR 'HARD_CLOSED' = ANY (r.states) THEN 'LOCKED'
        WHEN p.status = 'CLOSED' OR 'SOFT_CLOSED' = ANY (r.states) THEN 'CLOSED'
        ELSE p.status::text END
    FROM periods p CROSS JOIN LATERAL (
        SELECT ARRAY(
            SELECT a.status::text FROM accounting_periods a WHERE a.period_id = p.id
                AND (COALESCE(CARDINALITY(p_companies), 0) = 0 OR a.company_id = ANY (p_companies))
            UNION
            SELECT a.status::text FROM accounting_periods a WHERE a.company_id = ANY (p_companies)
                AND a.start_date <= p.end_date AND a.end_date >= p.start_date
                AND NOT EXISTS (SELECT 1 FROM accounting_periods own WHERE own.period_id = p.id AND own.company_id = a.company_id)) AS states) r
    WHERE p.id = p_period
$$;

CREATE FUNCTION ledger_period_of(p_company bigint, p_day date) RETURNS bigint LANGUAGE sql STABLE AS $$
    -- The month of a day for a company: the one that it keeps, before one that it only has from this
    -- migration (see below), or else that of the others. Of those, one whose dates do not
    -- run into a month of the company, where they would be as closed as that is.
    SELECT p.id FROM periods p LEFT JOIN accounting_periods a ON a.period_id = p.id AND a.company_id = p_company
    WHERE p_day BETWEEN p.start_date AND p.end_date
    ORDER BY a.id IS NULL, COALESCE(a.metadata ?| ARRAY['copied_from', 'shared_from', 'run_of'], FALSE),
        a.id IS NULL AND EXISTS (SELECT 1 FROM accounting_periods m WHERE m.company_id = p_company AND m.start_date <= p.end_date AND m.end_date >= p.start_date),
        p.start_date, p.id LIMIT 1
$$;

CREATE FUNCTION ledger_period_kept(p_period bigint) RETURNS boolean LANGUAGE sql STABLE AS $$
    -- Whether any company keeps the month. One that only stands in the ledger was put there by hand.
    SELECT EXISTS (SELECT 1 FROM accounting_periods a WHERE a.period_id = p_period)
$$;

ALTER TABLE accounting_periods DROP CONSTRAINT accounting_periods_period_id_key;

-- Rows that a company did not make itself carry where they come from: copied_from another company that has
-- closed the month, shared_from a row without a company, or run_of a close run.
INSERT INTO accounting_periods (period_id, company_id, name, start_date, end_date, status, soft_closed_by, soft_closed_at, closed_by, closed_at, metadata, created_at)
SELECT a.period_id, c.id,
    a.name || CASE WHEN EXISTS (SELECT 1 FROM accounting_periods o WHERE o.id <> a.id AND o.name = a.name
        AND (o.company_id IS NULL OR o.company_id = c.id OR o.status = 'HARD_CLOSED')) THEN ' #' || a.id ELSE '' END,
    a.start_date, a.end_date, a.status, a.soft_closed_by, a.soft_closed_at, a.closed_by, a.closed_at, a.metadata || jsonb_build_object(CASE WHEN a.company_id IS NULL THEN 'shared_from' ELSE 'copied_from' END, a.id), a.created_at
FROM accounting_periods a CROSS JOIN companies c
WHERE (a.company_id IS NULL OR (a.status = 'HARD_CLOSED' AND a.company_id <> c.id))
ORDER BY a.start_date, c.id;

-- A run also moves off the row of another company, which it decides nothing about any more.
INSERT INTO accounting_periods (period_id, company_id, name, start_date, end_date, metadata)
SELECT DISTINCT ON (a.period_id, r.company_id) a.period_id, r.company_id,
    a.name || CASE WHEN EXISTS (SELECT 1 FROM accounting_periods o WHERE o.name = a.name AND o.period_id <> a.period_id) THEN ' #' || a.id ELSE '' END,
    a.start_date, a.end_date, jsonb_build_object('run_of', a.id)
FROM period_close_runs r JOIN accounting_periods a ON a.id = r.period_id
WHERE a.company_id <> r.company_id AND NOT EXISTS (SELECT 1 FROM accounting_periods own WHERE own.period_id = a.period_id AND own.company_id = r.company_id)
ORDER BY a.period_id, r.company_id, a.id;
UPDATE period_close_runs r SET period_id = own.id
FROM accounting_periods other JOIN accounting_periods own ON own.period_id = other.period_id
WHERE r.period_id = other.id AND own.company_id = r.company_id AND own.id <> other.id;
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
