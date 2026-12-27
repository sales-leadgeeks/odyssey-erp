-- Journals that come again every month: rent, depreciation by hand, an accrual. The program says which are due, and somebody
-- looks at each before it is posted. Nothing is posted by itself.
-- Locks: companies, users, accounts, departments, cost_centers and journal_entries take no changes for the moment in which the
-- references to them are made. After 5 seconds of waiting the migration gives up and has changed nothing.
SET lock_timeout = '5s';

CREATE TABLE journal_repeats (
    id          BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id  BIGINT NOT NULL REFERENCES companies(id) ON DELETE CASCADE,
    name        TEXT NOT NULL CHECK (TRIM(name) <> '' AND LENGTH(name) <= 200),
    memo        TEXT NOT NULL DEFAULT '' CHECK (LENGTH(memo) <= 500),
    day         SMALLINT NOT NULL CHECK (day BETWEEN 1 AND 31),   -- in a shorter month its last one
    first_month DATE NOT NULL CHECK (EXTRACT(DAY FROM first_month) = 1),
    last_month  DATE CHECK (EXTRACT(DAY FROM last_month) = 1 AND last_month >= first_month),
    stopped_at  TIMESTAMPTZ,
    created_by  BIGINT NOT NULL REFERENCES users(id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (company_id, id)
);

CREATE TABLE journal_repeat_lines (
    id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id     BIGINT NOT NULL,
    repeat_id      BIGINT NOT NULL,
    account_id     BIGINT NOT NULL REFERENCES accounts(id),
    department_id  BIGINT REFERENCES departments(id),
    cost_center_id BIGINT REFERENCES cost_centers(id),
    debit          NUMERIC(14, 2) NOT NULL CHECK (debit >= 0),
    credit         NUMERIC(14, 2) NOT NULL CHECK (credit >= 0),
    CHECK ((debit > 0) <> (credit > 0)),
    FOREIGN KEY (company_id, repeat_id) REFERENCES journal_repeats(company_id, id) ON DELETE CASCADE
);
CREATE INDEX journal_repeat_lines_of ON journal_repeat_lines(repeat_id, id);
SELECT keep_numbers_finite('journal_repeat_lines');

-- What became of a month: its entry, or the reason why there is none.
CREATE TABLE journal_repeat_months (
    company_id BIGINT NOT NULL,
    repeat_id  BIGINT NOT NULL,
    month      DATE NOT NULL CHECK (EXTRACT(DAY FROM month) = 1),
    je_id      BIGINT UNIQUE REFERENCES journal_entries(id),
    skipped    TEXT CHECK (TRIM(skipped) <> '' AND LENGTH(skipped) <= 500),
    decided_by BIGINT NOT NULL REFERENCES users(id),
    decided_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (repeat_id, month),
    CHECK ((je_id IS NULL) <> (skipped IS NULL)),
    FOREIGN KEY (company_id, repeat_id) REFERENCES journal_repeats(company_id, id) ON DELETE CASCADE
);

-- The months that wait. One whose entry was voided waits again; one whose entry was reversed does not, as an accrual is
-- reversed on purpose.
CREATE VIEW v_journal_repeats_due AS
SELECT r.company_id, r.id AS repeat_id, r.name, m.month, m.day
FROM journal_repeats r
    CROSS JOIN LATERAL (
        SELECT g::date AS month, LEAST(g::date + r.day - 1, (g + INTERVAL '1 month - 1 day')::date) AS day
        FROM generate_series(r.first_month::timestamp, LEAST(COALESCE(r.last_month, CURRENT_DATE), CURRENT_DATE)::timestamp, INTERVAL '1 month') g
    ) m
WHERE r.stopped_at IS NULL AND m.day <= CURRENT_DATE
    AND NOT EXISTS (SELECT 1 FROM journal_repeat_months x LEFT JOIN journal_entries e ON e.id = x.je_id WHERE x.repeat_id = r.id AND x.month = m.month AND e.status IS DISTINCT FROM 'VOID');

RESET lock_timeout;
