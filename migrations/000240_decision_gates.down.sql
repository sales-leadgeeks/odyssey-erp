-- Decisions are kept for as long as a policy says, and the earlier release does not know them. Their signatures and events
-- stay in any case, in mrp_electronic_signatures and mrp_audit_events.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM mrp_decisions) THEN
        RAISE EXCEPTION 'decisions about production were asked for; save mrp_decisions, mrp_decision_votes and mrp_decision_evidence first, and TRUNCATE them';
    END IF;
END $$;
DROP TABLE mrp_decision_evidence;
DROP TABLE mrp_decision_votes;
DROP FUNCTION mrp_decision_expired(mrp_decisions) CASCADE;
DROP TABLE mrp_decisions;
DROP TABLE mrp_decision_policies;
DROP FUNCTION keep_mrp_decision();
DROP FUNCTION keep_mrp_decision_part();
ALTER TABLE mrp_work_orders DROP CONSTRAINT mrp_work_orders_id_company_key;
ALTER TABLE mrp_boms DROP CONSTRAINT mrp_boms_id_company_key;
DELETE FROM role_permissions WHERE permission_id IN (SELECT id FROM permissions WHERE name = 'mrp.policy.manage' AND description = 'Say which steps of production need a decision, and whose');
DELETE FROM permissions WHERE name = 'mrp.policy.manage' AND description = 'Say which steps of production need a decision, and whose';
