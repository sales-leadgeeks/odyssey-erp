-- 000136: credit-note uniqueness per return ignores VOID credit notes, so a
-- new credit note can be issued after voiding one.
--
-- Plain statements are used on purpose. The concurrent index build variant
-- cannot run here because golang-migrate executes each file as one
-- multi-statement Exec inside an implicit transaction (CI applies the files
-- the same way). ar_credit_notes is small, so the brief lock is acceptable.
-- The old index is known to exist (000040), so a missing index must fail loudly.
--
-- If the guard below aborts, the implicit transaction rolls back and
-- golang-migrate marks version 136 dirty. Remediation:
--   1. migrate -path migrations -database "$PG_DSN" force 135
--   2. List the duplicates with the guard's SELECT:
--        SELECT return_delivery_order_id, COUNT(*), array_agg(id ORDER BY id)
--        FROM ar_credit_notes
--        WHERE return_delivery_order_id IS NOT NULL AND status <> 'VOID'
--        GROUP BY return_delivery_order_id HAVING COUNT(*) > 1;
--   3. Void the duplicate DRAFT credit note
--      (/finance/ar/credit-notes/{id}/void). POSTED duplicates need manual
--      review.
--   4. Re-run `make migrate-up`.

DO $$
BEGIN
  IF (SELECT COUNT(*) FROM (SELECT 1 FROM ar_credit_notes
        WHERE return_delivery_order_id IS NOT NULL AND status <> 'VOID'
        GROUP BY return_delivery_order_id HAVING COUNT(*) > 1) dup) > 0 THEN
    RAISE EXCEPTION 'ar_credit_notes has more than one live credit note for a return; void the duplicates before applying 000136';
  END IF;
END $$;

DROP INDEX uq_ar_credit_notes_return_delivery;

CREATE UNIQUE INDEX uq_ar_credit_notes_return_delivery_live
  ON ar_credit_notes(return_delivery_order_id) WHERE return_delivery_order_id IS NOT NULL AND status <> 'VOID';
