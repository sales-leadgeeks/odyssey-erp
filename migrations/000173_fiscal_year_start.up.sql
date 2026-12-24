-- The month in which the fiscal year of a company starts. Reports show the result of the
-- year so far and that of earlier years apart. January is what they assumed until now.
--
-- Locks: ACCESS EXCLUSIVE on companies, for a moment; a constant default rewrites nothing.
-- Apply it before the programs that read the column.
ALTER TABLE companies ADD COLUMN fiscal_year_start_month SMALLINT NOT NULL DEFAULT 1
    CONSTRAINT companies_fiscal_year_start_month_check CHECK (fiscal_year_start_month BETWEEN 1 AND 12);
