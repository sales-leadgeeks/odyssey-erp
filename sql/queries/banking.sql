-- name: GetBankAccount :one
SELECT * FROM bank_accounts WHERE id = $1 AND company_id = $2;

-- name: ListBankAccounts :many
SELECT * FROM bank_accounts 
WHERE company_id = $1 
ORDER BY name;

