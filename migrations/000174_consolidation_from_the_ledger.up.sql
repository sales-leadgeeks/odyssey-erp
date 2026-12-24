-- The consolidated statements read the ledger. This view had the movements of one period
-- without the names and currencies of the members, and was as old as its last refresh.
--
-- Nothing is lost: it only held what the ledger has. Apply it together with the new
-- programs: the consolidation pages of an old one that still runs answer with an error.
DROP MATERIALIZED VIEW mv_consol_balances;

-- The lines of a company, for statements over its whole ledger. Writes to journal_lines
-- wait while it is built.
CREATE INDEX idx_journal_lines_company ON journal_lines(dim_company_id);
