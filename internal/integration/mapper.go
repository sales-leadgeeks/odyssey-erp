package integration

import "github.com/odyssey-erp/odyssey-erp/internal/fx"

func round2(value float64) float64 { return fx.RoundFloat(value, 2) }

func monetary(qty, unitCost float64) float64 { return fx.Product(qty, unitCost, 2) }

func abs(value float64) float64 {
	if value < 0 {
		return -value
	}
	return value
}
