package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Registrar is the part of *outbox.Dispatcher that takes news.
type Registrar interface {
	Register(eventType string, handler outbox.Handler)
}

// Senders opens connections. *connectors.Service is one.
type Senders interface {
	Sender(ctx context.Context, companyID, connectionID int64) (*connectors.Sender, error)
}

// Addresses knows where somebody gets email. *notifications.Repository is one.
type Addresses interface {
	UserEmail(ctx context.Context, userID int64) (string, error)
}

// Worker finds out what has become of messages, and sends by email what did not arrive.
type Worker struct {
	pool      *pgxpool.Pool
	queries   *sqlc.Queries
	senders   Senders
	email     notifications.EmailEnqueuer
	addresses Addresses
	logger    *slog.Logger
}

// NewWorker returns a worker.
func NewWorker(pool *pgxpool.Pool, senders Senders, email notifications.EmailEnqueuer, addresses Addresses, logger *slog.Logger) *Worker {
	return &Worker{pool: pool, queries: sqlc.New(pool), senders: senders, email: email, addresses: addresses, logger: logger}
}

// Register takes the news of the providers of messages.
func (w *Worker) Register(news Registrar) {
	for kind, what := range map[string]string{connectors.MessageSent: "SENT", connectors.MessageDelivered: "DELIVERED", connectors.MessageRead: "READ", connectors.MessageFailed: "FAILED"} {
		news.Register(kind, func(ctx context.Context, event outbox.Event) error { return w.heard(ctx, event, what) })
	}
	news.Register(connectors.MessagesStopped, w.stopped)
	news.Register(connectors.TemplateChanged, w.templateChanged)
}

func (w *Worker) read(ctx context.Context, event outbox.Event, news any) error {
	if err := json.Unmarshal(event.Payload, news); err != nil {
		return fmt.Errorf("messaging: read %s: %w: %w", event.EventType, err, outbox.ErrPermanent)
	}
	return w.queries.MessagingNews(ctx, sqlc.MessagingNewsParams{ConnectionID: event.AggregateID, CompanyID: event.CompanyID})
}

// heard notes what has become of a message. One that is not known was sent by somebody else through the same number.
func (w *Worker) heard(ctx context.Context, event outbox.Event, what string) error {
	var news connectors.MessageNews
	if err := w.read(ctx, event, &news); err != nil {
		return err
	}
	billed := pgtype.Bool{}
	if news.Billed != nil {
		billed = pgtype.Bool{Bool: *news.Billed, Valid: true}
	}
	became, err := w.queries.NoteMessageNews(ctx, sqlc.NoteMessageNewsParams{ProviderID: news.Provider, What: what, At: at(news.At), Reason: news.Reason, Code: int32(news.Code), Said: news.Said, Category: news.Category, Billed: billed, CompanyID: event.CompanyID, ConnectionID: event.AggregateID, ID: news.Message})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("messaging: note %s: %w", event.EventType, err)
	}
	if became.State == "FAILED" {
		return w.lookInto(ctx, event.CompanyID, event.AggregateID, became.Reason)
	}
	return nil
}

// lookInto has the provider asked soon if a message has failed for what may be about more than that message.
func (w *Worker) lookInto(ctx context.Context, companyID, connectionID int64, reason string) error {
	switch reason {
	case connectors.ReasonToken, connectors.ReasonAccount:
		return w.queries.CheckConnectionSoon(ctx, sqlc.CheckConnectionSoonParams{ID: connectionID, CompanyID: companyID})
	case connectors.ReasonTemplate:
		return w.queries.AskSenderSoon(ctx, sqlc.AskSenderSoonParams{ConnectionID: connectionID, CompanyID: companyID})
	}
	return nil
}

func (w *Worker) stopped(ctx context.Context, event outbox.Event) error {
	var news connectors.StopNews
	if err := w.read(ctx, event, &news); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		q := sqlc.New(tx)
		people, err := q.StopUserNumbers(ctx, sqlc.StopUserNumbersParams{NumberHash: news.Number, At: at(news.At), CompanyID: event.CompanyID})
		if err != nil {
			return fmt.Errorf("messaging: stop: %w", err)
		}
		for _, person := range people {
			if err := q.NoteUserConsent(ctx, sqlc.NoteUserConsentParams{UserID: who(person.UserID), NumberShown: masked(person.Number), How: "STOP"}); err != nil {
				return fmt.Errorf("messaging: note the stop: %w", err)
			}
		}
		return nil
	})
}

func (w *Worker) templateChanged(ctx context.Context, event outbox.Event) error {
	var news connectors.TemplateNews
	if err := w.read(ctx, event, &news); err != nil {
		return err
	}
	// It may have been changed as well: what it says now is asked soon.
	return errors.Join(w.queries.MessageTemplateChanged(ctx, sqlc.MessageTemplateChangedParams{Status: news.Status, ConnectionID: event.AggregateID, CompanyID: event.CompanyID, Name: news.Name, Language: news.Language}),
		w.queries.AskSenderSoon(ctx, sqlc.AskSenderSoonParams{ConnectionID: event.AggregateID, CompanyID: event.CompanyID}))
}

// Run settles what has ended, and sends by email what did not arrive.
func (w *Worker) Run(ctx context.Context) error {
	failures := []error{w.queries.CloseLateMessages(ctx)}
	ended, err := w.queries.SettleMessages(ctx)
	failures = append(failures, err)
	for _, one := range ended {
		if one.State == "FAILED" {
			w.logger.WarnContext(ctx, "message was not sent", slog.Int64("company_id", one.CompanyID), slog.Int64("message_id", one.ID), slog.String("reason", one.Reason))
			failures = append(failures, w.lookInto(ctx, one.CompanyID, one.ConnectionID, one.Reason))
		}
	}
	missing, err := w.queries.MessagesToMail(ctx)
	failures = append(failures, err)
	for _, one := range missing {
		failures = append(failures, w.mail(ctx, one.CompanyID, one.ID))
	}
	due, err := w.queries.SendersToAsk(ctx)
	failures = append(failures, err, w.queries.ForgetMessages(ctx))
	for _, one := range due {
		if err := ask(ctx, w.pool, w.senders, one.CompanyID, one.ConnectionID); err != nil && !isTrouble(err) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// mail sends the email of a message that did not arrive. The queue takes it before it is noted that it went, and knows it by
// its name if it is asked twice.
func (w *Worker) mail(ctx context.Context, companyID, id int64) error {
	err := pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		row, err := sqlc.New(tx).TakeMessageToMail(ctx, sqlc.TakeMessageToMailParams{ID: id, CompanyID: companyID})
		if errors.Is(err, pgx.ErrNoRows) { // it has arrived after all, or somebody else has it
			return nil
		}
		if err != nil {
			return err
		}
		var mail notifications.Email
		if err := json.Unmarshal([]byte(row.Instead), &mail); err != nil {
			return err
		}
		mail.CorrelationID = fmt.Sprintf("message-email-%d", id)
		if mail.To, err = w.addresses.UserEmail(ctx, row.UserID.Int64); errors.Is(err, pgx.ErrNoRows) { // they do not work here any more
			return nil
		} else if err != nil {
			return err
		}
		return w.email.EnqueueEmail(ctx, mail)
	})
	if err != nil {
		return fmt.Errorf("messaging: send message %d by email: %w", id, err)
	}
	return nil
}
