-- Requests for quotation on pages: who entered the answer of a supplier, who may therefore not award; why a request was
-- called off; and awards that make a contract, which goes to no warehouse, in place of orders.
--
-- Existing requests stay as they are. Whoever entered a bid through a program is known from the bid itself.
--
-- Locks: the tables rfq*, and supplier_contracts, all small. After 5 seconds of waiting the migration gives up and has
-- changed nothing; run "migrate force" with the version before and then the migration again.
SET lock_timeout = '5s';

ALTER TABLE rfqs ADD COLUMN state_note TEXT NOT NULL DEFAULT '';     -- why it was called off
ALTER TABLE rfq_suppliers
    ADD COLUMN sent_to TEXT NOT NULL DEFAULT '',                     -- the address that the request went to
    ADD COLUMN answered_on DATE,                                     -- the day of the answer, also of a no
    ADD COLUMN answer_note TEXT NOT NULL DEFAULT '',
    ADD COLUMN entered_by BIGINT[] NOT NULL DEFAULT '{}';            -- everybody who has written into the answer
ALTER TABLE rfq_awards
    ADD COLUMN kind TEXT NOT NULL DEFAULT 'ORDER' CHECK (kind IN ('ORDER', 'CONTRACT')),
    ALTER COLUMN expected_warehouse_id DROP NOT NULL,
    ADD CONSTRAINT rfq_awards_goods_go_somewhere CHECK (kind = 'CONTRACT' OR expected_warehouse_id IS NOT NULL);
ALTER TABLE supplier_contracts ADD COLUMN rfq_award_id BIGINT REFERENCES rfq_awards(id) ON DELETE SET NULL;
CREATE INDEX idx_supplier_contracts_rfq_award ON supplier_contracts (rfq_award_id) WHERE rfq_award_id IS NOT NULL;

RESET lock_timeout;
