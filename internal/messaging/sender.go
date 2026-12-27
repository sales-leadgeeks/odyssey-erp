package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Sender sends messages to people. It implements notifications.MessagingEnqueuer.
type Sender struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	base    string
}

// NewSender returns a sender. baseURL is the address of this program on the internet, to which messages lead.
func NewSender(pool *pgxpool.Pool, baseURL string) *Sender {
	return &Sender{pool: pool, queries: sqlc.New(pool), base: strings.TrimRight(baseURL, "/")}
}

var _ notifications.MessagingEnqueuer = (*Sender)(nil)

// way is a connection that can send now, and what it sends in which way.
type way struct {
	company, connection int64
	name                string
	choices             map[string]sqlc.SendersForUserRow
}

// ways returns the connections of the companies in which somebody works, or of one of them.
func ways(ctx context.Context, q *sqlc.Queries, userID, companyID int64) ([]way, error) {
	rows, err := q.SendersForUser(ctx, sqlc.SendersForUserParams{MonthStart: thisMonth(), CompanyID: companyID, UserID: userID})
	if err != nil {
		return nil, fmt.Errorf("messaging: look for a way: %w", err)
	}
	var found []way
	for _, row := range rows {
		if row.Used >= int64(row.MonthLimit) {
			continue
		}
		if len(found) == 0 || found[len(found)-1].connection != row.ConnectionID {
			found = append(found, way{row.CompanyID, row.ConnectionID, row.Company, map[string]sqlc.SendersForUserRow{}})
		}
		found[len(found)-1].choices[row.Kind] = row
	}
	return found, nil
}

// template returns the text for a kind, if there is one that can be used.
func (w way) template(kind, base string) (connectors.MessageTemplate, bool) {
	row, chosen := w.choices[kind]
	if !chosen && kind != Code {
		row = w.choices[""]
	}
	var t connectors.MessageTemplate
	if row.Content == nil || json.Unmarshal(row.Content, &t) != nil {
		return t, false
	}
	return t, unfit(t, kind == Code, base) == ""
}

// EnqueueMessage implements notifications.MessagingEnqueuer.
func (s *Sender) EnqueueMessage(ctx context.Context, msg notifications.OutboundMessage) error {
	number, err := s.queries.UserNumber(ctx, msg.RecipientID)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && (!number.ProvedAt.Valid || number.StoppedAt.Valid) {
		return notifications.ErrNoWay
	}
	if err != nil {
		return fmt.Errorf("messaging: read the number: %w", err)
	}
	found, err := ways(ctx, s.queries, msg.RecipientID, msg.CompanyID)
	if err != nil {
		return err
	}
	for _, w := range found {
		t, ok := w.template(msg.Kind, s.base)
		if !ok {
			continue
		}
		out := connectors.PhoneMessage{To: number.Number, Template: t.Name, Language: t.Language}
		out.Values, out.Button = fill(t, s.base, msg)
		return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			return enqueue(ctx, sqlc.New(tx), w, msg.RecipientID, msg.Kind, msg.DedupeKey, out, msg.Instead)
		})
	}
	return notifications.ErrNoWay
}

// enqueue stores a message and the command that sends it. If it was stored before, nothing happens.
func enqueue(ctx context.Context, q *sqlc.Queries, w way, userID int64, kind, key string, out connectors.PhoneMessage, instead *notifications.Email) error {
	var mail []byte
	if instead != nil {
		mail, _ = json.Marshal(notifications.Email{Subject: instead.Subject, Body: instead.Body})
	}
	id, err := q.InsertPhoneMessage(ctx, sqlc.InsertPhoneMessageParams{Kind: kind, UserID: who(userID), DedupeKey: key, NumberShown: masked(out.To), Template: out.Template, Language: out.Language, Instead: mail, ConnectionID: w.connection, CompanyID: w.company})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("messaging: store the message: %w", err)
	}
	out.Message = id
	payload, err := json.Marshal(out)
	if err != nil {
		return err
	}
	command, err := q.EnqueueOutboxCommand(ctx, sqlc.EnqueueOutboxCommandParams{CompanyID: w.company, ConnectionID: w.connection, CommandType: connectors.SendMessage, CorrelationID: fmt.Sprintf("message-%d", id), Payload: payload})
	if err != nil {
		return fmt.Errorf("messaging: store the command: %w", err)
	}
	return q.PhoneMessageCommand(ctx, sqlc.PhoneMessageCommandParams{CommandID: who(command.ID), ID: id, CompanyID: w.company})
}
