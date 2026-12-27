package products

import (
	"errors"
	"strings"
)

// Validate says what is wrong with a product, wherever it comes from.
func Validate(p Product) error {
	if strings.TrimSpace(p.Code) == "" {
		return errors.New("product code is required")
	}
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("product name is required")
	}
	if p.CostMethod == "" {
		p.CostMethod = "AVG"
	}
	if p.CostMethod != "AVG" && p.CostMethod != "FIFO" {
		return errors.New("cost method must be AVG or FIFO")
	}
	if p.Price < 0 {
		return errors.New("price cannot be negative")
	}
	if p.MinStock < 0 || p.ReorderTarget < 0 {
		return errors.New("stock thresholds cannot be negative")
	}
	if p.WeightKg < 0 || p.WeightKg >= 1e10 {
		return errors.New("weight cannot be negative or that large")
	}
	if p.VolumeCbm < 0 || p.VolumeCbm >= 1e8 {
		return errors.New("volume cannot be negative or that large")
	}
	if p.TrackBatch && p.TrackSerial {
		return errors.New("a product cannot track both batches and serial numbers")
	}
	return nil
}
