-- The older release knows awards of orders only. Awards of contracts are removed; the contracts stay, and their requests
-- stay awarded. Reasons, addresses and who entered the answers after the first are lost.
SET lock_timeout = '5s';
ALTER TABLE supplier_contracts DROP COLUMN rfq_award_id;
DELETE FROM rfq_awards WHERE kind = 'CONTRACT';
ALTER TABLE rfq_awards DROP CONSTRAINT rfq_awards_goods_go_somewhere, DROP COLUMN kind, ALTER COLUMN expected_warehouse_id SET NOT NULL;
ALTER TABLE rfq_suppliers DROP COLUMN sent_to, DROP COLUMN answered_on, DROP COLUMN answer_note, DROP COLUMN entered_by;
ALTER TABLE rfqs DROP COLUMN state_note;
RESET lock_timeout;
