package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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
	if !chosen && kind != Code && !notifications.Private(kind) {
		row = w.choices[""]
	}
	var t connectors.MessageTemplate
	if row.Content == nil || json.Unmarshal(row.Content, &t) != nil {
		return t, false
	}
	return t, unfit(t, kind == Code, base) == ""
}

// to finds the number of somebody, and the connections through which a kind can go there.
func (s *Sender) to(ctx context.Context, userID, companyID int64, kind string) (string, []way, error) {
	number, err := s.queries.UserNumber(ctx, userID)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && !number.Number.Valid:
		return "", nil, notifications.ErrNoNumber
	case err != nil:
		return "", nil, fmt.Errorf("messaging: read the number: %w", err)
	case number.StoppedAt.Valid:
		return "", nil, notifications.ErrNoWay
	}
	found, err := ways(ctx, s.queries, userID, companyID)
	if err != nil {
		return "", nil, err
	}
	found = slices.DeleteFunc(found, func(w way) bool { _, ok := w.template(kind, s.base); return !ok })
	if len(found) == 0 {
		return "", nil, notifications.ErrNoWay
	}
	return number.Number.String, found, nil
}

// Way implements notifications.MessagingEnqueuer.
func (s *Sender) Way(ctx context.Context, recipientID, companyID int64, kind string) error {
	_, _, err := s.to(ctx, recipientID, companyID, kind)
	return err
}

// StillWanted is asked right before a message goes: see connectors.WithMessageCheck.
func (s *Sender) StillWanted(ctx context.Context, companyID, commandID int64) error {
	reason, err := s.queries.MessageStillWanted(ctx, sqlc.MessageStillWantedParams{ID: commandID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) { // the message went with whoever was to get it
		reason, err = connectors.ReasonWithdrawn, nil
	}
	if err != nil {
		return fmt.Errorf("messaging: ask whether a message is still wanted: %w", err)
	}
	if reason != "" {
		return &connectors.MessageFailure{Reason: reason, Said: "not sent: " + reason}
	}
	return nil
}

// EnqueueMessage implements notifications.MessagingEnqueuer.
func (s *Sender) EnqueueMessage(ctx context.Context, msg notifications.OutboundMessage) error {
	number, found, err := s.to(ctx, msg.RecipientID, msg.CompanyID, msg.Kind)
	if err != nil {
		return err
	}
	for _, w := range found {
		t, _ := w.template(msg.Kind, s.base)
		out := connectors.PhoneMessage{To: number, Template: t.Name, Language: t.Language}
		out.Values, out.Button = fill(t, s.base, msg)
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			return enqueue(ctx, sqlc.New(tx), w, msg.RecipientID, msg.Kind, msg.DedupeKey, out, instead{msg.Instead, msg.OrNothing})
		})
		if !errors.Is(err, errFull) {
			return err
		}
	}
	return notifications.ErrNoWay
}

// instead is what goes by email if a message fails, and if it is not to be sent any more.
type instead struct {
	Failed    *notifications.Email `json:"failed,omitempty"`
	OrNothing *notifications.Email `json:"or_nothing,omitempty"`
}

// errFull is returned when a connection has sent as many messages in the month as the company wants.
var errFull = errors.New("messaging: the limit of the month is reached")

// enqueue stores a message and the command that sends it. If it was stored before, nothing happens. It has to be called in a
// transaction, which ends with errFull if it is one too many.
func enqueue(ctx context.Context, q *sqlc.Queries, w way, userID int64, kind, key string, out connectors.PhoneMessage, otherwise instead) error {
	var mail []byte
	if otherwise.Failed != nil { // which has everything that the other one has
		mail, _ = json.Marshal(otherwise)
	}
	id, err := q.InsertPhoneMessage(ctx, sqlc.InsertPhoneMessageParams{Kind: kind, UserID: who(userID), DedupeKey: key, NumberShown: masked(out.To), NumberHash: connectors.NumberHash(out.To), Template: out.Template, Language: out.Language, Instead: mail, ConnectionID: w.connection, CompanyID: w.company})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("messaging: store the message: %w", err)
	}
	// One after the other from here on, so that each sees those before it.
	settings, err := q.LockMessagingSettings(ctx, sqlc.LockMessagingSettingsParams{ConnectionID: w.connection, CompanyID: w.company})
	if err != nil {
		return fmt.Errorf("messaging: read the limit: %w", err)
	}
	used, err := q.MessagesThisMonth(ctx, sqlc.MessagesThisMonthParams{ConnectionID: w.connection, CompanyID: w.company, MonthStart: thisMonth()})
	if err != nil {
		return fmt.Errorf("messaging: count the messages: %w", err)
	}
	if used > int64(settings.MonthLimit) {
		return errFull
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
