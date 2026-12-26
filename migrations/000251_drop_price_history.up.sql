-- price_history was to repeat the prices of bids, awards, contracts and orders. No release has written into it or read
-- it: orders, contracts and answers to requests for quotation keep their prices themselves.
--
-- Demonstration data has rows that repeat the line of a contract; they go. If there is any other row, somebody put it
-- there by hand, and this migration stops before it changes anything. Save what is in the table and empty it.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM price_history h WHERE NOT (h.source_type = 'CONTRACT' AND EXISTS (SELECT 1 FROM contract_price_lines l WHERE l.contract_id = h.source_id AND l.product_id = h.product_id AND l.unit_price = h.unit_price))) THEN
        RAISE EXCEPTION 'table price_history has rows that repeat no contract, although no release uses it: save them and empty it first';
    END IF;
END $$;
DROP TABLE price_history;
