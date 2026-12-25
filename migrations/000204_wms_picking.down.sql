DROP INDEX idx_wms_putaway_tasks_product;
DROP INDEX idx_wms_pick_tasks_delivery;
DROP INDEX idx_wms_pick_tasks_wave;
ALTER TABLE wms_pick_tasks DROP COLUMN not_found;
