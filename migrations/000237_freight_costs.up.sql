-- What freight costs reaches the goods and the ledger. A charge belongs to receipts or transfers and is divided over
-- them, or it is an expense. Posting it keeps the shares; the bill of the carrier names the charges that it is for.
--
-- Existing data: charges that an earlier release called invoiced or paid were never in the ledger. They are set aside
-- with that reason, and somebody can take them up again if their cost is not in the books in another way. To see them
-- before:
--   SELECT company_id, id, status, freight_total, currency FROM freight_charges WHERE status IN ('INVOICED', 'PAID') ORDER BY 1, 2;
--
-- Locks: the tables below while the statements run, and lines of supplier invoices are read once. After 5 seconds of
-- waiting the migration gives up and has changed nothing; run "migrate force" with the version before and then the
-- migration again.
SET lock_timeout = '5s';

ALTER TABLE products ADD COLUMN weight_kg NUMERIC(14,4) CHECK (weight_kg > 0);   -- of one unit, with its packing
SELECT keep_numbers_finite('products');

ALTER TABLE rate_cards ADD COLUMN minimum_charge NUMERIC(15,4) CHECK (minimum_charge >= 0);
SELECT keep_numbers_finite('rate_cards');

ALTER TABLE freight_charges
    ADD COLUMN number TEXT,                                  -- empty only for what an earlier release adds afterwards
    ADD COLUMN source TEXT NOT NULL DEFAULT 'RATE_CARD',     -- where the amount comes from
    ADD COLUMN purpose TEXT NOT NULL DEFAULT 'GOODS',        -- part of the cost of goods, or an expense
    ADD COLUMN basis TEXT NOT NULL DEFAULT 'VALUE',          -- by what it is divided
    ADD COLUMN po_id BIGINT,                                 -- all goods that arrive for this order
    ADD COLUMN trip_id BIGINT,
    ADD COLUMN tax_pct NUMERIC(5,2) NOT NULL DEFAULT 0 CHECK (tax_pct BETWEEN 0 AND 100),
    ADD COLUMN reason TEXT NOT NULL DEFAULT '',              -- why it was set aside
    ADD COLUMN postings INT NOT NULL DEFAULT 0,              -- how often it was posted, also when that was undone
    ADD COLUMN posted_on DATE,
    ADD COLUMN posted_by BIGINT REFERENCES users(id),
    ADD COLUMN base_amount NUMERIC(18,2),                    -- in the currency of the company, on the day of posting
    ADD COLUMN fx_rate NUMERIC(20,10),
    ADD COLUMN credit_account_id BIGINT REFERENCES accounts(id),   -- where it waits for the bill
    ADD COLUMN cost_account_id BIGINT REFERENCES accounts(id),     -- where what is not in stock went
    ADD COLUMN warehouse_id BIGINT REFERENCES warehouses(id);      -- in whose books an expense is
WITH numbered AS (SELECT id, 'FRC-' || TO_CHAR(created_at, 'YYMM') || '-' || LPAD((ROW_NUMBER() OVER (PARTITION BY company_id, TO_CHAR(created_at, 'YYMM') ORDER BY id))::text, 5, '0') AS number FROM freight_charges)
UPDATE freight_charges c SET number = n.number FROM numbered n WHERE n.id = c.id;
UPDATE freight_charges SET status = 'CANCELLED', reason = 'Ditandai ditagih oleh rilis sebelumnya; tidak pernah dibukukan / Marked as invoiced by an earlier release; it was never in the ledger' WHERE status IN ('INVOICED', 'PAID');
-- What brings goods to customers is an expense. A shipment for a purchase order or a transfer brings them to the company.
UPDATE freight_charges c SET purpose = 'EXPENSE' WHERE (c.load_id IS NOT NULL OR c.shipment_id IS NOT NULL)
    AND NOT EXISTS (SELECT 1 FROM shipments s WHERE s.id = c.shipment_id AND (s.po_id IS NOT NULL OR s.transfer_order_id IS NOT NULL));
ALTER TABLE freight_charges
    ADD CONSTRAINT uq_freight_charges_number UNIQUE (company_id, number),
    ADD CONSTRAINT uq_freight_charges_company_id UNIQUE (company_id, id),
    ADD CONSTRAINT freight_charges_po_fkey FOREIGN KEY (company_id, po_id) REFERENCES pos(company_id, id),
    ADD CONSTRAINT freight_charges_trip_fkey FOREIGN KEY (company_id, trip_id) REFERENCES trips(company_id, id),
    ADD CONSTRAINT freight_charges_source_check CHECK (source IN ('BILL', 'RATE_CARD', 'TRIP')),
    ADD CONSTRAINT freight_charges_purpose_check CHECK (purpose IN ('GOODS', 'EXPENSE')),
    ADD CONSTRAINT freight_charges_basis_check CHECK (basis IN ('WEIGHT', 'QUANTITY', 'VALUE')),
    ADD CONSTRAINT freight_charges_status_check CHECK (status IN ('CALCULATED', 'POSTED', 'CANCELLED')),
    ADD CONSTRAINT freight_charges_posted_check CHECK (status <> 'POSTED' OR (base_amount > 0 AND posted_on IS NOT NULL AND credit_account_id IS NOT NULL AND cost_account_id IS NOT NULL));
CREATE INDEX idx_freight_charges_po ON freight_charges(po_id);
CREATE INDEX idx_freight_charges_trip ON freight_charges(trip_id);
SELECT keep_numbers_finite('freight_charges');

-- What a charge is for, when that is not all goods of an order, or of the order of its shipment.
CREATE TABLE freight_charge_goods (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    charge_id BIGINT NOT NULL,
    grn_id BIGINT REFERENCES grns(id),
    transfer_order_id BIGINT,
    FOREIGN KEY (company_id, charge_id) REFERENCES freight_charges(company_id, id),
    FOREIGN KEY (company_id, transfer_order_id) REFERENCES transfer_orders(company_id, id),
    CONSTRAINT freight_charge_goods_one CHECK (num_nonnulls(grn_id, transfer_order_id) = 1),
    UNIQUE NULLS NOT DISTINCT (charge_id, grn_id, transfer_order_id)
);
CREATE INDEX idx_freight_charge_goods_grn ON freight_charge_goods(grn_id);
CREATE INDEX idx_freight_charge_goods_transfer ON freight_charge_goods(transfer_order_id);

-- The shares of a charge that is posted. They are gone when the posting is undone; its journals stay.
CREATE TABLE freight_allocations (
    id BIGSERIAL PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id),
    charge_id BIGINT NOT NULL,
    grn_line_id BIGINT REFERENCES grn_lines(id),
    transfer_line_id BIGINT REFERENCES transfer_order_lines(id),
    warehouse_id BIGINT NOT NULL REFERENCES warehouses(id),
    product_id BIGINT NOT NULL REFERENCES products(id),
    quantity NUMERIC(14,4) NOT NULL CHECK (quantity > 0),    -- that arrived
    amount NUMERIC(18,2) NOT NULL CHECK (amount >= 0),       -- its share
    still_there NUMERIC(14,4) NOT NULL CHECK (still_there BETWEEN 0 AND quantity),   -- of the quantity, on that day
    in_stock NUMERIC(18,2) NOT NULL,                         -- of the share: what the stock is worth more since
    stock_qty NUMERIC(14,4) NOT NULL,                        -- the whole stock of the product there, and by how much
    cost_added NUMERIC(14,4) NOT NULL,                       -- its average cost has risen
    stock_account_id BIGINT NOT NULL REFERENCES accounts(id),
    FOREIGN KEY (company_id, charge_id) REFERENCES freight_charges(company_id, id),
    CONSTRAINT freight_allocations_one CHECK (num_nonnulls(grn_line_id, transfer_line_id) = 1),
    UNIQUE NULLS NOT DISTINCT (charge_id, grn_line_id, transfer_line_id)
);
CREATE INDEX idx_freight_allocations_grn_line ON freight_allocations(grn_line_id);
CREATE INDEX idx_freight_allocations_transfer_line ON freight_allocations(transfer_line_id);
SELECT keep_numbers_finite('freight_allocations');

-- A line of a supplier invoice is for a product, or for a freight charge.
ALTER TABLE ap_invoice_lines
    ADD COLUMN freight_charge_id BIGINT REFERENCES freight_charges(id),
    ALTER COLUMN product_id DROP NOT NULL,
    ADD CONSTRAINT ap_invoice_lines_for_something CHECK (product_id IS NOT NULL OR freight_charge_id IS NOT NULL);
CREATE INDEX idx_ap_invoice_lines_freight ON ap_invoice_lines(freight_charge_id) WHERE freight_charge_id IS NOT NULL;

ALTER TABLE trip_costs ADD COLUMN freight_charge_id BIGINT,
    ADD CONSTRAINT trip_costs_freight_fkey FOREIGN KEY (company_id, freight_charge_id) REFERENCES freight_charges(company_id, id);

RESET lock_timeout;
