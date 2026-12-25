DROP FUNCTION unused_money(DATE);
-- Revaluations of unused money stay: the check of before holds for new rows only.
ALTER TABLE fx_revaluations DROP CONSTRAINT fx_revaluations_document_type_check;
ALTER TABLE fx_revaluations ADD CONSTRAINT fx_revaluations_document_type_check CHECK (document_type IN ('AR_INVOICE', 'AP_INVOICE')) NOT VALID;
