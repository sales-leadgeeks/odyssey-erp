-- Scorecards of suppliers are made for a month, from orders, receipts, returns and requests for quotation. Each keeps
-- the documents that it was made from. What there is nothing to say about has no score, not even zero, and the parts of
-- the total are what the company weighs them.
--
-- Existing scorecards were made by programs, for periods of their own and without looking at anything: every score of
-- theirs is a zero that was never measured. They stay in the table as they are, have no month, and no page shows them.
--
-- Locks: supplier_scorecards and procurement_settings, both small. After 5 seconds of waiting the migration gives up and
-- has changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE supplier_scorecards
    ADD COLUMN month DATE CHECK (month = DATE_TRUNC('month', month)::date),
    ADD COLUMN facts JSONB NOT NULL DEFAULT '[]',        -- the documents: kind, number, day, how good, and why
    ADD COLUMN orders INTEGER NOT NULL DEFAULT 0,        -- how many different ones these belong to
    ADD COLUMN judged_by BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    ADD COLUMN judged_at TIMESTAMPTZ,
    ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    ALTER COLUMN delivery_otif_score DROP NOT NULL,
    ALTER COLUMN quality_score DROP NOT NULL,
    ALTER COLUMN price_adherence_score DROP NOT NULL,
    ALTER COLUMN rfq_responsiveness_score DROP NOT NULL,
    ALTER COLUMN reviewer_assessment_score DROP NOT NULL,
    ALTER COLUMN overall_score DROP NOT NULL,
    ALTER COLUMN created_by DROP NOT NULL,               -- nobody: the program did
    ADD CONSTRAINT supplier_scorecards_one_a_month UNIQUE (company_id, supplier_id, month);

ALTER TABLE procurement_settings
    ADD COLUMN weight_delivery INTEGER NOT NULL DEFAULT 35 CHECK (weight_delivery BETWEEN 0 AND 100),
    ADD COLUMN weight_quality INTEGER NOT NULL DEFAULT 25 CHECK (weight_quality BETWEEN 0 AND 100),
    ADD COLUMN weight_price INTEGER NOT NULL DEFAULT 20 CHECK (weight_price BETWEEN 0 AND 100),
    ADD COLUMN weight_answers INTEGER NOT NULL DEFAULT 10 CHECK (weight_answers BETWEEN 0 AND 100),
    ADD COLUMN weight_judgement INTEGER NOT NULL DEFAULT 10 CHECK (weight_judgement BETWEEN 0 AND 100),
    ADD CONSTRAINT procurement_settings_weights CHECK (weight_delivery + weight_quality + weight_price + weight_answers + weight_judgement = 100);

RESET lock_timeout;
