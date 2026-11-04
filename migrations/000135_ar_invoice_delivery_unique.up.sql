-- 000135: at most one live (non-VOID) AR invoice per delivery order.
--
-- A plain CREATE UNIQUE INDEX is used on purpose. The concurrent index build
-- variant cannot run here because golang-migrate executes each file as one
-- multi-statement Exec inside an implicit transaction (CI applies the files
-- the same way). ar_invoices is small, so the brief lock is acceptable.
--
-- If the guard below aborts, the implicit transaction rolls back and
-- golang-migrate marks version 135 dirty. Remediation:
--   1. migrate -path migrations -database "$PG_DSN" force 134
--   2. List the duplicates with the guard's SELECT:
--        SELECT delivery_order_id, COUNT(*), array_agg(id ORDER BY id)
--        FROM ar_invoices
--        WHERE delivery_order_id IS NOT NULL AND status <> 'VOID'
--        GROUP BY delivery_order_id HAVING COUNT(*) > 1;
--   3. Void the wrong invoice via the AR UI (/finance/ar/invoices/{id}/void).
--      POSTED invoices with payments need manual review; there is no
--      automatic data fix.
--   4. Re-run `make migrate-up`.

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM ar_invoices WHERE delivery_order_id IS NOT NULL AND status <> 'VOID'
             GROUP BY delivery_order_id HAVING COUNT(*) > 1) THEN
    RAISE EXCEPTION 'ar_invoices has more than one live invoice for a delivery order; void or detach the duplicates before applying 000135';
  END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS uq_ar_invoices_delivery_live
  ON ar_invoices(delivery_order_id) WHERE delivery_order_id IS NOT NULL AND status <> 'VOID';
