-- A receipt of an order in a foreign currency was booked into stock and the
-- ledger with the amounts of the order, as if they were in the currency of the
-- company. It is converted now, and remembers the rate.
--
-- Read-only, receipts that were booked without conversion. Their stock value
-- and journal need a manual correction; an invoice for one of them is booked to
-- stock in full, as before:
--   SELECT g.id, g.number, o.currency, c.base_currency, SUM(l.qty * l.unit_cost) AS booked
--   FROM grns g JOIN pos o ON o.id = g.po_id JOIN grn_lines l ON l.grn_id = g.id
--   JOIN companies c ON c.id = COALESCE(g.company_id, o.company_id)
--   WHERE g.status = 'POSTED' AND UPPER(o.currency) <> UPPER(c.base_currency) AND g.fx_rate IS NULL
--   GROUP BY g.id, g.number, o.currency, c.base_currency;
--
-- Locks: grns for an instant.
ALTER TABLE grns
    ADD COLUMN fx_rate NUMERIC(20, 10) CHECK (fx_rate > 0 AND fx_rate <> 'NaN'),
    ADD COLUMN fx_rate_date DATE,
    ADD COLUMN fx_rate_source TEXT;
