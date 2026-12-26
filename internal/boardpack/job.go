package boardpack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/hibiken/asynq"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// JobConfig wires dependencies required by the worker job.
type JobConfig struct {
	Service       *Service
	Builder       *Builder
	Renderer      *Renderer
	Storage       Storage
	Logger        *slog.Logger
	Notifications *notifications.Dispatcher
}

// Job processes board pack generation requests coming from the queue.
type Job struct {
	service       *Service
	builder       *Builder
	renderer      *Renderer
	storage       Storage
	logger        *slog.Logger
	notifications *notifications.Dispatcher
}

// NewJob constructs a Job handler.
func NewJob(cfg JobConfig) *Job {
	return &Job{service: cfg.Service, builder: cfg.Builder, renderer: cfg.Renderer, storage: cfg.Storage, logger: cfg.Logger, notifications: cfg.Notifications}
}

func (j *Job) SetNotificationDispatcher(dispatcher *notifications.Dispatcher) {
	j.notifications = dispatcher
}

// Handle fulfils the asynq.HandlerFunc contract.
func (j *Job) Handle(ctx context.Context, task *asynq.Task) error {
	if j == nil || j.service == nil || j.builder == nil || j.renderer == nil || j.storage == nil {
		return fmt.Errorf("boardpack job not configured")
	}
	var payload jobs.BoardPackPayload
	if err := json.Unmarshal(task.Payload(), &payload); err != nil {
		return asynq.SkipRetry
	}
	if payload.BoardPackID == 0 {
		return asynq.SkipRetry
	}
	pack, err := j.service.GetQueued(ctx, payload.CompanyID, payload.BoardPackID)
	if err != nil {
		if errors.Is(err, ErrBoardPackNotFound) {
			return asynq.SkipRetry
		}
		return err
	}
	if pack.Status == StatusReady {
		return nil
	}
	if err := j.service.MarkInProgress(ctx, pack.CompanyID, pack.ID); err != nil {
		if errors.Is(err, ErrInvalidStatus) {
			current, loadErr := j.service.Get(ctx, pack.CompanyID, pack.ID)
			if loadErr == nil && (current.Status == StatusInProgress || current.Status == StatusReady) {
				return nil
			}
		}
		return err
	}
	data, err := j.builder.Build(ctx, pack)
	if err != nil {
		_ = j.service.MarkFailed(ctx, pack.CompanyID, pack.ID, err.Error())
		return err
	}
	rendered, err := j.renderer.Render(ctx, data)
	if err != nil {
		_ = j.service.MarkFailed(ctx, pack.CompanyID, pack.ID, err.Error())
		return err
	}
	path, err := j.storage.Save(ctx, pack.ID, rendered.PDF)
	if err != nil {
		_ = j.service.MarkFailed(ctx, pack.CompanyID, pack.ID, err.Error())
		return err
	}
	meta := map[string]any{}
	if len(data.Warnings) > 0 {
		meta["warnings"] = data.Warnings
	}
	meta["generated_at"] = data.GeneratedAt
	if _, err := j.service.MarkReady(ctx, pack, path, rendered.Length, nil, meta); err != nil {
		return err
	}
	if j.logger != nil {
		j.logger.Info("board pack ready", slog.Int64("board_pack_id", pack.ID), slog.String("file", path))
	}
	if j.notifications != nil {
		var recipientID int64
		switch value := pack.Metadata["requested_by"].(type) {
		case int64:
			recipientID = value
		case int:
			recipientID = int64(value)
		case float64:
			recipientID = int64(value)
		}
		if recipientID > 0 {
			if notifyErr := j.notifications.Dispatch(ctx, notifications.ReportDelivered(recipientID, pack.ID)); notifyErr != nil && j.logger != nil {
				j.logger.Warn("dispatch report notification", slog.Any("error", notifyErr))
			}
		}
	}
	return nil
}
