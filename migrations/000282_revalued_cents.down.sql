-- Lines that were stored since stay; only new ones are checked as before.
ALTER TABLE fx_revaluation_lines DROP CONSTRAINT fx_revaluation_lines_amount_check;
ALTER TABLE fx_revaluation_lines
    ADD CONSTRAINT fx_revaluation_lines_amount_check CHECK ((amount <> 0 OR kind = 'BANK') AND amount <> 'NaN') NOT VALID;
