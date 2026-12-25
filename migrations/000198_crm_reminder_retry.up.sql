-- A reminder that cannot be sent waits for its next try, so that it does not stand in front of the others.
ALTER TABLE crm_activities ADD COLUMN retry_at TIMESTAMPTZ;
