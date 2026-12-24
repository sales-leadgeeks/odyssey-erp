-- The old key cannot hold two memberships of one kind. Refuse instead of
-- choosing which company loses its portal user.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM portal_users GROUP BY user_id, portal_type HAVING COUNT(*) > 1) THEN
        RAISE EXCEPTION 'portal_users holds accounts with memberships in several companies; remove the extra rows, run migrate force 148, then revert again';
    END IF;
END $$;
ALTER TABLE portal_invitations DROP COLUMN failed_attempts;
ALTER TABLE portal_users DROP CONSTRAINT uq_portal_users_membership;
ALTER TABLE portal_users ADD CONSTRAINT portal_users_user_id_portal_type_key UNIQUE (user_id, portal_type);
