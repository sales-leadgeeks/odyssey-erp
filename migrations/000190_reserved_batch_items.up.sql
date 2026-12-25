-- What payment batches are going to pay. An item stops reserving its invoice when a provider has
-- paid it and that is booked (status SETTLED), or when its execution failed or was cancelled.
CREATE VIEW treasury_reserved_items AS
SELECT t.id, t.batch_id, t.ap_invoice_id, t.amount, b.company_id, b.currency, b.status AS batch_status
FROM treasury_payment_batch_items t JOIN treasury_payment_batches b ON b.id = t.batch_id
WHERE t.status = 'ACTIVE' AND b.status IN ('DRAFT', 'PENDING_APPROVAL', 'APPROVED', 'EXPORTED', 'PROCESSING')
  AND NOT EXISTS (SELECT 1 FROM payment_executions e WHERE e.company_id = b.company_id AND e.object_id = 'treasury-batch-' || b.id || '-item-' || t.id AND e.state IN ('FAILED', 'CANCELLED'));

-- Items that were booked by the earlier release, which left them open.
UPDATE treasury_payment_batch_items t SET status = 'SETTLED'
FROM treasury_payment_batches b
WHERE b.id = t.batch_id AND t.status = 'ACTIVE' AND EXISTS (SELECT 1 FROM payment_settlement_results r
    WHERE r.company_id = b.company_id AND r.instruction_id = 'treasury-batch-' || b.id || '-item-' || t.id AND r.state = 'SETTLED' AND r.effect_applied);
