-- name: CreateTreasuryPaymentBatch :one
INSERT INTO treasury_payment_batches (
    company_id, reference_code, currency, proposed_by,
    payment_connection_id, source_bank_account_id
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING *;

-- name: GetTreasuryPaymentBatch :one
SELECT * FROM treasury_payment_batches WHERE company_id = $1 AND id = $2;

-- name: UpdateTreasuryPaymentBatchStatus :one
-- Nothing, when somebody has changed the batch since it was read.
UPDATE treasury_payment_batches
SET status = @status::varchar,
    approved_by = CASE WHEN @status::varchar <> 'DRAFT' THEN COALESCE(sqlc.narg(approved_by), approved_by) END,
    approved_at = CASE WHEN @status::varchar <> 'DRAFT' THEN COALESCE(sqlc.narg(approved_at), approved_at) END,
    note = COALESCE(sqlc.narg(note), note),
    updated_at = NOW()
WHERE id = $1 AND company_id = @company_id AND status = @was AND revision_number = @revision_number
RETURNING *;

-- name: UpdateTreasuryPaymentBatchRevision :execrows
UPDATE treasury_payment_batches
SET revision_number = revision_number + 1,
    status = 'DRAFT',
    approved_by = NULL,
    approved_at = NULL,
    exported_file_hash = NULL,
    exported_at = NULL,
    exported_by = NULL,
    total_amount = COALESCE((
        SELECT SUM(amount)
        FROM treasury_payment_batch_items
        WHERE batch_id = $1 AND status = 'ACTIVE'
    ), 0),
    updated_at = NOW()
WHERE id = $1 AND company_id = @company_id AND status IN ('DRAFT', 'PENDING_APPROVAL', 'APPROVED');

-- name: ReleaseTreasuryPaymentBatch :exec
-- Gives back a batch of which nothing went to a provider.
UPDATE treasury_payment_batches b SET status = 'APPROVED', updated_at = NOW()
WHERE b.company_id = @company_id AND b.id = @id AND b.status = 'PROCESSING' AND NOT EXISTS (SELECT 1 FROM treasury_payment_batch_items t JOIN payment_executions e ON e.company_id = b.company_id AND e.object_id = 'treasury-batch-' || b.id || '-item-' || t.id WHERE t.batch_id = b.id);

-- name: CancelTreasuryPaymentBatch :one
-- Nobody wants to pay it any more, or the bank, which has it, did not (sent). Waits for whoever is confirming that it did.
UPDATE treasury_payment_batches SET status = 'CANCELLED', note = @note, updated_at = NOW()
WHERE id = $1 AND company_id = @company_id AND status IN ('DRAFT', 'PENDING_APPROVAL', 'APPROVED', 'EXPORTED') AND (status = 'EXPORTED') = @sent::boolean
RETURNING *;

-- name: UpdateTreasuryPaymentBatchTotal :one
UPDATE treasury_payment_batches
SET total_amount = COALESCE((
        SELECT SUM(amount)
        FROM treasury_payment_batch_items
        WHERE batch_id = $1 AND status = 'ACTIVE'
    ), $2),
    updated_at = NOW()
WHERE id = $1 AND company_id = @company_id
RETURNING *;

-- name: CreateTreasuryPaymentBatchItem :one
INSERT INTO treasury_payment_batch_items (
    batch_id, supplier_id, bank_account_id, amount, ap_invoice_id, added_by
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING *;

-- name: ListTreasuryPaymentBatchItems :many
-- With what the bank has to know about each.
SELECT t.id, t.batch_id, t.supplier_id, t.bank_account_id, t.amount, t.ap_invoice_id, t.status, t.created_at, t.added_by,
    s.name AS supplier, COALESCE(NULLIF(a.holder, ''), s.name)::text AS holder, a.bank_name, COALESCE(a.routing_number, '')::text AS routing_number, a.account_number, COALESCE(i.number, '')::text AS invoice, i.due_at
FROM treasury_payment_batch_items t JOIN treasury_payment_batches b ON b.id = t.batch_id JOIN suppliers s ON s.id = t.supplier_id
    JOIN treasury_supplier_bank_accounts a ON a.id = t.bank_account_id LEFT JOIN ap_invoices i ON i.id = t.ap_invoice_id
WHERE t.batch_id = $1 AND b.company_id = @company_id AND t.status = 'ACTIVE'
ORDER BY s.name, t.bank_account_id, t.id;

-- name: TreasuryBatchesPage :many
SELECT b.id, b.reference_code, b.status, b.currency, b.total_amount::text AS total, b.created_at, b.exported_at, b.settled_at, COALESCE(p.name, '')::text AS proposed_by, COALESCE(a.name, '')::text AS approved_by,
    (SELECT COUNT(*) FROM treasury_payment_batch_items t WHERE t.batch_id = b.id AND t.status = 'ACTIVE') AS payments
FROM treasury_payment_batches b LEFT JOIN users p ON p.id = b.proposed_by LEFT JOIN users a ON a.id = b.approved_by
WHERE b.company_id = @company_id AND (@status::text = '' OR b.status = @status::text)
ORDER BY b.id DESC
LIMIT 501;

-- name: TreasuryBatchPeople :one
SELECT COALESCE(p.name, '')::text AS proposed_by, COALESCE(a.name, '')::text AS approved_by, COALESCE(e.name, '')::text AS exported_by, COALESCE(s.name, '')::text AS settled_by, COALESCE(k.name || ' ' || k.account_number, '')::text AS source, (b.exported_file IS NOT NULL AND b.status IN ('EXPORTED', 'SETTLED'))::boolean AS has_file
FROM treasury_payment_batches b LEFT JOIN users p ON p.id = b.proposed_by LEFT JOIN users a ON a.id = b.approved_by LEFT JOIN users e ON e.id = b.exported_by LEFT JOIN users s ON s.id = b.settled_by
    LEFT JOIN bank_accounts k ON k.id = b.source_bank_account_id AND k.company_id = b.company_id
WHERE b.id = @id AND b.company_id = @company_id;

-- name: TreasuryBatchFile :one
SELECT reference_code, exported_file FROM treasury_payment_batches WHERE id = @id AND company_id = @company_id AND exported_file IS NOT NULL AND status IN ('EXPORTED', 'SETTLED');

-- name: LockTreasuryBatchAccounts :many
-- The bank accounts that a batch pays to, and whether they can be paid now. Whoever wants to hold or close one waits.
SELECT a.id, (a.verification_status = 'VERIFIED' AND NOT a.hold_payments AND a.effective_from <= NOW() AND (a.effective_to IS NULL OR a.effective_to >= NOW()) AND a.currency = b.currency)::boolean AS payable
FROM treasury_payment_batches b JOIN treasury_payment_batch_items t ON t.batch_id = b.id AND t.status = 'ACTIVE' JOIN treasury_supplier_bank_accounts a ON a.id = t.bank_account_id
WHERE b.id = @batch_id AND b.company_id = @company_id
ORDER BY a.id
FOR SHARE OF a;

-- name: RemoveTreasuryPaymentBatchItem :one
UPDATE treasury_payment_batch_items
SET status = 'REMOVED'
WHERE id = $1 AND batch_id = @batch_id AND status = 'ACTIVE'
RETURNING *;

-- name: TreasuryBatchPayments :many
-- Every payment of a batch, with what has become of it at a provider and in the books.
SELECT t.id, t.batch_id, t.supplier_id, s.name AS supplier, COALESCE(NULLIF(a.holder, ''), s.name)::text AS holder, a.bank_name, a.account_number, t.amount::text AS amount, COALESCE(t.ap_invoice_id, 0)::bigint AS invoice_id, COALESCE(i.number, '')::text AS invoice, i.due_at, t.status,
    CASE WHEN e.state = 'SUBMITTED' AND COALESCE(e.payload -> 'Submission' -> 'Reference' ->> 'ObjectID', '') = '' THEN 'AMBIGUOUS' ELSE COALESCE(e.state, '') END::text AS state, COALESCE(e.payload -> 'Instruction' ->> 'EndToEndReference', '')::text AS reference, COALESCE(e.payload -> 'Submission' -> 'Reference' ->> 'ObjectID', '')::text AS provider_number, COALESCE(e.payload -> 'Transitions' -> -1 ->> 'Reason', '')::text AS why, COALESCE(e.payload ->> 'ExecutorID', '0')::bigint AS sent_by,
    COALESCE((SELECT o.status || ' ' || COALESCE(o.last_error, '') FROM finance_automation_outbox o WHERE o.company_id = e.company_id AND o.aggregate_id = e.object_id AND o.operation = 'payment.execute' AND e.state = 'APPROVED' ORDER BY o.id DESC LIMIT 1), '')::text AS command,
    COALESCE((SELECT MIN(p.id) FROM payment_settlement_results r JOIN payment_settlement_effect_links l ON l.company_id = r.company_id AND l.result_id = r.result_id AND l.entity_type = 'ap_payment' JOIN ap_payments p ON p.id::text = l.entity_id AND p.company_id = r.company_id WHERE r.company_id = e.company_id AND r.instruction_id = e.object_id), 0)::bigint AS payment_id
FROM treasury_payment_batch_items t JOIN treasury_payment_batches b ON b.id = t.batch_id JOIN suppliers s ON s.id = t.supplier_id
    JOIN treasury_supplier_bank_accounts a ON a.id = t.bank_account_id LEFT JOIN ap_invoices i ON i.id = t.ap_invoice_id
    LEFT JOIN payment_executions e ON e.company_id = b.company_id AND e.object_id = 'treasury-batch-' || b.id || '-item-' || t.id
WHERE t.batch_id = @batch_id AND b.company_id = @company_id AND t.status <> 'REMOVED'
ORDER BY s.name, t.bank_account_id, t.id;
