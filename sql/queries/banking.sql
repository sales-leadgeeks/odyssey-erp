-- name: GetBankAccount :one
SELECT * FROM bank_accounts WHERE id = $1;

-- name: ListBankAccounts :many
SELECT * FROM bank_accounts 
WHERE company_id = $1 
ORDER BY name;

