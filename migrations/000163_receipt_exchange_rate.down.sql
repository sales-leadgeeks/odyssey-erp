-- The rates of the receipts are lost; their journals keep the converted amounts.
ALTER TABLE grns DROP COLUMN fx_rate, DROP COLUMN fx_rate_date, DROP COLUMN fx_rate_source;
