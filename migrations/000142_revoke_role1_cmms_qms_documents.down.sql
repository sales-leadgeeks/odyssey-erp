-- 000142 down is a deliberate no-op.
--
-- Role grants are environment data. Re-granting cmms.%, qms.% and
-- documents.% to a non-admin role 1 would restore the FIND-022 privilege
-- escalation, and the revoked rows cannot be told apart from grants an
-- operator removed by hand. Administrator roles receive these permissions
-- from the seeders (scripts/seed/staging, make seed), which re-grant them
-- on every run.
SELECT 1;
