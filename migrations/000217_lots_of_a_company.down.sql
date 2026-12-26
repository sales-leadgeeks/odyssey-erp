DROP FUNCTION lot_on_hold(BIGINT);
ALTER TABLE inventory_lots DROP COLUMN expiry_told, DROP COLUMN counted_at;
ALTER TABLE companies DROP COLUMN expiry_notice_days, DROP COLUMN refuse_expired_lots;
