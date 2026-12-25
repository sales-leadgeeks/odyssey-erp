package connectors

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Errors of the actions on issues.
var (
	ErrIssueNotFound = errors.New("connectors: open payment issue not found")
	ErrIssueNote     = errors.New("connectors: what was done is not said")
)

func init() {
	shared.RegisterUserSafeMessage(ErrIssueNote, "Tulis apa yang sudah dilakukan / Say what has been done")
}

// PaymentIssue is something about a payment that waits for a person.
type PaymentIssue struct {
	ID         int64
	Kind       string
	Provider   string
	Reference  string
	SourceType string // of the document that is paid, or empty for a payment that was not started here
	SourceID   int64
	Details    string
	Since      time.Time
}

// PaymentIssues returns the open issues of a company, the oldest first and at most 500.
func (r *PGRepository) PaymentIssues(ctx context.Context, companyID int64) ([]PaymentIssue, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT i.id, i.issue_type, i.provider, i.provider_reference, COALESCE(p.source_type, ''), COALESCE(p.source_id, 0), COALESCE(i.details, ''), i.first_seen_at
		FROM payment_reconciliation_issues i LEFT JOIN payment_intents p ON p.id = i.payment_intent_id AND p.company_id = i.company_id
		WHERE i.company_id = $1 AND i.status = 'OPEN' ORDER BY i.first_seen_at, i.id LIMIT 500`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PaymentIssue])
}

// OpenPaymentIssue shows people something about a payment that was started here.
func (r *PGRepository) OpenPaymentIssue(ctx context.Context, companyID, intentID int64, kind, details string) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		input := PaymentIntentEventInput{CompanyID: companyID}
		if err := tx.QueryRow(ctx, `SELECT connection_id, COALESCE(provider_reference, ''), status FROM payment_intents WHERE id = $1 AND company_id = $2`, intentID, companyID).Scan(&input.ConnectionID, &input.ProviderReference, &input.EventType); err != nil {
			return fmt.Errorf("connectors: payment %d of the issue: %w", intentID, err)
		}
		return openPaymentIssue(ctx, tx, input, intentID, kind, details)
	})
}

// closeIssue closes an open issue of a company, and does the rest in the same transaction.
func (r *PGRepository) closeIssue(ctx context.Context, companyID, issueID, actorID int64, action, note string, then func(tx pgx.Tx, kind string, intentID int64) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var kind, reference string
		var intentID int64
		err := tx.QueryRow(ctx, `UPDATE payment_reconciliation_issues SET status = 'RESOLVED', resolved_at = NOW(), updated_at = NOW() WHERE id = $1 AND company_id = $2 AND status = 'OPEN'
			RETURNING issue_type, provider_reference, COALESCE(payment_intent_id, 0)`, issueID, companyID).Scan(&kind, &reference, &intentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrIssueNotFound
		}
		if err != nil {
			return err
		}
		if err := then(tx, kind, intentID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: "payment_issue", EntityID: strconv.FormatInt(issueID, 10),
			Meta: map[string]any{"kind": kind, "reference": reference, "note": note}})
	})
}

const parkedNews = ` WHERE company_id = $1 AND aggregate_type = 'PaymentIntent' AND aggregate_id = $2 AND event_type LIKE 'payment.%' AND published_at IS NULL AND publish_attempts >= 10`

// SettlePaymentIssue closes an issue that a person has dealt with. News that could not be booked are not tried again.
func (r *PGRepository) SettlePaymentIssue(ctx context.Context, companyID, issueID, actorID int64, note string) error {
	if note = shared.CleanText(strings.TrimSpace(note), 500); note == "" {
		return ErrIssueNote
	}
	return r.closeIssue(ctx, companyID, issueID, actorID, "settle", note, func(tx pgx.Tx, kind string, intentID int64) error {
		if kind != PaymentIssueNotBooked {
			return nil
		}
		_, err := tx.Exec(ctx, `UPDATE outbox_events SET published_at = NOW()`+parkedNews, companyID, intentID)
		return err
	})
}

// RetryPaymentIssue books the news of a payment again.
func (r *PGRepository) RetryPaymentIssue(ctx context.Context, companyID, issueID, actorID int64) error {
	return r.closeIssue(ctx, companyID, issueID, actorID, "retry", "", func(tx pgx.Tx, kind string, intentID int64) error {
		if kind != PaymentIssueNotBooked {
			return ErrIssueNotFound
		}
		_, err := tx.Exec(ctx, `UPDATE outbox_events SET publish_attempts = 0, next_attempt_at = NOW()`+parkedNews, companyID, intentID)
		return err
	})
}

// IssuesToAlert implements PaymentReconciliationStore.
func (r *PGRepository) IssuesToAlert(ctx context.Context) ([]PaymentReconciliationIssue, error) {
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO payment_reconciliation_issues AS i (company_id, connection_id, payment_intent_id, provider, provider_reference, issue_type, observed_status, details)
		SELECT DISTINCT ON (p.id) p.company_id, p.connection_id, p.id, c.provider, COALESCE(p.provider_reference, ''), 'NOT_BOOKED', e.event_type, COALESCE(e.last_error, '')
		FROM outbox_events e
		JOIN payment_intents p ON p.id = e.aggregate_id AND p.company_id = e.company_id
		JOIN connector_connections c ON c.id = p.connection_id
		WHERE e.aggregate_type = 'PaymentIntent' AND e.event_type LIKE 'payment.%' AND e.published_at IS NULL AND e.publish_attempts >= 10
		ORDER BY p.id, e.id
		ON CONFLICT (company_id, connection_id, provider_reference, issue_type)
		DO UPDATE SET status = 'OPEN', observed_status = EXCLUDED.observed_status, details = EXCLUDED.details, resolved_at = NULL, alerted_at = NULL, last_seen_at = NOW(), updated_at = NOW()
		WHERE i.status = 'RESOLVED' OR i.details IS DISTINCT FROM EXCLUDED.details`); err != nil {
		return nil, fmt.Errorf("connectors: news of payments that could not be booked: %w", err)
	}
	rows, err := r.pool.Query(ctx, `
		SELECT company_id, connection_id, COALESCE(payment_intent_id, 0), provider, provider_reference, issue_type, COALESCE(expected_status, ''), COALESCE(observed_status, ''), COALESCE(details, '')
		FROM payment_reconciliation_issues WHERE status = 'OPEN' AND alerted_at IS NULL ORDER BY id LIMIT 100`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PaymentReconciliationIssue])
}
