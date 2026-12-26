-- Shipments, which move with the loads of distribution. Carriers, vehicles, drivers and trips are read in internal/logistics/transport.go.

-- name: VehicleType :one
SELECT vehicle_type FROM vehicles WHERE id = $1 AND company_id = $2;

-- name: CreateShipment :one
INSERT INTO shipments (
    company_id, shipment_number, shipment_type, origin_warehouse_id, 
    destination_warehouse_id, destination_address, destination_city, destination_country,
    destination_contact_name, destination_contact_phone,
    planned_dispatch_at, planned_delivery_at, created_by
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13
) RETURNING id;

-- name: GetShipment :one
SELECT * FROM shipments WHERE id = $1 AND company_id = $2;

-- name: UpdateShipmentStatus :execrows
UPDATE shipments 
SET status = $2,
    actual_dispatch_at = CASE
        WHEN $2 IN ('DISPATCHED', 'IN_TRANSIT') THEN COALESCE(actual_dispatch_at, NOW())
        ELSE actual_dispatch_at
    END,
    actual_delivery_at = CASE
        WHEN $2 = 'DELIVERED' THEN COALESCE(actual_delivery_at, NOW())
        ELSE actual_delivery_at
    END,
    updated_at = NOW()
WHERE id = $1 AND company_id = $3;

-- name: AssignShipmentTransportCarrier :execrows
UPDATE shipments
SET carrier_id = $2, carrier_service_type = $3, vehicle_id = NULL, driver_id = NULL, updated_at = NOW()
WHERE id = $1 AND company_id = $4;

-- name: AssignShipmentTransportFleet :execrows
UPDATE shipments
SET vehicle_id = $2, driver_id = $3, carrier_id = NULL, carrier_service_type = NULL, updated_at = NOW()
WHERE id = $1 AND company_id = $4;

-- name: AddShipmentLine :one
INSERT INTO shipment_lines (
    company_id, shipment_id, product_id, quantity, weight_kg, volume_cbm
) VALUES (
    $1, $2, $3, $4, $5, $6
) RETURNING id;
