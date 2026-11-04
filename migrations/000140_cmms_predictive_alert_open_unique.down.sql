-- 000140 down: drop the open-alert unique index.
--
-- Duplicate open alerts that the up migration resolved stay resolved: their
-- resolved_at is indistinguishable from an alert resolved by a user, so it
-- cannot be reverted safely.
DROP INDEX IF EXISTS uq_cmms_predictive_alert_open;
