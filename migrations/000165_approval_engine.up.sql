-- Whoever asked for an approval could also give it, and a decision that could not
-- be applied to its document was lost.
--
-- Read-only checks.
-- People a policy names who are not asked any more, because they are not active, do
-- not work in the company of the policy, or cannot open approvals (on the profiles
-- that read permissions in the company, their role has to come from an assignment).
-- Holders of a role in RBAC_GLOBAL_ROLES work in every company; ignore them here:
--   SELECT p.id, p.name, s.name AS step, u.email FROM approval_policies p JOIN approval_policy_steps s ON s.policy_id = p.id JOIN users u ON u.id = s.approver_user_id
--     WHERE p.is_active AND (NOT u.is_active
--       OR p.company_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = p.company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
--       OR NOT EXISTS (SELECT 1 FROM user_roles ur JOIN role_permissions rp ON rp.role_id = ur.role_id JOIN permissions x ON x.id = rp.permission_id AND x.name = 'approvals.inbox' WHERE ur.user_id = u.id));
-- Roles that a policy names with fewer people in its company than it needs. These
-- roles receive approvals.inbox below, without which nobody is asked any more:
--   SELECT p.id, p.name, s.name AS step, s.required_approvals, COUNT(DISTINCT u.id) AS people FROM approval_policies p JOIN approval_policy_steps s ON s.policy_id = p.id AND s.approver_role_id IS NOT NULL
--     LEFT JOIN rbac_user_role_assignments a ON a.role_id = s.approver_role_id AND a.branch_id IS NULL AND (p.company_id IS NULL OR a.company_id = p.company_id) AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW())
--     LEFT JOIN users u ON u.id = a.user_id AND u.is_active WHERE p.is_active GROUP BY p.id, p.name, s.id, s.name, s.required_approvals HAVING COUNT(DISTINCT u.id) < s.required_approvals;
-- Managers of employees who do not work in the company of the employee, or cannot
-- open approvals, so that leave, overtime, expenses and profile changes cannot be
-- sent to them. Give them a role there that has approvals.inbox:
--   SELECT DISTINCT e.company_id, u.email FROM hr_employees e JOIN hr_employees m ON m.id = e.manager_id JOIN users u ON u.id = m.user_id
--     WHERE e.status = 'ACTIVE' AND (NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id = u.id AND a.company_id = e.company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
--       OR NOT EXISTS (SELECT 1 FROM user_roles ur JOIN role_permissions rp ON rp.role_id = ur.role_id JOIN permissions x ON x.id = rp.permission_id AND x.name = 'approvals.inbox' WHERE ur.user_id = u.id));
-- Requests that nobody but their requester can decide. They stay until the policy
-- lets the requester approve, which its page can switch, or somebody else works in
-- the company and holds the role:
--   SELECT r.id, r.module, r.document_id, r.requester_id FROM approval_requests r WHERE r.status = 'PENDING'
--     AND NOT EXISTS (SELECT 1 FROM approval_assignments a WHERE a.request_id = r.id AND a.step_order = r.current_step AND a.status = 'PENDING' AND a.approver_id <> r.requester_id);
-- Purchase orders whose decision was taken and not applied. The person who decided
-- finds them in the list of approvals after this migration, with awards and payroll
-- runs in the same state:
--   SELECT o.id, o.number, r.status FROM pos o JOIN approval_requests r ON r.module = 'PO' AND r.document_id = o.id
--     WHERE o.status = 'APPROVAL' AND r.status IN ('APPROVED', 'REJECTED') AND r.id = (SELECT MAX(id) FROM approval_requests WHERE module = 'PO' AND document_id = o.id);
--
-- Locks: the approval tables, for as long as marking the decided requests takes;
-- about a second for 100,000. After 5 seconds of waiting for them the migration gives
-- up and has changed nothing; run "migrate force 164" and then the migration again.
SET lock_timeout = '5s';
ALTER TABLE approval_policies ADD COLUMN allow_requester BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE approval_requests ADD COLUMN applied_at TIMESTAMPTZ;
CREATE INDEX idx_approval_requests_document ON approval_requests (module, document_id, id);

UPDATE approval_requests SET applied_at = COALESCE(completed_at, updated_at) WHERE status IN ('APPROVED', 'REJECTED');

-- Those whose document still waits: only the last request of a document counts.
UPDATE approval_requests r SET applied_at = NULL
FROM (
    SELECT 'PO' AS module, id FROM pos WHERE status = 'APPROVAL'
    UNION ALL
    SELECT 'RFQ_AWARD', w.id FROM rfq_awards w WHERE w.status = 'APPROVAL'
        OR w.status = 'APPROVED' AND EXISTS (SELECT 1 FROM rfq_award_lines i WHERE i.award_id = w.id AND i.po_line_id IS NULL)
    UNION ALL
    SELECT 'PAYROLL', id FROM payroll_runs WHERE status = 'APPROVAL'
) waiting
WHERE r.module = waiting.module AND r.document_id = waiting.id AND r.status IN ('APPROVED', 'REJECTED')
  AND NOT EXISTS (SELECT 1 FROM approval_requests l WHERE l.module = r.module AND l.document_id = r.document_id AND l.id > r.id);

-- Somebody whose role a policy names may decide what is assigned to them, wherever
-- they do it. Reverting keeps this permission.
INSERT INTO role_permissions (role_id, permission_id)
SELECT DISTINCT s.approver_role_id, x.id FROM approval_policy_steps s JOIN approval_policies p ON p.id = s.policy_id AND p.is_active
CROSS JOIN permissions x WHERE s.approver_role_id IS NOT NULL AND x.name = 'approvals.inbox'
ON CONFLICT DO NOTHING;
RESET lock_timeout;
