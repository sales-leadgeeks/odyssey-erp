-- Recipes. The end of an approved revision moves forward when a later one is approved, so that there is
-- always one in force. Nothing else about it changes, and nothing about a superseded one. Users who are
-- deleted leave it.
CREATE OR REPLACE FUNCTION prevent_approved_bom_revision_edit() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    may_change text[] := ARRAY[]::text[];
BEGIN
    IF OLD.revision_status = 'DRAFT' THEN
        RETURN NEW;
    END IF;
    IF NEW.created_by IS NULL THEN may_change := may_change || 'created_by'::text; END IF;
    IF OLD.revision_status = 'APPROVED' THEN
        IF NEW.effective_to IS NOT NULL AND (OLD.effective_to IS NULL OR NEW.effective_to <= OLD.effective_to) THEN
            may_change := may_change || 'effective_to'::text;
        END IF;
        IF NEW.revision_status = 'SUPERSEDED' THEN
            may_change := may_change || ARRAY['revision_status', 'active'];
        END IF;
    END IF;
    IF to_jsonb(NEW) - may_change IS DISTINCT FROM to_jsonb(OLD) - may_change THEN
        RAISE EXCEPTION 'approved BOM revisions are immutable';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION prevent_approved_bom_line_edit() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    target_bom_id BIGINT;
BEGIN
    target_bom_id := CASE WHEN TG_OP = 'DELETE' THEN OLD.bom_id ELSE NEW.bom_id END;
    IF EXISTS (SELECT 1 FROM mrp_boms WHERE id = target_bom_id AND revision_status <> 'DRAFT') THEN
        RAISE EXCEPTION 'approved BOM revision lines are immutable';
    END IF;
    IF TG_OP = 'DELETE' THEN
        RETURN OLD;
    END IF;
    RETURN NEW;
END;
$$;

-- The minutes of an operation have been those of a whole order, however large it is.
ALTER TABLE mrp_routing_operations ADD COLUMN per_piece BOOLEAN NOT NULL DEFAULT FALSE;

-- Material that an order has used up without making anything of it.
ALTER TABLE mrp_material_movements DROP CONSTRAINT mrp_material_movements_movement_type_check;
ALTER TABLE mrp_material_movements ADD CONSTRAINT mrp_material_movements_movement_type_check CHECK (movement_type IN ('ISSUE', 'RETURN', 'SCRAP'));

-- What a receipt used, by the warehouse it came from and in parts of one lot each. The stock movement of a part is
-- MRP-WIP-CONSUME-<order>-<event>-<component>, with -<part> from the second on.
ALTER TABLE mrp_production_receipt_costs ADD COLUMN wip_warehouse_id BIGINT REFERENCES warehouses(id) ON DELETE RESTRICT, ADD COLUMN part SMALLINT NOT NULL DEFAULT 1;
UPDATE mrp_production_receipt_costs c SET wip_warehouse_id = t.warehouse_id
FROM mrp_production_events e, inventory_tx t
WHERE e.id = c.production_event_id AND t.code = 'MRP-WIP-CONSUME-' || e.work_order_id || '-' || e.id || '-' || c.component_product_id;
ALTER TABLE mrp_production_receipt_costs DROP CONSTRAINT mrp_production_receipt_costs_production_event_id_component__key;
ALTER TABLE mrp_production_receipt_costs ADD CONSTRAINT mrp_production_receipt_costs_part_key UNIQUE (production_event_id, component_product_id, part);

-- Operations wait for those before them. Only numbers without a gap (1, 2, 3) were linked, and the parts of a split
-- operation not at all: those work side by side.
WITH steps AS (
    SELECT op.id, op.work_order_id, DENSE_RANK() OVER (PARTITION BY op.work_order_id ORDER BY part.first) AS place
    FROM mrp_work_order_operations op
    JOIN mrp_work_orders wo ON wo.id = op.work_order_id AND wo.status IN ('DRAFT', 'RELEASED', 'IN_PROGRESS')
    JOIN LATERAL (SELECT MIN(x.sequence) AS first FROM mrp_work_order_operations x
                  WHERE x.work_order_id = op.work_order_id AND regexp_replace(x.code, '(-SPLIT)+$', '') = regexp_replace(op.code, '(-SPLIT)+$', '')) part ON TRUE
)
INSERT INTO mrp_operation_dependencies(operation_id, predecessor_operation_id)
SELECT s.id, before.id FROM steps s JOIN steps before ON before.work_order_id = s.work_order_id AND before.place = s.place - 1
ON CONFLICT DO NOTHING;

-- An inspection of the goods that a supplier worked on is one of quality.
ALTER TABLE mrp_subcontract_operations ADD COLUMN qms_inspection_id BIGINT REFERENCES qms_inspections(id) ON DELETE SET NULL;

-- Nobody approves until somebody says who: the former default is the name of a permission, not of a role.
ALTER TABLE mrp_controlled_record_policies ALTER COLUMN approver_roles SET DEFAULT '{}';

CREATE INDEX IF NOT EXISTS idx_mrp_electronic_signatures_record ON mrp_electronic_signatures (company_id, record_type, record_id);
CREATE INDEX IF NOT EXISTS idx_mrp_audit_events_company ON mrp_audit_events (company_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_mrp_exceptions_left_out ON mrp_exceptions (company_id) WHERE resolved_action = 'leave_out';

-- Planning asks what every open order was issued, and what was dismissed before.
CREATE INDEX idx_mrp_material_movements_order ON mrp_material_movements (work_order_id, product_id);
CREATE INDEX idx_inventory_lots_number ON inventory_lots (UPPER(lot_number)); -- to trace one
CREATE INDEX idx_mrp_exceptions_dismissed ON mrp_exceptions (company_id, fingerprint) WHERE status = 'DISMISSED';

-- One warehouse for work in progress for a store and a workplace, among those in use. One that is not used any more
-- stays as it was.
ALTER TABLE mrp_wip_locations DROP CONSTRAINT IF EXISTS mrp_wip_locations_company_id_warehouse_id_work_center_id_key;
DROP INDEX IF EXISTS idx_mrp_wip_locations_one_default;
CREATE UNIQUE INDEX idx_mrp_wip_locations_one_default ON mrp_wip_locations (company_id, warehouse_id) WHERE work_center_id IS NULL AND active;
CREATE UNIQUE INDEX idx_mrp_wip_locations_one_workplace ON mrp_wip_locations (company_id, warehouse_id, work_center_id) WHERE active;
-- A count asks what orders hold of a product in a warehouse: its value is work in progress.
CREATE INDEX idx_mrp_material_movements_issued ON mrp_material_movements (destination_warehouse_id, product_id) WHERE movement_type = 'ISSUE';
