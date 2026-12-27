package orders

import (
	"context"

	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// SalesOrderMappingEntityType is what the mapping of an order of a shop calls the record here
// (connector_object_mappings.local_entity_type; local_entity_id is the id of the sales order).
const SalesOrderMappingEntityType = "sales_order"

// MarketplaceRemoteMappingConstraint is the name Postgres gave
// UNIQUE(connection_id, remote_entity_type, remote_entity_id) on
// connector_object_mappings (migrations/000109, auto-named and truncated to
// 63 bytes; looked up with
// SELECT conname FROM pg_constraint WHERE conrelid = 'connector_object_mappings'::regclass AND contype = 'u').
// A unique violation on exactly this constraint while writing an order's
// mapping means a concurrent import already imported the remote order.
const MarketplaceRemoteMappingConstraint = "connector_object_mappings_connection_id_remote_entity_type__key"

// ExternalOrderMapping names the remote object a new sales order is mapped
// to (connector_object_mappings, local entity type "sales_order").
type ExternalOrderMapping struct {
	ConnectionID     int64
	RemoteEntityType string
	RemoteEntityID   string
	// Note, if it is not nil, writes down in the same transaction what else follows from the new order. Without it, or if it
	// fails, there is no order.
	Note func(ctx context.Context, db sqlc.DBTX, orderID int64) error
}
