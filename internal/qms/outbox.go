package qms

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
)

// OutboxRegistrar is the part of *outbox.Dispatcher the QMS handlers need.
type OutboxRegistrar interface {
	Register(eventType string, handler outbox.Handler)
}

// InspectionRequested asks for an inspection, with the results of one that has been made already.
type InspectionRequested struct {
	CreateInspectionRequest
	Results []InspectionResultInput `json:",omitempty"`
}

// RegisterOutboxHandlers connects QMS logic to shared outbox events from other modules (like MRP).
// Every handler audits under the actor the payload carries; a hold request or
// release whose payload has no actor falls back to systemUserID (the worker
// system user).
func RegisterOutboxHandlers(dispatcher OutboxRegistrar, service *Service, systemUserID int64, logger *slog.Logger) {
	dispatcher.Register("mrp.quality_hold.requested", func(ctx context.Context, event outbox.Event) error {
		var req CreateQualityHoldRequest
		if err := json.Unmarshal(event.Payload, &req); err != nil {
			return fmt.Errorf("failed to decode mrp.quality_hold.requested payload: %w", err)
		}
		// ensure company id is set from event
		req.CompanyID = event.CompanyID
		// Older MRP payloads carry "MRP"; normalise before the service sees it
		// (the service normalises again, which is idempotent).
		req.ReferenceModule = NormaliseHoldModule(req.ReferenceModule)
		if req.ActorID <= 0 {
			req.ActorID = systemUserID
		}
		_, err := service.CreateQualityHold(ctx, req)
		if err != nil {
			logger.Error("failed to create quality hold from outbox", slog.Any("err", err))
			return err
		}
		return nil
	})

	dispatcher.Register("mrp.quality_hold.release_requested", func(ctx context.Context, event outbox.Event) error {
		var payload struct {
			HoldID  int64 `json:"hold_id"`
			ActorID int64 `json:"actor_id"`
		}
		if err := json.Unmarshal(event.Payload, &payload); err != nil {
			return err
		}
		if payload.ActorID <= 0 {
			payload.ActorID = systemUserID
		}
		err := service.ReleaseQualityHold(ctx, payload.HoldID, event.CompanyID, payload.ActorID)
		if errors.Is(err, ErrHoldNotFound) || errors.Is(err, ErrHoldOfInspection) || errors.Is(err, ErrOwnInspection) || errors.Is(err, ErrGoodsToDecide) {
			// Unknown, foreign, already released, or not to be released by
			// this person: retrying cannot succeed.
			logger.Warn("quality hold release from outbox: not released", slog.Any("reason", err),
				slog.Int64("hold_id", payload.HoldID), slog.Int64("company_id", event.CompanyID))
			return nil
		}
		if err != nil {
			return err
		}
		return nil
	})

	dispatcher.Register("mrp.inspection.requested", func(ctx context.Context, event outbox.Event) error {
		var req InspectionRequested
		if err := json.Unmarshal(event.Payload, &req); err != nil {
			return err
		}
		req.CompanyID = event.CompanyID
		inspection, err := service.CreateInspection(ctx, req.CreateInspectionRequest)
		if err != nil || len(req.Results) == 0 {
			return err
		}
		if _, err := service.RecordInspectionResults(ctx, inspection.ID, event.CompanyID, req.Results, req.ActorID); err != nil {
			// Asking again would make a second inspection. This one is planned, and its description has the results.
			logger.Error("record the results of an inspection from outbox", slog.Int64("inspection_id", inspection.ID), slog.Any("err", err))
		}
		return nil
	})

	dispatcher.Register("mrp.inspection_plan.requested", func(ctx context.Context, event outbox.Event) error {
		var req CreateInspectionPlanRequest
		if err := json.Unmarshal(event.Payload, &req); err != nil {
			return err
		}
		req.CompanyID = event.CompanyID
		_, err := service.CreateInspectionPlan(ctx, req)
		return err
	})

	dispatcher.Register("mrp.ncr.requested", func(ctx context.Context, event outbox.Event) error {
		var req CreateNCRRequest
		if err := json.Unmarshal(event.Payload, &req); err != nil {
			return err
		}
		req.CompanyID = event.CompanyID
		_, err := service.CreateNCR(ctx, req)
		return err
	})

	dispatcher.Register("mrp.capa.requested", func(ctx context.Context, event outbox.Event) error {
		var req CreateCAPARequest
		if err := json.Unmarshal(event.Payload, &req); err != nil {
			return err
		}
		req.CompanyID = event.CompanyID
		_, err := service.CreateCAPA(ctx, req)
		return err
	})
}
