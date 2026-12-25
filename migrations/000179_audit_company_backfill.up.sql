-- The company of the audit records from before 000178: that of the journal, the one that
-- the record names, the one in which the user of an account works, that of the document or
-- the warehouse, or the only company there is. Nothing is guessed. What leads to none is
-- shown to administrators of the whole installation only. These records, read-only:
--   SELECT entity, action, COUNT(*) FROM audit_logs WHERE company_id IS NULL GROUP BY 1, 2 ORDER BY 3 DESC;
--
-- Locks: nothing waits for the updates; new records wait while the index is built. Records
-- that a program of the earlier release still writes have no company: the updates may be
-- repeated.
UPDATE audit_logs a SET company_id = e.company_id
FROM journal_entries e
WHERE a.company_id IS NULL AND a.entity IN ('journal_entry', 'journal_entries') AND a.entity_id = e.id::text AND e.company_id IS NOT NULL;

UPDATE audit_logs a SET company_id = e.company_id
FROM source_links l JOIN journal_entries e ON e.id = l.je_id
WHERE a.company_id IS NULL AND a.entity = l.module AND a.entity_id = l.ref_id::text AND e.company_id IS NOT NULL;

UPDATE audit_logs a SET company_id = c.id
FROM companies c
WHERE a.company_id IS NULL AND a.meta->>'company_id' = c.id::text;

UPDATE audit_logs a SET company_id = w.company
FROM (SELECT user_id, MIN(company_id) AS company FROM (SELECT user_id, company_id FROM rbac_user_role_assignments UNION SELECT p.user_id, p.company_id FROM portal_users p WHERE NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments r WHERE r.user_id = p.user_id)) u GROUP BY user_id HAVING COUNT(DISTINCT company_id) = 1) w
WHERE a.company_id IS NULL AND a.entity = 'account_security' AND a.actor_id = w.user_id;

UPDATE audit_logs a SET company_id = d.company
FROM (
    SELECT 'ar_invoice' AS entity, i.id, c.company_id AS company FROM ar_invoices i JOIN customers c ON c.id = i.customer_id
    UNION ALL SELECT 'ar_payment', p.id, c.company_id FROM ar_payments p JOIN ar_invoices i ON i.id = p.ar_invoice_id JOIN customers c ON c.id = i.customer_id
    UNION ALL SELECT 'ap_invoice', i.id, COALESCE(i.company_id, s.company_id) FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id
    UNION ALL SELECT 'ap_payment', p.id, MIN(COALESCE(i.company_id, s.company_id)) FROM ap_payments p JOIN ap_payment_allocations l ON l.ap_payment_id = p.id
        JOIN ap_invoices i ON i.id = l.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id GROUP BY p.id HAVING COUNT(DISTINCT COALESCE(i.company_id, s.company_id)) = 1
    UNION ALL SELECT 'hr_employee', id, company_id FROM hr_employees
    UNION ALL SELECT 'hr_checklist_template', id, company_id FROM hr_checklist_templates
    UNION ALL SELECT 'hr_employee_checklist', id, company_id FROM hr_employee_checklists
    UNION ALL SELECT 'hr_employee_checklist_task', id, company_id FROM hr_employee_checklist_tasks
    UNION ALL SELECT 'hr_expense_claim', id, company_id FROM hr_expense_claims
    UNION ALL SELECT 'hr_holiday', id, company_id FROM hr_holidays
    UNION ALL SELECT 'hr_overtime_request', id, company_id FROM hr_overtime_requests
    UNION ALL SELECT 'hr_performance_cycle', id, company_id FROM hr_performance_cycles
    UNION ALL SELECT 'hr_performance_participant', id, company_id FROM hr_performance_participants
    UNION ALL SELECT 'hr_profile_change_request', id, company_id FROM hr_profile_change_requests
    UNION ALL SELECT 'hr_shift', id, company_id FROM hr_shifts
    UNION ALL SELECT 'qms_ncr', id, company_id FROM ncrs
    UNION ALL SELECT 'qms_capa', id, company_id FROM capas
    UNION ALL SELECT 'qms_audit', id, company_id FROM audits
    UNION ALL SELECT 'qms_supplier_quality', id, company_id FROM supplier_quality
    UNION ALL SELECT 'qms_supplier_audit', id, company_id FROM supplier_audits
    UNION ALL SELECT 'qms_quality_objective', id, company_id FROM quality_objectives
    UNION ALL SELECT 'qms_inspection', id, company_id FROM qms_inspections
    UNION ALL SELECT 'qms_inspection_plan', id, company_id FROM qms_inspection_plans
    UNION ALL SELECT 'qms_complaint', id, company_id FROM customer_complaints
    UNION ALL SELECT 'qms_hold', id, company_id FROM qms_holds
    UNION ALL SELECT 'qms_spc_chart', id, company_id FROM qms_spc_charts
    UNION ALL SELECT 'qms_ate_result', id, company_id FROM qms_ate_test_results
    UNION ALL SELECT 'qms_lab_sample', id, company_id FROM qms_lab_samples
    UNION ALL SELECT 'cmms_asset', id, company_id FROM assets
    UNION ALL SELECT 'cmms_work_order', id, company_id FROM work_orders
    UNION ALL SELECT 'cmms_pm_schedule', id, company_id FROM pm_schedules
    UNION ALL SELECT 'cmms_spare_part', id, company_id FROM spare_parts
    UNION ALL SELECT 'cmms_iot_sensor', id, company_id FROM cmms_iot_sensors
    UNION ALL SELECT 'cmms_predictive_model', id, company_id FROM cmms_predictive_models
    UNION ALL SELECT 'cmms_predictive_alert', id, company_id FROM cmms_predictive_alerts
    UNION ALL SELECT 'transfer_order', id, company_id FROM transfer_orders
    UNION ALL SELECT 'fixed_asset', id, company_id FROM fixed_assets
    UNION ALL SELECT 'hr_leave_request', r.id, e.company_id FROM hr_leave_requests r JOIN hr_employees e ON e.id = r.employee_id
    UNION ALL SELECT 'qms_ncr_disposition', d.id, n.company_id FROM ncr_dispositions d JOIN ncrs n ON n.id = d.ncr_id
    UNION ALL SELECT 'qms_audit_finding', f.id, a.company_id FROM audit_findings f JOIN audits a ON a.id = f.audit_id
    UNION ALL SELECT 'qms_spc_sample', s.id, c.company_id FROM qms_spc_samples s JOIN qms_spc_charts c ON c.id = s.chart_id
    UNION ALL SELECT 'qms_lab_test', t.id, s.company_id FROM qms_lab_tests t JOIN qms_lab_samples s ON s.id = t.sample_id
    UNION ALL SELECT 'cmms_meter_reading', r.id, a.company_id FROM meter_readings r JOIN assets a ON a.id = r.asset_id
    UNION ALL SELECT 'cmms_work_order_spare_part', p.id, w.company_id FROM work_order_spare_parts p JOIN work_orders w ON w.id = p.work_order_id
) d
WHERE a.company_id IS NULL AND a.entity = d.entity AND a.entity_id = d.id::text;

UPDATE audit_logs a SET company_id = d.company_id
FROM (
    SELECT 'PR_' AS action, id, company_id FROM prs
    UNION ALL SELECT 'PO_', id, company_id FROM pos
    UNION ALL SELECT 'GRN_', g.id, COALESCE(g.company_id, b.company_id) FROM grns g JOIN warehouses w ON w.id = g.warehouse_id JOIN branches b ON b.id = w.branch_id
    UNION ALL SELECT 'GOODS_RETURN_', id, company_id FROM goods_return_grns
) d
WHERE a.company_id IS NULL AND a.entity = 'procurement' AND STARTS_WITH(a.action, d.action) AND a.entity_id = d.id::text;

UPDATE audit_logs a SET company_id = b.company_id
FROM warehouses w JOIN branches b ON b.id = w.branch_id
WHERE a.company_id IS NULL AND a.entity = 'inventory_tx' AND a.meta->>'warehouse_id' = w.id::text;

UPDATE audit_logs a SET company_id = c.id
FROM (SELECT MIN(id) AS id FROM companies HAVING COUNT(*) = 1) c
WHERE a.company_id IS NULL;

CREATE INDEX idx_audit_logs_company ON audit_logs(company_id, occurred_at DESC);
