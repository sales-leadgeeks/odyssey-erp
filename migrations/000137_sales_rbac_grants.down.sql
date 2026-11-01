-- 000137 down is a deliberate no-op.
--
-- The grants made by the up migration cannot be told apart from grants that
-- predate it: 000013 (lines 66-87) already gave the Sales Manager role every
-- sales.% permission, and the seeders grant sales.order.confirm and
-- sales.order.cancel to admin/manager. Deleting the four grants on down would
-- strip those pre-existing, intentional grants that this migration did not
-- create. Leaving the extra grants after a rollback is harmless: the older
-- route code does not check these permissions.
SELECT 1;
