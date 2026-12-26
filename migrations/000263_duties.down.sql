SET lock_timeout='5s';
ALTER TABLE rbac_access_reviews DROP COLUMN combined, DROP COLUMN held;
DROP TABLE duty_exceptions;
