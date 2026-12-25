-- name: CreateBankStatement :one
INSERT INTO bank_statements (
    bank_account_id, statement_date, starting_balance, ending_balance, status, imported_at
) VALUES (
    $1, $2, $3, $4, $5, NOW()
) RETURNING *;

-- name: GetBankStatement :one
SELECT sqlc.embed(st), a.currency FROM bank_statements st JOIN bank_accounts a ON a.id = st.bank_account_id
WHERE st.id = @id AND a.company_id = @company_id;

-- name: UpdateBankStatementStatus :exec
UPDATE bank_statements SET status = $2, updated_at = NOW() WHERE id = $1;

-- name: ListBankStatements :many
SELECT sqlc.embed(st), a.currency FROM bank_statements st JOIN bank_accounts a ON a.id = st.bank_account_id
WHERE st.bank_account_id = $1
ORDER BY st.statement_date DESC
LIMIT $2 OFFSET $3;

-- name: CreateBankStatementLine :one
INSERT INTO bank_statement_lines (
    statement_id, trx_date, description, amount, reference_number, status, matched_doc_type, matched_doc_id
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
) RETURNING *;

-- name: GetBankStatementLine :one
SELECT * FROM bank_statement_lines WHERE id = $1;

-- name: ListBankStatementLines :many
SELECT * FROM bank_statement_lines 
WHERE statement_id = $1 
ORDER BY trx_date ASC, id ASC;

-- name: UpdateBankStatementLineStatus :exec
UPDATE bank_statement_lines 
SET status = $2, matched_doc_type = $3, matched_doc_id = $4, updated_at = NOW() 
WHERE id = $1;

-- name: DeleteBankStatement :exec
DELETE FROM bank_statements WHERE id = $1;

-- name: FindUnpaidARInvoicesForMatching :many
-- The balance view also counts credit notes and allocations of one payment to
-- several invoices.
SELECT i.id, i.number, i.total, i.balance::numeric AS amount_due
FROM v_ar_invoice_balance i
JOIN customers c ON c.id = i.customer_id
WHERE i.status = 'POSTED' AND c.company_id = sqlc.arg(company_id) AND i.balance = sqlc.arg(amount)::numeric
ORDER BY i.id;
