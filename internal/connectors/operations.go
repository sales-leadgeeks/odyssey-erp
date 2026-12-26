package connectors

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// ErrNothingToDo is returned when what somebody has pressed a button for has changed since.
var ErrNothingToDo = errors.New("connectors: it has changed since")

func init() {
	shared.RegisterUserSafeMessage(ErrNothingToDo, "Sudah berubah; tidak ada yang dilakukan / It has changed already; nothing was done")
}

// Operations is what people do to keep connections working, and what the worker does when they do not look.
type Operations struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	service *Service
	logger  *slog.Logger
}

// NewOperations returns the operations on the connections of a service.
func NewOperations(pool *pgxpool.Pool, service *Service, logger *slog.Logger) *Operations {
	return &Operations{pool: pool, queries: sqlc.New(pool), service: service, logger: logger}
}

// ConnectionDetail is everything about one connection.
type ConnectionDetail struct {
	Connection Connection
	Commands   []sqlc.ConnectionCommandsRow
	Notices    []sqlc.ConnectionNoticesRow
	Mappings   []sqlc.ConnectionMappingsRow
}

// Detail returns a connection with its latest traffic. search is for a mapping: our code, or the number of the provider.
func (o *Operations) Detail(ctx context.Context, companyID, connectionID int64, search string) (d ConnectionDetail, err error) {
	if d.Connection, err = o.service.repo.GetConnection(ctx, companyID, connectionID); err != nil {
		return d, err
	}
	if d.Commands, err = o.queries.ConnectionCommands(ctx, sqlc.ConnectionCommandsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
		return d, err
	}
	if d.Notices, err = o.queries.ConnectionNotices(ctx, sqlc.ConnectionNoticesParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
		return d, err
	}
	d.Mappings, err = o.queries.ConnectionMappings(ctx, sqlc.ConnectionMappingsParams{ConnectionID: connectionID, CompanyID: companyID, Search: strings.TrimSpace(search)})
	return d, err
}

// Test asks the provider. The answer is kept if the connection is in use, and returned if something is wrong.
func (o *Operations) Test(ctx context.Context, companyID, connectionID int64) (problem string, err error) {
	conn, err := o.service.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return "", err
	}
	health, problem, err := o.service.probe(ctx, conn)
	if err != nil || conn.Status == StatusDisabled {
		return problem, err
	}
	_, err = o.note(ctx, conn, health, problem, true)
	return problem, err
}

// note stores what a provider has said about a connection with the secret that it has here. If somebody has switched it off
// or replaced the secret meanwhile, that stands, and found is false.
func (o *Operations) note(ctx context.Context, conn Connection, health ConnectionStatus, problem string, atOnce bool) (found bool, err error) {
	ctx = context.WithoutCancel(ctx)
	err = pgx.BeginFunc(ctx, o.pool, func(tx pgx.Tx) error {
		row, err := o.queries.WithTx(tx).NoteConnectionCheck(ctx, sqlc.NoteConnectionCheckParams{Problem: shared.CleanText(problem, 1000), Status: string(health), AtOnce: atOnce, ID: conn.ID, CompanyID: conn.CompanyID, SecretRef: conn.SecretRef})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if found = err == nil; !found || row.Status == string(conn.Status) {
			return err
		}
		return auditConnection(ctx, tx, mapConnection(row), "status", map[string]any{"status": row.Status, "problem": shared.CleanText(problem, 300)})
	})
	return found, err
}

// ReplaceSecret gives a connection another secret, if the provider takes it. refusal is what the provider says otherwise;
// anyway stores it nevertheless, for a provider that is down.
func (o *Operations) ReplaceSecret(ctx context.Context, companyID, connectionID int64, secret string, anyway bool) (refusal string, err error) {
	if secret = strings.TrimSpace(secret); secret == "" || len(secret) > maxConnectionSecretBytes {
		return "", shared.NewValidationError("", "Isi rahasianya / Enter the secret")
	}
	if o.service.vault == nil {
		return "", errors.New("connectors: credential vault is unavailable")
	}
	conn, err := o.service.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return "", err
	}
	if conn.SecretRef, err = o.service.vault.EncryptSecure(secret); err != nil {
		return "", err
	}
	health, problem, err := o.service.probe(ctx, conn)
	if err != nil || problem != "" && !anyway {
		return problem, err
	}
	err = pgx.BeginFunc(ctx, o.pool, func(tx pgx.Tx) error {
		row, err := o.queries.WithTx(tx).ReplaceConnectionSecret(ctx, sqlc.ReplaceConnectionSecretParams{SecretRef: conn.SecretRef, ID: connectionID, CompanyID: companyID})
		if err != nil {
			return err
		}
		conn = mapConnection(row)
		return auditConnection(ctx, tx, conn, "secret", map[string]any{"refused": problem != ""})
	})
	if err != nil || conn.Status == StatusDisabled {
		return problem, err
	}
	_, err = o.note(ctx, conn, health, problem, true)
	return problem, err
}

// act does something to one record and notes who did it. do returns what it was done to.
func (o *Operations) act(ctx context.Context, companyID, actorID int64, action, entity string, id int64, do func(tx pgx.Tx, q *sqlc.Queries) (map[string]any, error)) error {
	return pgx.BeginFunc(ctx, o.pool, func(tx pgx.Tx) error {
		meta, err := do(tx, o.queries.WithTx(tx))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNothingToDo
		}
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
	})
}

// SendAgain gives a command that was not carried out another five attempts, under the same key. A refund that the provider
// has refused is asked for again where the payment is: another one may have been made since.
func (o *Operations) SendAgain(ctx context.Context, companyID, actorID, connectionID, commandID int64) error {
	conn, err := o.service.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return err
	}
	if conn.Status == StatusDisabled {
		return ErrConnectionDisabled
	}
	return o.act(ctx, companyID, actorID, "repeat", "connector_command", commandID, func(_ pgx.Tx, q *sqlc.Queries) (map[string]any, error) {
		row, err := q.SendCommandAgain(ctx, sqlc.SendCommandAgainParams{ID: commandID, ConnectionID: connectionID, CompanyID: companyID})
		return map[string]any{"command": row.CommandType, "reference": row.CorrelationID}, err
	})
}

// GiveUp closes a command that was not carried out and need not be any more. The amount of a refund can be refunded again.
func (o *Operations) GiveUp(ctx context.Context, companyID, actorID, connectionID, commandID int64) error {
	return o.act(ctx, companyID, actorID, "close", "connector_command", commandID, func(tx pgx.Tx, q *sqlc.Queries) (map[string]any, error) {
		// The payment before the command, as where a refund is asked for.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM payment_intents i WHERE i.company_id = $2 AND i.id = (SELECT r.payment_intent_id FROM connector_outbox_commands o JOIN payment_refunds r ON r.provider_reference = o.payload->>'refund_key'
			JOIN payment_intents p ON p.id = r.payment_intent_id AND p.company_id = o.company_id AND p.connection_id = o.connection_id WHERE o.id = $1 AND o.company_id = $2 AND o.command_type = 'payment.refund') FOR UPDATE`, commandID, companyID); err != nil {
			return nil, err
		}
		row, err := q.GiveUpCommand(ctx, sqlc.GiveUpCommandParams{ID: commandID, ConnectionID: connectionID, CompanyID: companyID})
		if err == nil && row.RefundKey != "" {
			err = refundNotMade(ctx, tx, companyID, connectionID, row.RefundKey)
		}
		return map[string]any{"command": row.CommandType, "reference": row.CorrelationID}, err
	})
}

// MappedKind is a kind of record that a marketplace knows under numbers of its own.
type MappedKind struct{ Kind, Label string }

// MappedKinds are those that people say themselves. Orders are mapped when they come.
var MappedKinds = []MappedKind{
	{"product", "Produk (SKU) / Product (SKU)"},
	{"customer", "Pelanggan / Customer"},
	{"warehouse", "Gudang / Warehouse"},
}

// Map says under which number a provider knows a record, which is named by its code.
func (o *Operations) Map(ctx context.Context, companyID, actorID, connectionID int64, kind, code, remoteID string) error {
	code, remoteID = strings.TrimSpace(code), strings.TrimSpace(remoteID)
	if !slices.ContainsFunc(MappedKinds, func(k MappedKind) bool { return k.Kind == kind }) || code == "" || remoteID == "" || len(remoteID) > 255 {
		return shared.NewValidationError("", "Isi jenis, kode dan nomor pada penyedia / Enter the kind, the code and the number at the provider")
	}
	conn, err := o.service.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return err
	}
	if entry, _ := LookupCatalog(conn.Provider); entry.Type != MarketplaceType {
		return ErrNothingToDo
	}
	record, err := o.queries.RecordToMap(ctx, sqlc.RecordToMapParams{Kind: kind, Code: code, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) {
		return shared.NewValidationError("", "Kode ini tidak ditemukan / This code was not found")
	}
	if err != nil {
		return err
	}
	err = pgx.BeginFunc(ctx, o.pool, func(tx pgx.Tx) error {
		id, err := o.queries.WithTx(tx).MapRecord(ctx, sqlc.MapRecordParams{Kind: kind, RecordID: record, RemoteID: remoteID, ConnectionID: connectionID, CompanyID: companyID})
		if err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "create", Entity: "connector_mapping", EntityID: strconv.FormatInt(id, 10),
			Meta: map[string]any{"connection": connectionID, "kind": kind, "record": record, "remote": remoteID}})
	})
	if refused := (*pgconn.PgError)(nil); errors.As(err, &refused) && refused.Code == "23505" {
		return shared.NewValidationError("", "Catatan atau nomor ini sudah dipetakan; hapus dulu yang lama / This record or number is mapped already; remove the old one first")
	}
	return err
}

// Unmap removes a mapping. That of an order stays, so that it does not come twice.
func (o *Operations) Unmap(ctx context.Context, companyID, actorID, connectionID, mappingID int64) error {
	return o.act(ctx, companyID, actorID, "remove", "connector_mapping", mappingID, func(_ pgx.Tx, q *sqlc.Queries) (map[string]any, error) {
		row, err := q.UnmapRecord(ctx, sqlc.UnmapRecordParams{ID: mappingID, ConnectionID: connectionID, CompanyID: companyID})
		return map[string]any{"connection": connectionID, "kind": row.LocalEntityType, "record": row.LocalEntityID, "remote": row.RemoteEntityID}, err
	})
}

// Parked returns the news between modules of a company that nobody could handle.
func (o *Operations) Parked(ctx context.Context, companyID int64) ([]sqlc.ParkedEventsRow, error) {
	return o.queries.ParkedEvents(ctx, companyID)
}

// HandleAgain gives news another ten attempts.
func (o *Operations) HandleAgain(ctx context.Context, companyID, actorID, eventID int64) error {
	return o.act(ctx, companyID, actorID, "repeat", "outbox_event", eventID, func(_ pgx.Tx, q *sqlc.Queries) (map[string]any, error) {
		row, err := q.HandleEventAgain(ctx, sqlc.HandleEventAgainParams{ID: eventID, CompanyID: companyID})
		return map[string]any{"event": row.EventType, "of": row.AggregateType, "id": row.AggregateID}, err
	})
}

// Leave closes news that need not be handled any more.
func (o *Operations) Leave(ctx context.Context, companyID, actorID, eventID int64) error {
	return o.act(ctx, companyID, actorID, "close", "outbox_event", eventID, func(_ pgx.Tx, q *sqlc.Queries) (map[string]any, error) {
		row, err := q.LeaveEvent(ctx, sqlc.LeaveEventParams{ID: eventID, CompanyID: companyID})
		return map[string]any{"event": row.EventType, "of": row.AggregateType, "id": row.AggregateID}, err
	})
}

// OperatorAlerts tells people who can do something about it.
type OperatorAlerts interface {
	// ConnectionFails is called when a provider has failed or refused a connection twice in a row.
	ConnectionFails(ctx context.Context, conn Connection, since time.Time, problem string) error
	// EventsParked is called when there are more news that nobody could handle.
	EventsParked(ctx context.Context, companyID int64, events []int64, eventType string) error
}

// DeadLetterAuditor is the part of the reconciliation that Caretaker does with the rest.
type DeadLetterAuditor interface {
	AuditDeadLetters(ctx context.Context, limit int) (int, error)
}

// Caretaker looks for what has stopped, every five minutes.
type Caretaker struct {
	operations *Operations
	letters    DeadLetterAuditor
	alerts     OperatorAlerts
	also       func(ctx context.Context) error
}

// Also has it look at something of another module.
func (c *Caretaker) Also(look func(ctx context.Context) error) { c.also = look }

// NewCaretaker returns a caretaker.
func NewCaretaker(operations *Operations, letters DeadLetterAuditor, alerts OperatorAlerts) *Caretaker {
	return &Caretaker{operations: operations, letters: letters, alerts: alerts}
}

// AuditDeadLetters tells about commands and news that have stopped, and asks the providers of connections that are due.
func (c *Caretaker) AuditDeadLetters(ctx context.Context, limit int) (int, error) {
	count, err := c.letters.AuditDeadLetters(ctx, limit)
	if _, tidy := c.operations.pool.Exec(ctx, `DELETE FROM notices_told WHERE told_at < NOW() - INTERVAL '400 days'`); tidy != nil {
		err = errors.Join(err, tidy)
	}
	if c.also != nil {
		err = errors.Join(err, c.also(ctx))
	}
	return count, errors.Join(err, c.parked(ctx), c.CheckConnections(ctx))
}

func (c *Caretaker) parked(ctx context.Context) error {
	companies, err := c.operations.queries.ParkedEventsToTell(ctx)
	if err != nil {
		return fmt.Errorf("connectors: look for parked events: %w", err)
	}
	var failures []error
	for _, of := range companies {
		err := c.alerts.EventsParked(ctx, of.CompanyID, of.Ids, of.EventType)
		if err == nil {
			err = c.operations.queries.ParkedEventsTold(ctx, sqlc.ParkedEventsToldParams{CompanyID: of.CompanyID, Ids: of.Ids})
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// CheckConnections asks the providers whether the connections still work, and tells people about those that do not. After the
// second failure in a row a connection is not healthy any more, whether or not anybody could be told; when it works again
// it is healthy by itself.
func (c *Caretaker) CheckConnections(ctx context.Context) error {
	q := c.operations.queries
	rows, err := q.ConnectionsToCheck(ctx)
	if err != nil {
		return fmt.Errorf("connectors: look for connections to check: %w", err)
	}
	var failures []error
	for _, row := range rows {
		conn := mapConnection(row)
		health, problem, err := c.operations.service.probe(ctx, conn)
		if ctx.Err() != nil {
			return errors.Join(append(failures, ctx.Err())...)
		}
		if err != nil { // no adapter in this program
			c.operations.logger.WarnContext(ctx, "connection cannot be checked", slog.Int64("connection_id", conn.ID), slog.Any("error", err))
			err = q.PostponeConnectionCheck(ctx, sqlc.PostponeConnectionCheckParams{ID: conn.ID, CompanyID: conn.CompanyID})
		} else {
			_, err = c.operations.note(ctx, conn, health, problem, false)
		}
		failures = append(failures, err)
	}
	if rows, err = q.ConnectionsToTellAbout(ctx); err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, row := range rows {
		err := c.alerts.ConnectionFails(ctx, mapConnection(row), row.FailingSince.Time, row.LastError.String)
		if err == nil {
			err = q.ConnectionTold(ctx, sqlc.ConnectionToldParams{ID: row.ID, CompanyID: row.CompanyID})
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
