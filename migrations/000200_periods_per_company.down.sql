-- The release before knows one closing row for a month. The strictest one stays, and with it the month is
-- closed for everybody. Rows that had no company before keep the one they got.
DO $$
DECLARE months text;
BEGIN
    SELECT STRING_AGG(DISTINCT p.code, ', ') INTO months FROM periods p
    WHERE (SELECT COUNT(*) FROM period_close_runs r JOIN accounting_periods a ON a.id = r.period_id
        WHERE a.period_id = p.id AND r.status IN ('DRAFT', 'IN_PROGRESS')) > 1;
    IF months IS NOT NULL THEN
        RAISE EXCEPTION 'Several companies are closing % at the moment; finish or cancel all but one of their close runs', months;
    END IF;
END $$;

ALTER TABLE accounting_periods DROP CONSTRAINT uq_accounting_periods_book;
ALTER TABLE accounting_periods ALTER COLUMN company_id DROP NOT NULL;

UPDATE periods p SET status = x.status, updated_at = NOW()
FROM (SELECT period_id, CASE WHEN BOOL_OR(status = 'HARD_CLOSED') THEN 'LOCKED' ELSE 'CLOSED' END::period_status AS status
    FROM accounting_periods WHERE status <> 'OPEN' GROUP BY period_id) x
WHERE x.period_id = p.id AND p.status = 'OPEN';

CREATE TEMPORARY TABLE kept_periods ON COMMIT DROP AS
SELECT a.id, FIRST_VALUE(a.id) OVER (PARTITION BY a.period_id ORDER BY a.status DESC, a.id) AS keep FROM accounting_periods a;
UPDATE period_close_runs r SET period_id = k.keep FROM kept_periods k WHERE k.id = r.period_id AND k.keep <> k.id;
UPDATE tax_periods r SET accounting_period_id = k.keep FROM kept_periods k WHERE k.id = r.accounting_period_id AND k.keep <> k.id;
UPDATE board_packs r SET period_id = k.keep FROM kept_periods k WHERE k.id = r.period_id AND k.keep <> k.id;
UPDATE variance_rules r SET base_period_id = k.keep FROM kept_periods k WHERE k.id = r.base_period_id AND k.keep <> k.id;
UPDATE variance_rules r SET compare_period_id = k.keep FROM kept_periods k WHERE k.id = r.compare_period_id AND k.keep <> k.id;
UPDATE variance_snapshots r SET period_id = k.keep FROM kept_periods k WHERE k.id = r.period_id AND k.keep <> k.id;
UPDATE elimination_runs r SET period_id = k.keep FROM kept_periods k WHERE k.id = r.period_id AND k.keep <> k.id;
DELETE FROM accounting_periods a USING kept_periods k WHERE k.id = a.id AND k.keep <> k.id;
DROP TABLE kept_periods;

ALTER TABLE accounting_periods ADD CONSTRAINT accounting_periods_period_id_key UNIQUE (period_id);
DROP FUNCTION ledger_period_status(bigint, bigint[]);
DROP FUNCTION ledger_period_kept(bigint);
DROP FUNCTION ledger_period_of(bigint, date);
