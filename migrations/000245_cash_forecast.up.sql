-- The cash forecast got pages. Its tables knew neither their company nor their own rows: no foreign keys, no index on
-- the lines of a run. What is left of a company that is gone belongs to nobody and nobody can see it.
DELETE FROM forecast_adjustments a WHERE NOT EXISTS (SELECT 1 FROM forecast_scenarios s JOIN companies c ON c.id = s.company_id WHERE s.id = a.scenario_id AND s.company_id = a.company_id);
CREATE INDEX idx_forecast_source_lines_bucket ON forecast_source_lines (daily_bucket_id);
CREATE INDEX idx_forecast_source_lines_run ON forecast_source_lines (run_id, expected_date);
DELETE FROM forecast_runs r WHERE NOT EXISTS (SELECT 1 FROM forecast_scenarios s JOIN companies c ON c.id = s.company_id WHERE s.id = r.scenario_id AND s.company_id = r.company_id);
DELETE FROM forecast_scenarios s WHERE NOT EXISTS (SELECT 1 FROM companies c WHERE c.id = s.company_id);

-- Scenarios of one name in a company cannot be told apart in a list.
UPDATE forecast_scenarios s SET name = LEFT(s.name, 80) || ' ' || s.id
WHERE EXISTS (SELECT 1 FROM forecast_scenarios o WHERE o.company_id = s.company_id AND LOWER(o.name) = LOWER(s.name) AND o.id < s.id);
ALTER TABLE forecast_scenarios
    ALTER COLUMN policy_version SET DEFAULT '1',
    -- Somebody is told when the forecast falls below this, in the currency of the company. NULL: nobody.
    ADD COLUMN warn_below NUMERIC(19, 4),
    -- The run with which it fell below, until one that is above again; and when people were told.
    ADD COLUMN below_since_run BIGINT,
    ADD COLUMN warned_at TIMESTAMPTZ,
    ADD CONSTRAINT forecast_scenarios_company_fkey FOREIGN KEY (company_id) REFERENCES companies (id) ON DELETE CASCADE,
    ADD CONSTRAINT forecast_scenarios_company_key UNIQUE (company_id, id);
CREATE UNIQUE INDEX forecast_scenarios_name_company_key ON forecast_scenarios (company_id, LOWER(name));

ALTER TABLE forecast_runs
    ADD COLUMN as_of DATE,
    ADD COLUMN started_by BIGINT REFERENCES users (id) ON DELETE SET NULL,
    ADD COLUMN lowest NUMERIC(19, 4),
    ADD COLUMN lowest_on DATE,
    -- What the figures leave out or cannot know: [{"code":"..","count":1,"amounts":{"IDR":"1.00"},"names":[".."]}]
    ADD COLUMN remarks JSONB NOT NULL DEFAULT '[]',
    -- Its lines are only the sums of each day and kind: a later run of the scenario has gone well.
    ADD COLUMN summed BOOLEAN NOT NULL DEFAULT FALSE,
    DROP CONSTRAINT forecast_runs_scenario_id_fkey,
    ADD CONSTRAINT forecast_runs_scenario_fkey FOREIGN KEY (company_id, scenario_id) REFERENCES forecast_scenarios (company_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT forecast_runs_status_check CHECK (status IN ('PENDING', 'COMPLETED', 'INCOMPLETE', 'FAILED'));
UPDATE forecast_runs SET as_of = created_at::date;
ALTER TABLE forecast_runs ALTER COLUMN as_of SET NOT NULL, ALTER COLUMN as_of SET DEFAULT CURRENT_DATE;
CREATE INDEX idx_forecast_runs_scenario ON forecast_runs (company_id, scenario_id, id DESC);

-- What is only probable, of the money in and out of a day.
ALTER TABLE forecast_daily_buckets
    ADD COLUMN probable_inflow NUMERIC(19, 4) NOT NULL DEFAULT 0,
    ADD COLUMN probable_outflow NUMERIC(19, 4) NOT NULL DEFAULT 0;
UPDATE forecast_daily_buckets b SET probable_inflow = l.came, probable_outflow = l.went
FROM (SELECT daily_bucket_id, COALESCE(SUM(amount) FILTER (WHERE amount > 0), 0) AS came, COALESCE(SUM(amount) FILTER (WHERE amount < 0), 0) AS went
    FROM forecast_source_lines WHERE certainty = 'PROBABLE' GROUP BY 1) l WHERE l.daily_bucket_id = b.id;
CREATE UNIQUE INDEX uq_forecast_daily_buckets ON forecast_daily_buckets (run_id, currency, bucket_date);

-- The number or the name of what a line is about, the day on which it was due if that is over, and why it is unusual.
ALTER TABLE forecast_source_lines
    ADD COLUMN label TEXT NOT NULL DEFAULT '',
    ADD COLUMN due_on DATE,
    ADD COLUMN note TEXT NOT NULL DEFAULT '';

-- An adjustment of nothing changes no forecast.
DELETE FROM forecast_adjustments WHERE amount = 0;
ALTER TABLE forecast_adjustments
    ADD COLUMN certainty TEXT NOT NULL DEFAULT 'PROBABLE' CHECK (certainty IN ('COMMITTED', 'PROBABLE')),
    ADD COLUMN every TEXT CHECK (every IN ('WEEK', 'MONTH')),
    ADD COLUMN until DATE,
    DROP CONSTRAINT forecast_adjustments_scenario_id_fkey,
    ADD CONSTRAINT forecast_adjustments_scenario_fkey FOREIGN KEY (company_id, scenario_id) REFERENCES forecast_scenarios (company_id, id) ON DELETE CASCADE,
    ADD CONSTRAINT forecast_adjustments_amount_check CHECK (amount <> 0),
    ADD CONSTRAINT forecast_adjustments_until_check CHECK (until IS NULL OR every IS NOT NULL AND until >= expected_date);
CREATE INDEX idx_forecast_adjustments_scenario ON forecast_adjustments (scenario_id, expected_date);

SELECT keep_numbers_finite('forecast_scenarios'), keep_numbers_finite('forecast_runs'), keep_numbers_finite('forecast_daily_buckets');

-- What people say about a payment and a row of a statement when the program cannot tell: that they are the same money, or
-- that they are not. The row has no foreign key: an import can be undone, and people see that their link has ended.
CREATE TABLE forecast_payment_rows (
    company_id BIGINT NOT NULL REFERENCES companies (id) ON DELETE CASCADE,
    payment TEXT NOT NULL, -- 'payroll:', 'claims:' or 'supplier:' and the number of the payment
    bank_transaction_id UUID NOT NULL,
    is_payment BOOLEAN NOT NULL,
    -- What the row was at that time: it waited for somebody to book it, was dealt with, was booked as something else, or
    -- was no row of a statement but an entry of a person.
    was TEXT NOT NULL CHECK (was IN ('WAITING', 'STATED', 'ELSEWHERE', 'RECORDED')),
    label TEXT NOT NULL, -- of the payment
    currency TEXT NOT NULL, -- of the row, as its amount and day
    amount NUMERIC(15, 2) NOT NULL,
    day DATE NOT NULL,
    said_by BIGINT REFERENCES users (id) ON DELETE SET NULL,
    said_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (company_id, payment, bank_transaction_id)
);
SELECT keep_numbers_finite('forecast_payment_rows');

-- What a company assumes. The days on which taxes are due are rules of the state: these are an assumption until the
-- company has compared them with what holds for it. 31 is the last day of any month.
ALTER TABLE finance_automation_settings
    ADD COLUMN forecast_overdue_days SMALLINT NOT NULL DEFAULT 30 CHECK (forecast_overdue_days BETWEEN 0 AND 365),
    ADD COLUMN vat_due_day SMALLINT NOT NULL DEFAULT 31 CHECK (vat_due_day BETWEEN 1 AND 31),
    ADD COLUMN withheld_tax_due_day SMALLINT NOT NULL DEFAULT 15 CHECK (withheld_tax_due_day BETWEEN 1 AND 31),
    ADD COLUMN contributions_due_day SMALLINT NOT NULL DEFAULT 10 CHECK (contributions_due_day BETWEEN 1 AND 31);

-- A company that has switched the forecast on has a scenario.
INSERT INTO forecast_scenarios (company_id, name)
SELECT f.company_id, 'Utama (Main)' FROM finance_automation_settings f
WHERE f.cash_forecast_enabled AND NOT EXISTS (SELECT 1 FROM forecast_scenarios s WHERE s.company_id = f.company_id);
