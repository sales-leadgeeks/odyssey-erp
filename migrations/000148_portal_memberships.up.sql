-- One account can be a customer or supplier of several companies. The old key
-- allowed one membership per kind, so accepting a second company's invitation
-- replaced the first company's.
ALTER TABLE portal_users DROP CONSTRAINT portal_users_user_id_portal_type_key;
ALTER TABLE portal_users ADD CONSTRAINT uq_portal_users_membership UNIQUE (user_id, portal_type, company_id);

-- An invitation stops working after a few wrong passwords.
ALTER TABLE portal_invitations ADD COLUMN failed_attempts INTEGER NOT NULL DEFAULT 0 CHECK (failed_attempts >= 0);
