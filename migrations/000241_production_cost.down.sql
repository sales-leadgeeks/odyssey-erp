-- The earlier release would close an order and leave this cost in the account of work in progress for ever.
DO $$ BEGIN
    IF EXISTS (SELECT 1 FROM mrp_work_order_costs) THEN
        RAISE EXCEPTION 'work or suppliers are part of the cost of production orders, which the earlier release does not know';
    END IF;
    IF EXISTS (SELECT 1 FROM mrp_subcontract_operations WHERE rejected_quantity > 0 OR inspecting_quantity NOT IN (0, received_quantity)) THEN
        RAISE EXCEPTION 'goods of suppliers were refused, or inspected in parts, which the earlier release does not know';
    END IF;
    IF EXISTS (SELECT 1 FROM mrp_subcontract_deliveries WHERE accepted_quantity + returned_quantity + rejected_quantity < quantity GROUP BY subcontract_id HAVING COUNT(DISTINCT COALESCE(qms_inspection_id, 0)) > 1) THEN
        RAISE EXCEPTION 'deliveries of a supplier are being inspected one by one, which the earlier release does not know';
    END IF;
END $$;
DROP TABLE mrp_count_roundings;
DROP TABLE mrp_work_order_roundings;
DROP TABLE mrp_work_order_costs;
ALTER TABLE mrp_production_events DROP COLUMN work_cost;
DROP TABLE mrp_subcontract_outcomes;
ALTER TABLE mrp_subcontract_operations DROP CONSTRAINT mrp_subcontract_operations_quantities, DROP COLUMN po_id, DROP COLUMN rejected_quantity, DROP COLUMN inspecting_quantity, DROP COLUMN idempotency_key;
-- The earlier release knows one inspection for all deliveries: that of the goods which are being inspected, or the last one.
UPDATE mrp_subcontract_operations o SET qms_inspection_id = d.qms_inspection_id
FROM (SELECT DISTINCT ON (subcontract_id) subcontract_id, qms_inspection_id FROM mrp_subcontract_deliveries WHERE qms_inspection_id IS NOT NULL
    ORDER BY subcontract_id, accepted_quantity + returned_quantity + rejected_quantity < quantity DESC, id DESC) d
WHERE d.subcontract_id = o.id AND o.qms_inspection_id IS DISTINCT FROM d.qms_inspection_id;
DROP TABLE mrp_subcontract_deliveries;
DROP TABLE mrp_operation_reports;
ALTER TABLE mrp_subcontract_operations DROP CONSTRAINT mrp_subcontract_operations_id_company_key;
ALTER TABLE mrp_work_order_operations DROP CONSTRAINT mrp_work_order_operations_id_company_key;
ALTER TABLE mrp_work_centers DROP COLUMN hourly_rate;
-- The checks of these tables went with the columns.
SELECT keep_numbers_finite('mrp_work_centers'), keep_numbers_finite('mrp_subcontract_operations'), keep_numbers_finite('mrp_production_events');
