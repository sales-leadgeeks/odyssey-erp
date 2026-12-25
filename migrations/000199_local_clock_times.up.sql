-- Clock times of attendance and the last day of a delegation were typed as Jakarta time and stored as if
-- they were UTC, seven hours late. New ones are stored right, so the old ones are corrected.
--
-- Times from a file are not touched: a file may name its time zone, and what it said is not kept. Without
-- a time zone they are seven hours late too. Look at each import, and correct those that are. Days of an
-- import that somebody has corrected on the page are MANUAL and right already:
--   SELECT i.id, i.filename, i.created_at, a.source, MIN(a.check_in AT TIME ZONE 'Asia/Jakarta') AS first_in
--     FROM hr_attendance a LEFT JOIN hr_attendance_imports i ON i.id = a.import_id WHERE a.source <> 'MANUAL' GROUP BY i.id, a.source ORDER BY i.id;
--   UPDATE hr_attendance SET check_in = check_in - INTERVAL '7 hours', check_out = check_out - INTERVAL '7 hours'
--    WHERE import_id = <the import> AND source = 'CSV';
UPDATE hr_attendance SET check_in = check_in - INTERVAL '7 hours', check_out = check_out - INTERVAL '7 hours'
 WHERE source = 'MANUAL' AND (check_in IS NOT NULL OR check_out IS NOT NULL);

-- Those that were made after 17:00 UTC of their last day stay as they are; they have ended.
UPDATE approval_delegations SET ends_at = ends_at - INTERVAL '7 hours'
 WHERE (ends_at AT TIME ZONE 'UTC')::time >= TIME '23:59:59' AND ends_at - INTERVAL '7 hours' > starts_at;
