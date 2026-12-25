-- Not possible once documents were corrected: entries of the tax ledger cannot be removed.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM tax_document_corrections) THEN
        RAISE EXCEPTION 'tax documents were corrected to rupiah; the earlier release would report them wrongly again';
    END IF;
END $$;
CREATE OR REPLACE VIEW v_tax_document_status AS
SELECT d.*, CASE
    WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id=d.id AND e.event_type='CANCELLED') THEN 'CANCELLED'
    WHEN EXISTS (SELECT 1 FROM tax_document_events e WHERE e.tax_document_id=d.id AND e.event_type='REPLACED') THEN 'REPLACED'
    ELSE 'ISSUED' END AS status
FROM tax_documents d;
DROP TABLE tax_document_corrections;
