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
SET status = $2,
    approved_by = COALESCE($3, approved_by),
    approved_at = COALESCE($4, approved_at),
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
-- The bank did not pay it. Waits for whoever is confirming that it did.
UPDATE treasury_payment_batches SET status = 'CANCELLED', updated_at = NOW()
WHERE id = $1 AND company_id = @company_id AND status = 'EXPORTED'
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
    batch_id, supplier_id, bank_account_id, amount, ap_invoice_id
) VALUES (
    $1, $2, $3, $4, $5
) RETURNING *;

-- name: ListTreasuryPaymentBatchItems :many
SELECT * FROM treasury_payment_batch_items WHERE batch_id = $1 AND status = 'ACTIVE';

-- name: RemoveTreasuryPaymentBatchItem :execrows
UPDATE treasury_payment_batch_items
SET status = 'REMOVED'
WHERE id = $1 AND batch_id = @batch_id AND status = 'ACTIVE';
