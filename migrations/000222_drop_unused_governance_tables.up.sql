-- Ten tables of migration 000081 that no release has read or written: compliance uses mrp_controlled_record_policies,
-- mrp_electronic_signatures and mrp_audit_events, quality uses the tables qms_*, ncrs and capas.
--
-- If somebody has filled one by hand, this migration stops before it changes anything. Save what is in it and empty it.
DO $$
DECLARE
    name TEXT;
    filled BOOLEAN;
BEGIN
    FOREACH name IN ARRAY ARRAY['policy_versions', 'compliance_decisions', 'signature_challenges', 'evidence_records', 'audit_events', 'quality_inspections', 'quality_holds', 'quality_ncrs', 'quality_capas', 'subcontract_receipts'] LOOP
        EXECUTE format('SELECT EXISTS (SELECT 1 FROM %I)', name) INTO filled;
        IF filled THEN
            RAISE EXCEPTION 'table % has rows, although no release uses it: save them and empty it first', name;
        END IF;
    END LOOP;
END $$;
DROP TABLE evidence_records, audit_events, signature_challenges, compliance_decisions, policy_versions, quality_holds, quality_inspections, quality_ncrs, quality_capas, subcontract_receipts;
