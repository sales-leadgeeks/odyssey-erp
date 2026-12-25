// Package online keeps the books of payments that customers make with a provider.
package online

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/reversals"
	"github.com/odyssey-erp/odyssey-erp/internal/integration"
)

// Books books what providers do with payments that they have reported before.
func Books(pool *pgxpool.Pool, hooks *integration.Hooks, taxService reversals.Tax, issues *connectors.PGRepository, systemUserID int64) ar.OnlineBooks {
	service, unused := reversals.NewService(pool, hooks, taxService), credits.NewService(pool, hooks, nil)
	return ar.OnlineBooks{
		Reverse: func(ctx context.Context, companyID, paymentID int64, day time.Time, reason string) error {
			_, err := service.Reverse(ctx, reversals.Receivable, reversals.Input{CompanyID: companyID, UserID: systemUserID, PaymentID: paymentID, Day: day, Reason: reason, Refunded: true})
			if errors.Is(err, reversals.ErrReversed) {
				return nil
			}
			if errors.Is(err, reversals.ErrRefunded) { // news of an earlier release, about all that was left
				return service.Refund(ctx, reversals.Refund{CompanyID: companyID, UserID: systemUserID, PaymentID: paymentID, Name: "all that was left", Day: day, Note: reason})
			}
			return err
		},
		Refund: func(ctx context.Context, companyID, paymentID int64, name, amount string, day time.Time, note string) error {
			return service.Refund(ctx, reversals.Refund{CompanyID: companyID, UserID: systemUserID, PaymentID: paymentID, Name: name, Amount: amount, Day: day, Note: note})
		},
		RefundFailed: func(ctx context.Context, companyID, paymentID int64, name, note string) error {
			return unused.RefundFailed(ctx, companyID, systemUserID, paymentID, name, note)
		},
		Tell: issues.OpenPaymentIssue,
	}
}
