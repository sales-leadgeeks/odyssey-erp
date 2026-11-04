package cmms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

// CalibrationRequestedPayload defines the expected payload for qms.calibration.required.
type CalibrationRequestedPayload struct {
	FindingID int64 `json:"finding_id"`
	AssetID   int64 `json:"asset_id"`
	ActorID   int64 `json:"actor_id"`
}

// OutboxRegistrar is the part of *outbox.Dispatcher the CMMS handlers need.
type OutboxRegistrar interface {
	Register(eventType string, handler outbox.Handler)
}

// RegisterOutboxHandlers connects CMMS logic to shared outbox events. CMMS
// does not handle fixed_assets.asset.disposed: no fixed-asset linkage exists,
// so the dispatcher acknowledges those events as unhandled.
func RegisterOutboxHandlers(dispatcher OutboxRegistrar, service *Service, logger *slog.Logger) {
	dispatcher.Register("qms.calibration.required", func(ctx context.Context, event outbox.Event) error {
		logger.Info("received qms.calibration.required event", slog.Int64("event_id", event.ID), slog.Int64("aggregate_id", event.AggregateID))

		var payload CalibrationRequestedPayload
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return fmt.Errorf("failed to decode calibration payload: %w", err)
		}

		// An asset outside the event's company is never going to resolve,
		// so acknowledge the event instead of letting the dispatcher retry it.
		if _, err := service.AssetForCompany(ctx, payload.AssetID, event.CompanyID); err != nil {
			if errors.Is(err, ErrAssetNotFound) {
				logger.Warn("calibration asset not in event company; no work order created",
					slog.Int64("event_id", event.ID), slog.Int64("company_id", event.CompanyID), slog.Int64("asset_id", payload.AssetID))
				return nil
			}
			return fmt.Errorf("load calibration asset: %w", err)
		}

		// Create a Work Order for the requested calibration
		req := CreateWorkOrderRequest{
			CompanyID:   event.CompanyID,
			Title:       fmt.Sprintf("Calibration for Asset %d (QMS Finding %d)", payload.AssetID, payload.FindingID),
			Description: fmt.Sprintf("Calibration required due to QMS Audit Finding %d", payload.FindingID),
			AssetID:     &payload.AssetID,
			Priority:    PriorityHigh,
			Category:    "CALIBRATION",
			RequesterID: payload.ActorID,
			ActorID:     payload.ActorID,
		}

		_, err := service.CreateWorkOrder(ctx, req)
		if err != nil {
			logger.Error("failed to create calibration work order", slog.Any("err", err))
			return err
		}

		return nil
	})
}
