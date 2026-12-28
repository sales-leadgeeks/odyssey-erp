-- name: SupplierBelongsToCompany :one
SELECT EXISTS(
    SELECT 1 FROM suppliers WHERE id = $1 AND company_id = $2
);

-- name: CreateTreasurySupplierBankAccount :one
INSERT INTO treasury_supplier_bank_accounts (
    company_id, supplier_id, bank_name, account_number, routing_number, 
    currency, effective_from, effective_to, verification_status, evidence_ref, 
    hold_payments, created_by, holder
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, 'PENDING_APPROVAL', $9, TRUE, $10, @holder
) RETURNING *;

-- name: UpdateTreasurySupplierBankAccountVerification :one
-- Nothing, when somebody has changed the account since it was read.
UPDATE treasury_supplier_bank_accounts
SET verification_status = @verification_status,
    hold_payments = @hold_payments,
    approved_by = COALESCE(sqlc.narg(approved_by), approved_by),
    effective_to = COALESCE(sqlc.narg(effective_to), effective_to),
    note = @note,
    updated_at = NOW()
WHERE id = @id AND company_id = @company_id AND verification_status = @was AND hold_payments = @was_held AND (effective_to IS NULL OR effective_to > NOW())
RETURNING *;

-- name: GetTreasurySupplierBankAccount :one
SELECT * FROM treasury_supplier_bank_accounts WHERE company_id = $1 AND id = $2;

-- name: TreasuryAccountsPage :many
-- Those that wait for a decision come first.
SELECT a.id, a.supplier_id, s.name AS supplier, COALESCE(NULLIF(a.holder, ''), s.name)::text AS holder, a.bank_name, COALESCE(a.routing_number, '')::text AS routing_number, a.account_number, a.currency, COALESCE(a.evidence_ref, '')::text AS evidence,
    a.verification_status, a.hold_payments, a.note, a.created_at, a.created_by, (a.effective_to IS NOT NULL AND a.effective_to <= NOW())::boolean AS closed, COALESCE(c.name, '')::text AS recorded_by, COALESCE(v.name, '')::text AS approved_by
FROM treasury_supplier_bank_accounts a JOIN suppliers s ON s.id = a.supplier_id AND s.company_id = a.company_id LEFT JOIN users c ON c.id = a.created_by LEFT JOIN users v ON v.id = a.approved_by
WHERE a.company_id = @company_id AND (@search::text = '' OR POSITION(LOWER(@search::text) IN LOWER(s.name || ' ' || a.holder || ' ' || a.bank_name || ' ' || a.account_number)) > 0)
ORDER BY a.verification_status = 'PENDING_APPROVAL' DESC, COALESCE(a.effective_to <= NOW(), FALSE), s.name, a.id DESC
LIMIT 501;

-- name: TreasuryPayableAccounts :many
-- The bank accounts to which a company may pay in a currency today.
SELECT a.id, a.supplier_id, a.bank_name, a.account_number
FROM treasury_supplier_bank_accounts a
WHERE a.company_id = @company_id AND a.currency = @currency AND a.verification_status = 'VERIFIED' AND NOT a.hold_payments AND a.effective_from <= NOW() AND (a.effective_to IS NULL OR a.effective_to >= NOW())
ORDER BY a.supplier_id, a.id DESC;

-- name: ActiveBankAccounts :many
-- Through which money of a company can go, in a currency or, without one, in all: they need an account in its ledger.
SELECT k.id, k.name, k.account_number, k.currency
FROM bank_accounts k JOIN accounts a ON a.id = k.gl_account_id AND a.is_active AND (a.company_id = k.company_id OR a.company_id IS NULL)
WHERE k.company_id = @company_id::bigint AND (@currency::text = '' OR k.currency = @currency::text) AND k.is_active
ORDER BY k.name, k.id;

-- name: TreasuryInvoicesToPay :many
-- What is left of the invoices of a company for the supplier, less what is in a batch already. Withheld tax does not go to
-- the supplier. Advances that the supplier has got and no invoice has used are beside it, so that nobody pays twice.
SELECT x.id, x.number, x.supplier_id, x.supplier, x.due_at, x.open::text AS open, COALESCE(v.open, 0)::text AS advances
FROM (
    SELECT i.id, i.number, i.supplier_id, s.name AS supplier, i.due_at,
        i.total - COALESCE((SELECT w.due FROM ap_invoice_withholding w WHERE w.ap_invoice_id = i.id), 0)
            - COALESCE((SELECT SUM(p.amount) FROM ap_payment_allocations p WHERE p.ap_invoice_id = i.id), 0)
            - COALESCE((SELECT SUM(d.amount) FROM ap_debit_note_allocations d WHERE d.ap_invoice_id = i.id), 0)
            - COALESCE((SELECT SUM(r.amount) FROM treasury_reserved_items r WHERE r.ap_invoice_id = i.id), 0) AS open
    FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id AND s.company_id = @company_id::bigint
    WHERE i.status = 'POSTED' AND i.currency = @currency AND i.due_at::date <= @until::date
) x LEFT JOIN (SELECT k.party_id, SUM(k.open) AS open FROM payment_credits k
    WHERE k.side = 'ap' AND k.company_id = @company_id::bigint AND k.currency = @currency AND k.advance_account_id IS NOT NULL AND k.open > 0 GROUP BY k.party_id) v ON v.party_id = x.supplier_id
WHERE x.open > 0
ORDER BY x.due_at, x.supplier, x.id
LIMIT 501;

-- name: ListTreasurySupplierBankAccounts :many
SELECT * FROM treasury_supplier_bank_accounts 
WHERE supplier_id = $1 AND company_id = $2
ORDER BY effective_from DESC;

-- name: GetTreasuryPaymentPolicy :one
SELECT *
FROM treasury_payment_policies
WHERE company_id = $1;

-- name: TreasuryPaymentHolidays :many
SELECT h.holiday_date
FROM treasury_payment_policies p JOIN treasury_payment_calendar_holidays h ON h.calendar_id = p.calendar_id
WHERE p.company_id = $1
ORDER BY h.holiday_date;

-- name: APInvoiceEligibleForTreasuryPayment :one
SELECT EXISTS(
    SELECT 1
    FROM ap_invoices i
    JOIN suppliers s ON s.id = i.supplier_id
    WHERE i.id = $1
      AND i.supplier_id = $2
      AND s.company_id = $3
      AND i.currency = $4
      AND i.status = 'POSTED'
      AND i.total > COALESCE((
          SELECT SUM(pa.amount)
          FROM ap_payment_allocations pa
          WHERE pa.ap_invoice_id = i.id
      ), 0) + COALESCE((
          SELECT SUM(da.amount)
          FROM ap_debit_note_allocations da
          WHERE da.ap_invoice_id = i.id
      ), 0)
);
