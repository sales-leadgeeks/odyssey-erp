-- Material that was used up is in stock and in the ledger; the schema before cannot say so.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM mrp_material_movements WHERE movement_type = 'SCRAP') THEN
        RAISE EXCEPTION 'orders have used up material (mrp_material_movements, SCRAP); the schema before 000205 cannot hold that';
    END IF;
END $$;

-- Of several for the same store and workplace the one in use stays, or the last.
DELETE FROM mrp_wip_locations l USING mrp_wip_locations k WHERE k.company_id = l.company_id AND k.warehouse_id = l.warehouse_id AND k.work_center_id IS NOT DISTINCT FROM l.work_center_id
    AND (k.active, k.id) > (l.active, l.id);
DROP INDEX IF EXISTS idx_mrp_material_movements_issued;
DROP INDEX IF EXISTS idx_mrp_wip_locations_one_workplace;
DROP INDEX IF EXISTS idx_mrp_wip_locations_one_default;
CREATE UNIQUE INDEX idx_mrp_wip_locations_one_default ON mrp_wip_locations (company_id, warehouse_id) WHERE work_center_id IS NULL;
ALTER TABLE mrp_wip_locations ADD CONSTRAINT mrp_wip_locations_company_id_warehouse_id_work_center_id_key UNIQUE (company_id, warehouse_id, work_center_id);
DROP INDEX IF EXISTS idx_mrp_exceptions_dismissed;
DROP INDEX IF EXISTS idx_inventory_lots_number;
DROP INDEX IF EXISTS idx_mrp_material_movements_order;
DROP INDEX IF EXISTS idx_mrp_exceptions_left_out;
DROP INDEX IF EXISTS idx_mrp_audit_events_company;
DROP INDEX IF EXISTS idx_mrp_electronic_signatures_record;
ALTER TABLE mrp_controlled_record_policies ALTER COLUMN approver_roles SET DEFAULT ARRAY['mrp.manager'];
ALTER TABLE mrp_subcontract_operations DROP COLUMN qms_inspection_id;

-- The links between operations stay: they are right, and which of them were missing is not known any more.

-- One row for each component again.
UPDATE mrp_production_receipt_costs c SET quantity = s.quantity, extended_amount = s.amount, unit_cost = ROUND(s.amount / s.quantity, 6)
FROM (SELECT production_event_id, component_product_id, SUM(quantity) AS quantity, SUM(extended_amount) AS amount
      FROM mrp_production_receipt_costs GROUP BY 1, 2 HAVING COUNT(*) > 1) s
WHERE c.production_event_id = s.production_event_id AND c.component_product_id = s.component_product_id AND c.part = 1;
DELETE FROM mrp_production_receipt_costs WHERE part > 1;
ALTER TABLE mrp_production_receipt_costs DROP CONSTRAINT mrp_production_receipt_costs_part_key;
ALTER TABLE mrp_production_receipt_costs ADD CONSTRAINT mrp_production_receipt_costs_production_event_id_component__key UNIQUE (production_event_id, component_product_id);
ALTER TABLE mrp_production_receipt_costs DROP COLUMN part, DROP COLUMN wip_warehouse_id;

ALTER TABLE mrp_material_movements DROP CONSTRAINT mrp_material_movements_movement_type_check;
ALTER TABLE mrp_material_movements ADD CONSTRAINT mrp_material_movements_movement_type_check CHECK (movement_type IN ('ISSUE', 'RETURN'));
ALTER TABLE mrp_routing_operations DROP COLUMN per_piece;

CREATE OR REPLACE FUNCTION prevent_approved_bom_line_edit() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    target_bom_id BIGINT;
BEGIN
    target_bom_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.bom_id ELSE NEW.bom_id END;
    IF EXISTS (SELECT 1 FROM mrp_boms WHERE id = target_bom_id AND revision_status = 'APPROVED') THEN
        RAISE EXCEPTION 'approved BOM revision lines are immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION prevent_approved_bom_revision_edit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.revision_status = 'APPROVED' AND NEW.revision_status <> 'SUPERSEDED' THEN
        RAISE EXCEPTION 'approved BOM revisions are immutable';
    END IF;
    RETURN NEW;
END;
$$;
