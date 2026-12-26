-- What an order has left on the account of goods received and not invoiced when nothing more is to come: the price on the
-- invoice was another, or the invoice never came. Somebody clears it, with a journal, and can take that back.
CREATE TABLE grir_clearings (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    company_id BIGINT NOT NULL REFERENCES companies(id) ON DELETE RESTRICT,
    po_id BIGINT REFERENCES pos(id) ON DELETE RESTRICT,
    grn_id BIGINT NOT NULL REFERENCES grns(id) ON DELETE RESTRICT, -- of a receipt without an order, or the first of the order
    amount NUMERIC(20, 2) NOT NULL CHECK (amount <> 0 AND amount <> 'NaN'), -- above zero, more was received than invoiced
    cleared_on DATE NOT NULL,
    reason TEXT NOT NULL CHECK (btrim(reason) <> ''),
    cleared_by BIGINT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    cleared_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    undone_by BIGINT REFERENCES users(id) ON DELETE RESTRICT,
    undone_at TIMESTAMPTZ,
    undone_reason TEXT NOT NULL DEFAULT '',
    CHECK ((undone_by IS NULL) = (undone_at IS NULL))
);
CREATE INDEX idx_grir_clearings_company ON grir_clearings (company_id, id DESC);
CREATE INDEX idx_grir_clearings_order ON grir_clearings (po_id);
CREATE INDEX idx_grir_clearings_receipt ON grir_clearings (grn_id);
