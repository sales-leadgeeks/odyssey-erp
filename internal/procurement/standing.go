package procurement

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Standing is what quality has decided about suppliers (package qms, in the full release). Without it all are free.
type Standing interface {
	// SupplierStanding refuses a supplier that nothing may be ordered from, with the reason, or says what to mind about
	// one that is approved on a condition or was approved until a day that is over. Without a transaction it asks the pool.
	SupplierStanding(ctx context.Context, tx pgx.Tx, companyID, supplierID int64) (mind string, refused error)
}

// SetStanding lets purchasing keep to it.
func (s *Service) SetStanding(standing Standing) { s.standing = standing }

// StandingConfigured reports whether purchasing hears of suppliers that quality has refused.
func (s *Service) StandingConfigured() bool { return s.standing != nil }

// MayOrderFrom refuses a supplier that quality has blocked.
func (s *Service) MayOrderFrom(ctx context.Context, tx pgx.Tx, companyID, supplierID int64) error {
	if s.standing == nil {
		return nil
	}
	_, err := s.standing.SupplierStanding(ctx, tx, companyID, supplierID)
	return err
}

// mind is what the page of an order says about its supplier.
func (h *Handler) mind(ctx context.Context, companyID, supplierID int64) string {
	if h.service == nil || h.service.standing == nil {
		return ""
	}
	mind, err := h.service.standing.SupplierStanding(ctx, nil, companyID, supplierID)
	if err != nil {
		return message(err)
	}
	return mind
}
