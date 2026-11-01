# Order-to-Cash Audit Data Checks

Read-only queries that find rows written before the order-to-cash audit fixes
(`.plans/sales-o2c-audit-fixes.md`) which the fixed code would now refuse.
They report only: the plan's decision is to find such rows, not to change them.
Run them in a read-only session (`SET default_transaction_read_only = on;`)
and hand the results to finance before deciding on any correction.

## Over-applied credit notes

Before S13, posting a credit note checked the invoice total minus earlier
credit-note allocations only, ignoring payment allocations, and payments read
the balance outside the transaction. An invoice could therefore end up with
payments plus POSTED credit notes above its total. Payment allocation and
credit-note posting now lock the invoice row and subtract both kinds of
allocation (`ErrInsufficientAmount`, `ErrCreditExceedsBalance`).

This query lists non-VOID invoices whose payment allocations plus POSTED
credit-note allocations exceed the total; `over_applied_by` is negative by the
excess, so the worst cases come first.

```sql
SELECT i.id AS invoice_id, i.number, i.total,
       COALESCE(p.paid, 0)   AS payments_allocated,
       COALESCE(c.credited, 0) AS credit_notes_allocated,
       i.total - COALESCE(p.paid, 0) - COALESCE(c.credited, 0) AS over_applied_by
FROM ar_invoices i
LEFT JOIN (SELECT ar_invoice_id, SUM(amount) AS paid FROM ar_payment_allocations GROUP BY ar_invoice_id) p ON p.ar_invoice_id = i.id
LEFT JOIN (SELECT a.ar_invoice_id, SUM(a.amount) AS credited
           FROM ar_credit_note_allocations a
           JOIN ar_credit_notes n ON n.id = a.ar_credit_note_id AND n.status = 'POSTED'
           GROUP BY a.ar_invoice_id) c ON c.ar_invoice_id = i.id
WHERE i.status <> 'VOID'
  AND COALESCE(p.paid, 0) + COALESCE(c.credited, 0) > i.total
ORDER BY over_applied_by;
```

An empty result means no invoice is over-applied.
