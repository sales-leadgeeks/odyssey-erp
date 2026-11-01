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

## Orders created by the live marketplace import

Before S1 parked it, the worker imported Shopify orders
(`ecommerce.order.created`) and filled every reference it could not map with
id 1: customer 1, product 1, fulfillment warehouse 1 and creator user 1. It
also never recorded which Shopify order an order came from, so a re-delivered
event created a second order. The hardened import (S19,
`internal/sales/orders/marketplace.go`) refuses unmapped references
(`ErrMappingMissing`), records the worker system user and maps each order to
its Shopify order id; it stays parked (see
[Marketplace Order Import (Parked)](marketplace-import-parked.md)).

This query lists orders that look like the old import wrote them: created by
user 1, not converted from a quotation, using a fallback id, `EA` lines and
notes holding only a Shopify order name (for example `#1001`). Duplicate
imports show up as several rows with the same `notes` and `company_id`.

```sql
SELECT so.id, so.doc_number, so.company_id, so.customer_id, so.created_by, so.notes, so.created_at,
       bool_or(sol.product_id = 1) AS uses_product_1,
       bool_or(sol.fulfillment_warehouse_id = 1) AS uses_warehouse_1
FROM sales_orders so
JOIN sales_order_lines sol ON sol.sales_order_id = so.id
WHERE so.created_by = 1
  AND so.quotation_id IS NULL
  AND (so.customer_id = 1 OR sol.product_id = 1 OR sol.fulfillment_warehouse_id = 1)
  AND sol.uom = 'EA'
  AND so.notes ~ '^#[0-9]+$'          -- Shopify order name, e.g. #1001
GROUP BY so.id
ORDER BY so.created_at;
```

An empty result means the live import created no such order. The query is a
heuristic: a hand-entered order matching every condition is listed too, so
confirm each row against the Shopify order before deciding on any correction.

## Duplicate live invoices and credit notes (before 000135 / 000136)

Migrations `000135` (one non-VOID AR invoice per delivery order) and `000136`
(one non-VOID credit note per return) abort, and golang-migrate marks the
version dirty, when live duplicates exist. Run both queries before applying
them; each should return no rows. The remediation steps are in the headers of
`migrations/000135_ar_invoice_delivery_unique.up.sql` and
`migrations/000136_ar_credit_note_return_unique_nonvoid.up.sql`.

```sql
SELECT delivery_order_id, COUNT(*), array_agg(id ORDER BY id)
FROM ar_invoices
WHERE delivery_order_id IS NOT NULL AND status <> 'VOID'
GROUP BY delivery_order_id HAVING COUNT(*) > 1;

SELECT return_delivery_order_id, COUNT(*), array_agg(id ORDER BY id)
FROM ar_credit_notes
WHERE return_delivery_order_id IS NOT NULL AND status <> 'VOID'
GROUP BY return_delivery_order_id HAVING COUNT(*) > 1;
```

Rolling back `000136` is effectively one-way once a credit note has been
re-issued for a voided return: the down migration fails with a duplicate key
on `return_delivery_order_id` because the voided and the live credit note
coexist. Do not plan a rollback past `000136` after a re-issue; see the header
of `migrations/000136_ar_credit_note_return_unique_nonvoid.down.sql`.

## NaN quantities stored before the input fixes

Before `420a844`, a crafted delivery or return request could store `'NaN'`
quantities: Postgres accepts NaN in `NUMERIC` columns, and `CHECK (col > 0)`
passes because NaN sorts above every number. The application now refuses NaN
at every entry point, and a stored NaN row makes the guards refuse further
deliveries on its sales order line. Run these read-only queries before
deploying; each should return no rows. Postgres treats `NaN = NaN` as true,
so the comparisons below match. Cancel or correct any delivery or return
listed before deploying; this change ships no data fix. A follow-up migration
can add `CHECK (col <> 'NaN') NOT VALID` and validate it once these return
nothing.

```sql
SELECT id, delivery_order_id, sales_order_line_id
FROM delivery_order_lines
WHERE quantity_to_deliver = 'NaN' OR quantity_delivered = 'NaN';

SELECT id, return_delivery_order_id
FROM return_delivery_order_lines
WHERE quantity_returned = 'NaN';

SELECT id, sales_order_id
FROM sales_order_lines
WHERE quantity = 'NaN' OR quantity_delivered = 'NaN' OR quantity_invoiced = 'NaN';

SELECT id, quotation_id
FROM quotation_lines
WHERE quantity = 'NaN';
```
