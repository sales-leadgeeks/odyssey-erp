-- name: UpdateTreasuryPaymentBatchExport :one
UPDATE treasury_payment_batches
SET status = 'EXPORTED',
    exported_file_hash = $2,
    exported_file = @exported_file,
    exported_by = $3,
    exported_at = NOW(),
    updated_at = NOW()
WHERE id = $1
  AND company_id = sqlc.arg(company_id)
  AND revision_number = sqlc.arg(expected_revision_number)
  AND status = 'APPROVED'
RETURNING *;
