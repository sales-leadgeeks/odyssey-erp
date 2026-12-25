-- What a customer or supplier looks at, and the conversations of a company.
CREATE INDEX idx_portal_chat_messages_thread ON portal_chat_messages (company_id, context, id DESC);
CREATE INDEX idx_portal_rfq_negotiations_offer ON portal_rfq_negotiations (rfq_id, supplier_id, id DESC);
CREATE INDEX idx_pos_supplier ON pos (supplier_id, id DESC);
CREATE INDEX idx_grns_supplier ON grns (supplier_id, id DESC);
CREATE INDEX idx_ap_invoices_supplier ON ap_invoices (supplier_id, id DESC);
