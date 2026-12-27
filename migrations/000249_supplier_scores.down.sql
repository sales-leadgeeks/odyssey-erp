-- Goes back to scorecards by period. Drafts that the program made are gone: it makes them again after the next upgrade.
-- Published ones stay, with zero where there was nothing to say, in the name of whoever published them; the documents
-- behind them, the months and the weights of the company are lost.
SET lock_timeout = '5s';
ALTER TABLE procurement_settings DROP CONSTRAINT procurement_settings_weights,
    DROP COLUMN weight_delivery, DROP COLUMN weight_quality, DROP COLUMN weight_price, DROP COLUMN weight_answers, DROP COLUMN weight_judgement;

DELETE FROM supplier_scorecards WHERE created_by IS NULL AND (status = 'DRAFT' OR published_by IS NULL);
UPDATE supplier_scorecards SET created_by = COALESCE(created_by, published_by), delivery_otif_score = COALESCE(delivery_otif_score, 0), quality_score = COALESCE(quality_score, 0), price_adherence_score = COALESCE(price_adherence_score, 0),
    rfq_responsiveness_score = COALESCE(rfq_responsiveness_score, 0), reviewer_assessment_score = COALESCE(reviewer_assessment_score, 0), overall_score = COALESCE(overall_score, 0);
ALTER TABLE supplier_scorecards
    DROP CONSTRAINT supplier_scorecards_one_a_month,
    DROP COLUMN month, DROP COLUMN facts, DROP COLUMN orders, DROP COLUMN judged_by, DROP COLUMN judged_at, DROP COLUMN updated_at,
    ALTER COLUMN delivery_otif_score SET NOT NULL,
    ALTER COLUMN quality_score SET NOT NULL,
    ALTER COLUMN price_adherence_score SET NOT NULL,
    ALTER COLUMN rfq_responsiveness_score SET NOT NULL,
    ALTER COLUMN reviewer_assessment_score SET NOT NULL,
    ALTER COLUMN overall_score SET NOT NULL,
    ALTER COLUMN created_by SET NOT NULL;
RESET lock_timeout;
