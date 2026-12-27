package main

import (
	"log/slog"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/messaging"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// messageNews are what providers say about messages to phones.
var messageNews = []string{connectors.MessageSent, connectors.MessageDelivered, connectors.MessageRead, connectors.MessageFailed, connectors.MessagesStopped, connectors.MessagesResumed, connectors.TemplateChanged}

// newsHolder is the part of *outbox.Dispatcher that wireMessages needs.
type newsHolder interface {
	Register(eventType string, handler outbox.Handler)
	Hold(eventTypes ...string)
}

// wireMessages has notices go to phones under the profile that has the pages for it, and returns what settles them every
// minute. Elsewhere news of a provider is held, and nil is returned.
func wireMessages(news newsHolder, profile app.ReleaseProfile, pool *pgxpool.Pool, dispatcher *notifications.Dispatcher, senders messaging.Senders, email notifications.EmailEnqueuer, baseURL string, logger *slog.Logger) (*jobs.TaskHandler, jobs.CronRegistration) {
	if profile != app.ReleaseProfileFull {
		news.Hold(messageNews...)
		return nil, jobs.CronRegistration{}
	}
	dispatcher.SetMessaging(messaging.NewSender(pool, baseURL))
	worker := messaging.NewWorker(pool, senders, email, logger)
	worker.Register(news)
	return &jobs.TaskHandler{Type: jobs.TaskMessages, Handler: jobs.HandleMessages(worker.Run)},
		jobs.CronRegistration{Spec: "* * * * *", Task: asynq.NewTask(jobs.TaskMessages, nil), Options: []asynq.Option{asynq.MaxRetry(0), asynq.Unique(5 * time.Minute)}}
}

// messageCheck has every message asked about right before it goes, where any go at all.
func messageCheck(profile app.ReleaseProfile, pool *pgxpool.Pool, baseURL string) connectors.OutboxWorkerOption {
	if profile != app.ReleaseProfileFull {
		return nil
	}
	return connectors.WithMessageCheck(messaging.NewSender(pool, baseURL).StillWanted)
}
