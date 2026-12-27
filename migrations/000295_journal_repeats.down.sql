-- The entries stay. The repetitions would be lost, with their lines and the reasons for months that were skipped, so this
-- stops while there are any. Whoever wants to go back without them deletes them first.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM journal_repeats) THEN
        RAISE EXCEPTION 'journal_repeats still has journals that repeat. Going back removes them; delete them first if that is meant';
    END IF;
END $$;
DROP VIEW v_journal_repeats_due;
DROP TABLE journal_repeat_months, journal_repeat_lines, journal_repeats;
