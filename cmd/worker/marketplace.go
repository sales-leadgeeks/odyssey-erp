package main

import (
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
)

// wireMarketplace parks the marketplace order import; see orders.ParkMarketplaceImport.
func wireMarketplace(reg orders.OutboxRegistrar, logger *slog.Logger) {
	orders.ParkMarketplaceImport(reg, logger)
}
