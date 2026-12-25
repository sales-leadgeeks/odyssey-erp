-- The release before stores and shows these times as if they were UTC.
UPDATE hr_attendance SET check_in = check_in + INTERVAL '7 hours', check_out = check_out + INTERVAL '7 hours'
 WHERE source = 'MANUAL' AND (check_in IS NOT NULL OR check_out IS NOT NULL);

UPDATE approval_delegations SET ends_at = ends_at + INTERVAL '7 hours'
 WHERE (ends_at AT TIME ZONE 'Asia/Jakarta')::time >= TIME '23:59:59';
