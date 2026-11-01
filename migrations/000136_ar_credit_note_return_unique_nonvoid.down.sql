-- Restores the original index over all credit notes for a return (000040).
-- Effectively one-way once a credit note has been re-issued for a voided
-- return: the voided and the live credit note then share a
-- return_delivery_order_id and the CREATE UNIQUE INDEX below fails with a
-- duplicate key.
-- This down FAILS if a voided and a live credit note coexist for one return,
-- because the restored index no longer ignores VOID rows. In that case either
-- delete or detach the extra (voided) credit note's return_delivery_order_id
-- by hand after review, or skip this down migration. A failed down leaves
-- golang-migrate dirty; run `migrate -path migrations -database "$PG_DSN" force 136`
-- before retrying or moving on.

DROP INDEX uq_ar_credit_notes_return_delivery_live;

CREATE UNIQUE INDEX uq_ar_credit_notes_return_delivery
  ON ar_credit_notes(return_delivery_order_id) WHERE return_delivery_order_id IS NOT NULL;
