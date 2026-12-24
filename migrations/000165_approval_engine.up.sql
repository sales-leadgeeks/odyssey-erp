-- Whoever asked for an approval could also give it, and a decision that could not
-- be applied to its document was lost.
--
-- Read-only checks.
-- Steps whose named approver is no longer active:
--   SELECT p.id, p.name, s.name, u.email FROM approval_policies p JOIN approval_policy_steps s ON s.policy_id = p.id JOIN users u ON u.id = s.approver_user_id WHERE p.is_active AND NOT u.is_active;
-- Requests that nobody but their requester can decide. They stay until the policy
-- lets the requester approve, or somebody else decides:
--   SELECT r.id, r.module, r.document_id, r.requester_id FROM approval_requests r WHERE r.status = 'PENDING'
--     AND NOT EXISTS (SELECT 1 FROM approval_assignments a WHERE a.request_id = r.id AND a.step_order = r.current_step AND a.status = 'PENDING' AND a.approver_id <> r.requester_id);
-- Purchase orders whose decision was taken and not applied. The person who decided
-- finds them in the list of approvals after this migration, with awards and payroll
-- runs in the same state:
--   SELECT o.id, o.number, r.status FROM pos o JOIN approval_requests r ON r.module = 'PO' AND r.document_id = o.id
--     WHERE o.status = 'APPROVAL' AND r.status IN ('APPROVED', 'REJECTED') AND r.id = (SELECT MAX(id) FROM approval_requests WHERE module = 'PO' AND document_id = o.id);
--
-- Locks: brief on the approval tables; the update touches decided requests once.
ALTER TABLE approval_policies ADD COLUMN allow_requester BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE approval_requests ADD COLUMN applied_at TIMESTAMPTZ;

UPDATE approval_requests r SET applied_at = COALESCE(r.completed_at, r.updated_at)
WHERE r.status IN ('APPROVED', 'REJECTED')
  AND NOT (r.id = (SELECT MAX(l.id) FROM approval_requests l WHERE l.module = r.module AND l.document_id = r.document_id)
           AND (r.module = 'PO' AND EXISTS (SELECT 1 FROM pos o WHERE o.id = r.document_id AND o.status = 'APPROVAL')
                OR r.module = 'RFQ_AWARD' AND EXISTS (SELECT 1 FROM rfq_awards w WHERE w.id = r.document_id AND (w.status = 'APPROVAL'
                       OR w.status = 'APPROVED' AND EXISTS (SELECT 1 FROM rfq_award_lines i WHERE i.award_id = w.id AND i.po_line_id IS NULL)))
                OR r.module = 'PAYROLL' AND EXISTS (SELECT 1 FROM payroll_runs y WHERE y.id = r.document_id AND y.status = 'APPROVAL')));

CREATE INDEX idx_approval_requests_unapplied ON approval_requests (id) WHERE applied_at IS NULL AND status IN ('APPROVED', 'REJECTED');
