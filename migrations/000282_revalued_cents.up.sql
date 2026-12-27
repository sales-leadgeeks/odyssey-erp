-- A month can have an invoice in foreign money of which nothing is open while the ledger still carries a cent of it: two payments
-- of the month add up to it, the first is reversed later, and the second was written down after that, so that none of them took
-- what rounding had left. The revaluation takes the cent off and gives it back the next day; it could not store that line.
--
-- Nothing is changed in existing data. Locks: fx_revaluation_lines for the moment that it takes to check its rows.
ALTER TABLE fx_revaluation_lines DROP CONSTRAINT fx_revaluation_lines_amount_check;
ALTER TABLE fx_revaluation_lines
    ADD CONSTRAINT fx_revaluation_lines_amount_check CHECK ((amount <> 0 OR carried <> 0 OR kind = 'BANK') AND amount <> 'NaN');
