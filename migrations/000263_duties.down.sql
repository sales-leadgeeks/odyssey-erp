SET lock_timeout='5s';
-- The reasons that people gave, and what reviews were about, are lost by this. Export the reviews first.
ALTER TABLE rbac_access_reviews DROP COLUMN record;
DROP TABLE duty_exceptions;
