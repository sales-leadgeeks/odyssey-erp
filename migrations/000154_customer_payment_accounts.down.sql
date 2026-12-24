-- The earlier release does not read these two.
DELETE FROM account_mappings WHERE module = 'AR' AND key IN ('ar.payment.ar', 'ar.payment.cash');
