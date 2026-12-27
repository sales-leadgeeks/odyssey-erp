package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// maxOutboxAttempts mirrors the `attempts < 5` guard in ClaimOutboxCommand and
// the `attempts >= 5` guard in BuryLostCommands.
const maxOutboxAttempts = 5

// longestWait is how long a provider can ask to be left alone.
const longestWait = 30 * time.Minute

// LostCommand is what is said of a command during whose last attempt the program stopped.
const LostCommand = "the worker stopped while the command was carried out; it is not known whether the provider did it"

// ProviderRegistry resolves adapters by provider name.
type ProviderRegistry interface {
	GetAdapter(provider string) (ProviderAdapter, error)
}

// OutboxWorker polls and executes pending connector outbox commands.
type OutboxWorker struct {
	repo     OutboxRepository
	registry ProviderRegistry
	logger   *slog.Logger
	vault    *shared.Vault
	wanted   func(ctx context.Context, companyID, commandID int64) error
}

type OutboxWorkerOption func(*OutboxWorker)

// WithOutboxWorkerVault lets the worker take secrets out of what providers say.
func WithOutboxWorkerVault(vault *shared.Vault) OutboxWorkerOption {
	return func(worker *OutboxWorker) { worker.vault = vault }
}

// WithMessageCheck has the worker ask right before a message goes to a phone whether it may still do so. The answer is an error
// if not, a *MessageFailure with the reason. Without it no message is sent.
func WithMessageCheck(wanted func(ctx context.Context, companyID, commandID int64) error) OutboxWorkerOption {
	return func(worker *OutboxWorker) { worker.wanted = wanted }
}

func WithOutboxWorkerLogger(logger *slog.Logger) OutboxWorkerOption {
	return func(worker *OutboxWorker) {
		if logger != nil {
			worker.logger = logger
		}
	}
}

// NewOutboxWorker creates a new worker for external connector commands.
func NewOutboxWorker(repo OutboxRepository, registry ProviderRegistry, options ...OutboxWorkerOption) *OutboxWorker {
	worker := &OutboxWorker{
		repo:     repo,
		registry: registry,
		logger:   slog.Default(),
	}
	for _, option := range options {
		if option != nil {
			option(worker)
		}
	}
	return worker
}

// ProcessPending polls the database and dispatches commands to the appropriate provider adapter.
//
// Delivery semantics: every command is claimed (CAS that bumps attempts and
// leases the row for 10 minutes) before the adapter runs, so overlapping
// sweeps never execute the same command concurrently. External execution is
// still at-least-once: a crash after the adapter call and before the
// completed update re-executes the command once the lease expires. Making the
// external effect idempotent relies on provider idempotency keys derived from
// the command's correlation_id. A worker that crashes repeatedly consumes an
// attempt per claim, and exhausted commands are dead-lettered here.
func (w *OutboxWorker) ProcessPending(ctx context.Context, limit int32) error {
	lost, err := w.repo.DeadLetterExhaustedOutboxCommands(ctx)
	if err != nil {
		return fmt.Errorf("failed to dead-letter exhausted connector outbox commands: %w", err)
	}
	for _, cmd := range lost {
		w.logger.Error("connector outbox command was lost", slog.Int64("outbox_id", cmd.ID), slog.String("command_type", cmd.CommandType))
		w.refundFailed(ctx, &cmd, errors.New(LostCommand))
	}

	commands, err := w.repo.GetPendingOutboxCommands(ctx, limit)
	if err != nil {
		return fmt.Errorf("failed to fetch pending connector outbox commands: %w", err)
	}

	var claimErr error
	for _, cmd := range commands {
		if err := w.processCommand(ctx, &cmd); err != nil && claimErr == nil {
			claimErr = err
		}
	}

	return claimErr
}

// processCommand claims and executes one command. It returns an error only
// when the claim itself failed for a reason other than "not claimable"; the
// command then stays unclaimed for a later sweep. Execution failures are
// recorded on the command row, not returned.
func (w *OutboxWorker) processCommand(ctx context.Context, pending *OutboxCommand) error {
	claimed, err := w.repo.ClaimOutboxCommand(ctx, pending.CompanyID, pending.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Another run owns the command, it is not due yet, or it is exhausted.
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to claim connector outbox command %d: %w", pending.ID, err)
	}
	sqlCmd := &claimed

	connRec, err := w.repo.GetConnection(ctx, sqlCmd.CompanyID, sqlCmd.ConnectionID)
	if err != nil {
		w.markFailure(ctx, sqlCmd, fmt.Errorf("connection not found: %w", err))
		return nil
	}

	adapter, err := w.registry.GetAdapter(connRec.Provider)
	if err != nil {
		w.markFailure(ctx, sqlCmd, fmt.Errorf("provider adapter not found: %w", err))
		return nil
	}

	conn := &Connection{
		ID:        connRec.ID,
		CompanyID: connRec.CompanyID,
		Provider:  connRec.Provider,
		Type:      connRec.Type,
		Name:      connRec.Name,
		SecretRef: connRec.SecretRef,
		Status:    ConnectionStatus(connRec.Status),
	}

	asked := sqlCmd.Payload
	if err = w.mayStillGo(ctx, sqlCmd); err == nil {
		err = adapter.ExecuteCommand(ctx, conn, sqlCmd)
	}
	answer := sqlCmd.Payload
	sqlCmd.Payload = asked
	if err != nil {
		w.markFailure(ctx, sqlCmd, withoutSecretsIn(w.vault, conn, err))
		return nil
	}
	answer = []byte(withoutSecrets(w.vault, conn, string(answer)))
	if bytes.Equal(asked, answer) || !json.Valid(answer) || bytes.Contains(answer, []byte(`\u0000`)) {
		answer = nil // it said nothing, or nothing that can be stored
	}

	if refundRepo, ok := w.repo.(PaymentRefundStateRepository); ok && sqlCmd.CommandType == "payment.refund" {
		if refundKey := refundKeyFromPayload(sqlCmd.Payload); refundKey != "" {
			if err := refundRepo.MarkPaymentRefundProcessing(ctx, sqlCmd.CompanyID, sqlCmd.ConnectionID, refundKey); err != nil {
				w.logger.Error("connector refund dispatch state update failed", slog.Int64("outbox_id", sqlCmd.ID), slog.Any("error", err))
			}
		}
	}
	if err := w.repo.UpdateOutboxCommandState(ctx, OutboxCommandStateUpdate{CompanyID: sqlCmd.CompanyID, ID: sqlCmd.ID, State: "completed", NextAttempt: time.Now(), Answer: answer}); err != nil {
		w.logger.Error("connector outbox completion update failed", slog.Int64("outbox_id", sqlCmd.ID), slog.Any("error", err))
	}
	return nil
}

// mayStillGo asks about a message. One that may have been sent before is not sent in any case.
func (w *OutboxWorker) mayStillGo(ctx context.Context, cmd *OutboxCommand) error {
	if cmd.CommandType != SendMessage || cmd.Uncertain {
		return nil
	}
	if w.wanted == nil {
		return &MessageFailure{Reason: ReasonOff, Said: "this program sends no messages"}
	}
	err := w.wanted(ctx, cmd.CompanyID, cmd.ID)
	var failure *MessageFailure
	if err != nil && !errors.As(err, &failure) {
		w.logger.Error("ask whether a message may still go", slog.Int64("outbox_id", cmd.ID), slog.Any("error", err))
		return &MessageFailure{Reason: ReasonServer, Said: "it could not be asked whether the message may still go", Again: time.Minute}
	}
	return err
}

func (w *OutboxWorker) markFailure(ctx context.Context, sqlCmd *OutboxCommand, execErr error) {
	// The claim already incremented attempts; UpdateOutboxCommandState no
	// longer does, so the claimed value is the attempt count.
	attempts := sqlCmd.Attempts
	var nextState string
	var nextAttempt time.Time
	var answer []byte
	var message *MessageFailure
	isMessage := errors.As(execErr, &message)

	switch {
	case isMessage && (message.Again == 0 || attempts >= maxOutboxAttempts):
		// Whoever has sent it goes another way, so that nobody has to look.
		nextState, nextAttempt, answer = "failed", time.Now(), message.Answer()
	case attempts >= maxOutboxAttempts:
		nextState = "dead_letter"
		nextAttempt = time.Now()
	default:
		nextState = "pending"
		// Exponential backoff
		backoffDuration := time.Duration(1<<attempts) * time.Minute
		if isMessage {
			backoffDuration = max(backoffDuration, min(message.Again, longestWait))
		}
		nextAttempt = time.Now().Add(backoffDuration)
	}

	if err := w.repo.UpdateOutboxCommandState(ctx, OutboxCommandStateUpdate{CompanyID: sqlCmd.CompanyID, ID: sqlCmd.ID, State: nextState, NextAttempt: nextAttempt, Problem: shared.CleanText(execErr.Error(), 2000), Unclear: !errors.Is(execErr, ErrRefused), Answer: answer}); err != nil {
		w.logger.Error("connector outbox failure update failed", slog.Int64("outbox_id", sqlCmd.ID), slog.Any("error", err))
		return
	}
	if nextState != "dead_letter" {
		return
	}
	if deadLetterWriter, ok := w.repo.(ConnectorDeadLetterWriter); ok {
		if err := deadLetterWriter.RecordConnectorDeadLetter(ctx, *sqlCmd, execErr); err != nil {
			w.logger.Error("connector dead-letter record failed", slog.Int64("outbox_id", sqlCmd.ID), slog.Any("error", err))
		}
	}
	w.refundFailed(ctx, sqlCmd, execErr)
}

// refundFailed tells the payment, if the command was a refund. A refusal counts only if no earlier attempt may have worked.
func (w *OutboxWorker) refundFailed(ctx context.Context, sqlCmd *OutboxCommand, execErr error) {
	if sqlCmd.Uncertain && errors.Is(execErr, ErrRefused) {
		execErr = errors.New(execErr.Error())
	}
	if refundRepo, ok := w.repo.(PaymentRefundStateRepository); ok && sqlCmd.CommandType == "payment.refund" {
		if refundKey := refundKeyFromPayload(sqlCmd.Payload); refundKey != "" {
			if err := refundRepo.MarkPaymentRefundFailed(ctx, sqlCmd.CompanyID, sqlCmd.ConnectionID, refundKey, execErr); err != nil {
				w.logger.Error("connector refund dead-letter state update failed", slog.Int64("outbox_id", sqlCmd.ID), slog.Any("error", err))
			}
		}
	}
}

func refundKeyFromPayload(payload []byte) string {
	var value struct {
		RefundKey string `json:"refund_key"`
	}
	if json.Unmarshal(payload, &value) != nil {
		return ""
	}
	return value.RefundKey
}
