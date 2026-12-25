-- Somebody has looked for the goods of the task and not found them. A task may also be cancelled because its
-- delivery order no longer asks for them.
ALTER TABLE wms_pick_tasks ADD COLUMN not_found BOOLEAN NOT NULL DEFAULT FALSE;

-- The page of the warehouse looks up the tasks of a wave and of a delivery order, and the bin of a product.
CREATE INDEX idx_wms_pick_tasks_wave ON wms_pick_tasks (wave_id);
CREATE INDEX idx_wms_pick_tasks_delivery ON wms_pick_tasks (delivery_order_id) WHERE delivery_order_id IS NOT NULL;
CREATE INDEX idx_wms_putaway_tasks_product ON wms_putaway_tasks (company_id, product_id) WHERE status = 'COMPLETED';
