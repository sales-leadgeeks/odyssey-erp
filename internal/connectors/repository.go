package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// PGRepository maps connector persistence rows to connector domain values.
type PGRepository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	outbox  *outbox.Repository
}

func NewRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool, queries: sqlc.New(pool), outbox: outbox.NewRepository(pool)}
}

func (r *PGRepository) ListConnections(ctx context.Context, companyID int64) ([]Connection, error) {
	rows, err := r.queries.ListConnections(ctx, companyID)
	if err != nil {
		return nil, err
	}
	connections := make([]Connection, len(rows))
	for i, row := range rows {
		connections[i] = mapConnection(row)
	}
	return connections, nil
}

// CreateConnection stores a connection.
func (r *PGRepository) CreateConnection(ctx context.Context, input ConnectionCreateInput) (conn Connection, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		row, err := sqlc.New(tx).CreateConnection(ctx, sqlc.CreateConnectionParams{
			CompanyID:   input.CompanyID,
			Provider:    input.Provider,
			Type:        input.Type,
			Name:        input.Name,
			SecretRef:   input.SecretRef,
			Status:      string(StatusDisabled),
			TokenExpiry: optionalTimestamp(input.TokenExpiry),
		})
		if err != nil {
			return err
		}
		conn = mapConnection(row)
		return auditConnection(ctx, tx, conn, "create", nil)
	})
	return conn, err
}

// auditConnection notes what the person whose request this is did with a connection. The worker has no session.
func auditConnection(ctx context.Context, tx pgx.Tx, conn Connection, action string, meta map[string]any) error {
	who, ok := shared.IdentityFromContext(ctx)
	if !ok {
		return nil
	}
	if meta == nil {
		meta = map[string]any{}
	}
	meta["provider"], meta["name"] = conn.Provider, conn.Name
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: conn.CompanyID, ActorID: who.UserID, Action: action, Entity: "connection", EntityID: strconv.FormatInt(conn.ID, 10), Meta: meta})
}

func (r *PGRepository) GetConnection(ctx context.Context, companyID, connectionID int64) (Connection, error) {
	row, err := r.queries.GetConnection(ctx, sqlc.GetConnectionParams{ID: connectionID, CompanyID: companyID})
	if err != nil {
		return Connection{}, err
	}
	return mapConnection(row), nil
}

// UpdateConnectionStatus stores how a connection is, after somebody has changed or tested it.
func (r *PGRepository) UpdateConnectionStatus(ctx context.Context, companyID, connectionID int64, status ConnectionStatus, problem string) (conn Connection, err error) {
	// The provider may have taken long enough for somebody to go away.
	ctx = context.WithoutCancel(ctx)
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		row, err := sqlc.New(tx).UpdateConnectionStatus(ctx, sqlc.UpdateConnectionStatusParams{
			ID:        connectionID,
			CompanyID: companyID,
			Status:    string(status),
			LastError: optionalText(shared.CleanText(problem, 1000)),
		})
		if err != nil {
			return err
		}
		conn = mapConnection(row)
		return auditConnection(ctx, tx, conn, "status", map[string]any{"status": status, "problem": shared.CleanText(problem, 300)})
	})
	return conn, err
}

func (r *PGRepository) CreatePaymentIntent(ctx context.Context, input PaymentIntentInput) (int64, error) {
	row, err := r.queries.CreatePaymentIntent(ctx, sqlc.CreatePaymentIntentParams{
		CompanyID:         input.CompanyID,
		ConnectionID:      input.ConnectionID,
		SourceType:        input.SourceType,
		SourceID:          input.SourceID,
		Amount:            numericOf(input.Amount),
		Currency:          input.Currency,
		Status:            input.Status,
		ProviderReference: optionalText(input.ProviderReference),
		CheckoutUrl:       optionalText(input.CheckoutURL),
	})
	return row.ID, err
}

func (r *PGRepository) GetPaymentIntentByProviderReference(ctx context.Context, companyID, connectionID int64, providerReference string) (PaymentIntent, error) {
	row, err := r.queries.GetPaymentIntentByProviderRef(ctx, sqlc.GetPaymentIntentByProviderRefParams{
		CompanyID:         companyID,
		ConnectionID:      connectionID,
		ProviderReference: optionalText(providerReference),
	})
	if err != nil {
		return PaymentIntent{}, err
	}
	return mapPaymentIntent(row), nil
}

// ConnectionForUser returns a connection to a provider that is not disabled, of a company
// in which a user works.
func (r *PGRepository) ConnectionForUser(ctx context.Context, userID int64, provider string) (companyID, connectionID int64, err error) {
	err = r.pool.QueryRow(ctx, `
		SELECT c.company_id, c.id FROM connector_connections c
		WHERE c.provider = $2 AND c.status <> 'disabled' AND EXISTS (
			SELECT 1 FROM rbac_user_role_assignments a
			WHERE a.user_id = $1 AND a.company_id = c.company_id AND a.valid_from <= NOW() AND (a.valid_to IS NULL OR a.valid_to > NOW()))
		ORDER BY c.company_id, c.id LIMIT 1`, userID, provider).Scan(&companyID, &connectionID)
	return companyID, connectionID, err
}

// PaymentsOf implements PaymentIntentRepository.
func (r *PGRepository) PaymentsOf(ctx context.Context, companyID int64, sourceType string, sourceID int64) ([]PaymentIntent, error) {
	rows, err := r.queries.ListPaymentIntentsOfSource(ctx, sqlc.ListPaymentIntentsOfSourceParams{CompanyID: companyID, SourceType: sourceType, SourceID: sourceID})
	if err != nil {
		return nil, err
	}
	payments := make([]PaymentIntent, len(rows))
	for i, row := range rows {
		payments[i] = mapPaymentIntent(row.PaymentIntent)
		payments[i].Refunded = numericToFloat64(row.Refunded)
	}
	return payments, nil
}

// SetCheckout implements PaymentIntentRepository.
func (r *PGRepository) SetCheckout(ctx context.Context, companyID, intentID int64, objectID, checkoutURL string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE payment_intents
		SET status = CASE status WHEN 'CREATED' THEN 'PENDING' ELSE status END,
		    provider_object_id = COALESCE(provider_object_id, NULLIF($3, '')), checkout_url = NULLIF($4, ''), updated_at = NOW()
		WHERE id = $1 AND company_id = $2`, intentID, companyID, objectID, checkoutURL)
	return err
}

// CheckoutFailed implements PaymentIntentRepository.
func (r *PGRepository) CheckoutFailed(ctx context.Context, companyID, intentID int64) error {
	_, err := r.pool.Exec(ctx, `UPDATE payment_intents SET status = 'FAILED', updated_at = NOW() WHERE id = $1 AND company_id = $2 AND status = 'CREATED'`, intentID, companyID)
	return err
}

// RefundOrder is the payload of the command payment.refund. Value is an amount such as
// "1250.50"; Amount is the same in whole rupiah, for providers that want that.
type RefundOrder struct {
	OrderID   string `json:"order_id"`
	ObjectID  string `json:"object_id,omitempty"`
	RefundKey string `json:"refund_key"`
	Reason    string `json:"reason,omitempty"`
	Value     string `json:"value"`
	Amount    int64  `json:"amount,omitempty"`
	Currency  string `json:"currency"`
}

// ErrRefundTooLarge refuses more than what is left of a payment, counting refunds that are
// on their way.
var ErrRefundTooLarge = errors.New("connectors: refund exceeds what is left of the payment")

// ErrRefundKeyUsed refuses the form of one refund for another amount.
var ErrRefundKeyUsed = errors.New("connectors: refund key was used for another amount")

func init() {
	shared.RegisterUserSafeMessage(ErrRefundKeyUsed, "Formulir ini sudah dipakai untuk jumlah lain. Muat ulang halamannya. / This form was used for another amount already. Load the page again.")
}

// RequestPaymentRefund stores a refund and the command that asks the provider for it. The
// same key asks once.
func (r *PGRepository) RequestPaymentRefund(ctx context.Context, input PaymentRefundRequest) (result PaymentRefundRequestResult, err error) {
	result.ProviderReference = input.RefundKey
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		order := RefundOrder{RefundKey: input.RefundKey, Reason: input.Reason}
		var connectionID int64
		var status string
		if err := tx.QueryRow(ctx, `
			SELECT connection_id, COALESCE(provider_reference, ''), COALESCE(provider_object_id, ''), currency, status
			FROM payment_intents WHERE id = $1 AND company_id = $2 FOR UPDATE`, input.PaymentIntentID, input.CompanyID).Scan(&connectionID, &order.OrderID, &order.ObjectID, &order.Currency, &status); err != nil {
			return err
		}
		if order.OrderID == "" {
			return errors.New("connectors: payment intent has no provider reference")
		}
		switch PaymentStatus(status) {
		case PaymentStatusCaptured, PaymentStatusSettled, PaymentStatusPartiallyRefunded:
		default:
			return fmt.Errorf("connectors: payment intent status %q cannot be refunded", status)
		}
		var fits, another bool
		var done string
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(NULLIF($3, '')::numeric, i.amount - r.taken)::numeric(18,2)::text,
			       COALESCE(NULLIF($3, '')::numeric, i.amount - r.taken) BETWEEN 0.01 AND i.amount - r.taken, r.this, r.another
			FROM payment_intents i
			CROSS JOIN LATERAL (
				SELECT COALESCE(SUM(p.amount) FILTER (WHERE p.status NOT IN ('FAILED', 'RETURNED') AND p.provider_reference IS DISTINCT FROM $2), 0) AS taken,
				       COALESCE(MAX(p.status) FILTER (WHERE p.provider_reference = $2), '') AS this,
				       COALESCE(BOOL_OR(p.provider_reference = $2 AND (p.status = 'RETURNED' OR p.amount <> COALESCE(NULLIF($3, '')::numeric, p.amount))), FALSE) AS another
				FROM payment_refunds p WHERE p.payment_intent_id = i.id
			) r
			WHERE i.id = $1`, input.PaymentIntentID, input.RefundKey, input.Amount).Scan(&order.Value, &fits, &done, &another); err != nil {
			return err
		}
		if another {
			return ErrRefundKeyUsed
		}
		if !fits {
			return ErrRefundTooLarge
		}
		switch done {
		case "REFUNDED", "SUCCEEDED", "PARTIALLY_REFUNDED":
			return tx.QueryRow(ctx, `SELECT id FROM payment_refunds WHERE payment_intent_id = $1 AND provider_reference = $2`, input.PaymentIntentID, input.RefundKey).Scan(&result.RefundID)
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO payment_refunds (payment_intent_id, amount, currency, reason, status, provider_reference)
			VALUES ($1, $2::numeric, $3, NULLIF($4, ''), 'PENDING', $5)
			ON CONFLICT (payment_intent_id, provider_reference)
			WHERE provider_reference IS NOT NULL AND provider_reference <> ''
			DO UPDATE SET amount = EXCLUDED.amount, currency = EXCLUDED.currency, reason = EXCLUDED.reason, status = 'PENDING', updated_at = NOW()
			RETURNING id`, input.PaymentIntentID, order.Value, order.Currency, input.Reason, input.RefundKey).Scan(&result.RefundID); err != nil {
			return err
		}
		if strings.EqualFold(order.Currency, "IDR") {
			value, err := shared.ParseAmount(order.Value)
			if err != nil {
				return err
			}
			if order.Amount, err = idrMinorUnits(value); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(order)
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO connector_outbox_commands (company_id, connection_id, command_type, correlation_id, payload)
			VALUES ($1, $2, 'payment.refund', $3, $4)
			ON CONFLICT (connection_id, correlation_id) DO UPDATE
			SET state = CASE WHEN connector_outbox_commands.state IN ('dead_letter', 'failed') THEN 'pending' ELSE connector_outbox_commands.state END,
			    attempts = CASE WHEN connector_outbox_commands.state IN ('dead_letter', 'failed') THEN 0 ELSE connector_outbox_commands.attempts END,
			    next_attempt = CASE WHEN connector_outbox_commands.state IN ('dead_letter', 'failed') THEN NOW() ELSE connector_outbox_commands.next_attempt END,
			    -- Whoever closed it has looked: the provider had not made it.
			    uncertain = connector_outbox_commands.uncertain AND connector_outbox_commands.state <> 'failed',
			    updated_at = NOW()
			RETURNING id`, input.CompanyID, connectionID, input.RefundKey, payload).Scan(&result.OutboxCommandID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE connector_dead_letter_events SET replayed_at = NOW(), updated_at = NOW() WHERE command_id = $1 AND company_id = $2 AND replayed_at IS NULL`, result.OutboxCommandID, input.CompanyID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: input.CompanyID, ActorID: input.ActorID, Action: "refund", Entity: "payment_intent", EntityID: strconv.FormatInt(input.PaymentIntentID, 10),
			Meta: map[string]any{"amount": order.Value, "currency": order.Currency, "reference": order.OrderID, "refund_key": input.RefundKey, "reason": input.Reason}})
	})
	return result, err
}

func (r *PGRepository) MarkPaymentRefundProcessing(ctx context.Context, companyID, connectionID int64, refundKey string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE payment_refunds r
		SET status = 'PROCESSING', updated_at = NOW()
		FROM payment_intents i
		WHERE r.payment_intent_id = i.id
		  AND i.company_id = $1 AND i.connection_id = $2
		  AND r.provider_reference = $3
		  AND r.status = 'PENDING'`, companyID, connectionID, refundKey)
	return err
}

// MarkPaymentRefundFailed notes that a request for a refund has stopped, and tells people. If the provider refused it, its
// amount can be refunded again. If nobody knows whether it was made, or the provider had taken it before, its amount stays
// reserved: another refund with a key of its own would give the money back twice.
func (r *PGRepository) MarkPaymentRefundFailed(ctx context.Context, companyID, connectionID int64, refundKey string, cause error) error {
	if cause == nil {
		return errors.New("connectors: refund failure cause is required")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		input := PaymentIntentEventInput{CompanyID: companyID, ConnectionID: connectionID, EventType: refundFailedEvent}
		var intentID int64
		var refund, status string
		err := tx.QueryRow(ctx, `
			UPDATE payment_refunds r
			SET status = CASE WHEN r.status = 'PENDING' AND $5 THEN 'FAILED' ELSE r.status END, updated_at = NOW(),
			    reason = CASE WHEN r.status = 'PENDING' AND $5 THEN COALESCE(NULLIF(reason, ''), LEFT($4, 2000)) ELSE reason END
			FROM payment_intents i
			WHERE r.payment_intent_id = i.id
			  AND i.company_id = $1 AND i.connection_id = $2
			  AND r.provider_reference = $3
			  AND r.status IN ('PENDING', 'PROCESSING')
			RETURNING i.id, i.provider_reference, r.amount::numeric(18,2)::text || ' ' || r.currency || ' ' || r.provider_reference, r.status`, companyID, connectionID, refundKey, shared.CleanText(cause.Error(), 2000), errors.Is(cause, ErrRefused)).Scan(&intentID, &input.ProviderReference, &refund, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		kind := PaymentIssueRefundFailed
		if status != "FAILED" {
			kind = PaymentIssueRefundUnknown
		}
		return openPaymentIssue(ctx, tx, input, intentID, kind, refund+": "+cause.Error())
	})
}

// refundNotMade frees the amount of a refund about which somebody has asked the provider.
func refundNotMade(ctx context.Context, tx pgx.Tx, companyID, connectionID int64, refundKey string) error {
	var intentID int64
	err := tx.QueryRow(ctx, `UPDATE payment_refunds r SET status = 'FAILED', updated_at = NOW() FROM payment_intents i
		WHERE r.payment_intent_id = i.id AND i.company_id = $1 AND i.connection_id = $2 AND r.provider_reference = $3 AND r.status IN ('PENDING', 'PROCESSING') RETURNING i.id`, companyID, connectionID, refundKey).Scan(&intentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return refundsKnown(ctx, tx, companyID, intentID)
}

// refundsKnown closes the question what became of the refunds of a payment once none is open.
func refundsKnown(ctx context.Context, tx pgx.Tx, companyID, intentID int64) error {
	_, err := tx.Exec(ctx, `UPDATE payment_reconciliation_issues SET status = 'RESOLVED', resolved_at = NOW(), updated_at = NOW() WHERE company_id = $1 AND payment_intent_id = $2 AND issue_type = $3 AND status = 'OPEN'
		AND NOT EXISTS (SELECT 1 FROM payment_refunds r WHERE r.payment_intent_id = $2 AND r.status IN ('PENDING', 'PROCESSING'))`, companyID, intentID, PaymentIssueRefundUnknown)
	return err
}

// ApplyPaymentIntentEvent advances a payment on a transaction of its own; see
// applyPaymentIntentEvent.
func (r *PGRepository) ApplyPaymentIntentEvent(ctx context.Context, input PaymentIntentEventInput) (result PaymentTransitionResult, err error) {
	if r.pool == nil {
		return result, errors.New("connectors: payment lifecycle database is unavailable")
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		result, err = r.applyPaymentIntentEvent(ctx, tx, input)
		return err
	})
	return result, err
}

// applyPaymentIntentEvent locks the intent that an event is about and stores the event, the
// new state and the news for the other modules together: either all of them exist or none.
// It returns pgx.ErrNoRows for a payment that was not started here.
func (r *PGRepository) applyPaymentIntentEvent(ctx context.Context, tx pgx.Tx, input PaymentIntentEventInput) (PaymentTransitionResult, error) {
	var intent PaymentIntent
	var status, amount string
	if err := tx.QueryRow(ctx, `
		SELECT id, source_type, source_id, amount::text, currency, status, provider_reference, COALESCE(provider_object_id, '')
		FROM payment_intents
		WHERE company_id = $1 AND connection_id = $2 AND (provider_reference = $3 OR provider_object_id = $3)
		ORDER BY provider_reference = $3 DESC LIMIT 1
		FOR UPDATE`, input.CompanyID, input.ConnectionID, input.ProviderReference).Scan(&intent.ID, &intent.SourceType, &intent.SourceID, &amount, &intent.Currency, &status, &intent.ProviderReference, &intent.ProviderObjectID); err != nil {
		return PaymentTransitionResult{}, err
	}
	input.ProviderReference = intent.ProviderReference // it may have come under the name of the provider
	current := PaymentStatus(status)
	eventID := input.ProviderEventID
	if eventID != "" {
		var duplicate bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intent_transitions WHERE payment_intent_id = $1 AND provider_event_id = $2)`, intent.ID, eventID).Scan(&duplicate); err != nil {
			return PaymentTransitionResult{}, err
		}
		if duplicate {
			return PaymentTransitionResult{Duplicate: true, FromStatus: current, ToStatus: current, IgnoredReason: "provider event already applied"}, nil
		}
	}

	if input.EventType == refundFailedEvent || input.EventType == disputeClosedEvent {
		return r.applyCorrection(ctx, tx, input, intent, current)
	}
	target, _ := PaymentStatusForEvent(input.EventType)
	if target == PaymentStatusDisputed && input.Payment.DisputeID != "" {
		var over bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_intent_transitions WHERE payment_intent_id = $1 AND provider_event_id = $2) OR EXISTS (SELECT 1 FROM payment_refunds WHERE payment_intent_id = $1 AND provider_reference = $3)`,
			intent.ID, disputeOver+input.Payment.DisputeID, input.Payment.DisputeID).Scan(&over); err != nil {
			return PaymentTransitionResult{}, err
		}
		if over {
			return PaymentTransitionResult{Duplicate: true, FromStatus: current, ToStatus: current, IgnoredReason: "the dispute is over already"}, nil
		}
	}
	// A card payment is cancelled, or a bank takes a transfer back, after the money has come:
	// all of it is gone again.
	returned := (target == PaymentStatusCancelled || target == PaymentStatusFailed) && movesMoney(current)
	// Customers may try more than once on the same page; each attempt has its own name.
	another := input.Payment.ObjectID != "" && intent.ProviderObjectID != "" && input.Payment.ObjectID != intent.ProviderObjectID
	if returned {
		ignored := PaymentTransitionResult{OutOfOrder: true, FromStatus: current, ToStatus: current, IgnoredReason: "it is about another attempt to pay"}
		if another {
			return ignored, nil
		}
		if input.Payment.ObjectID == "" || intent.ProviderObjectID == "" {
			ignored.IgnoredReason = "it does not say which attempt to pay it is about"
			return ignored, openPaymentIssue(ctx, tx, input, intent.ID, PaymentIssueUnexpectedNews, fmt.Sprintf("The payment is %s: %s", current, ignored.IgnoredReason))
		}
		input.EventType = "payment.cancelled"
	}
	from := current
	if current == PaymentStatusCancelled && another {
		from = PaymentStatusPending // only the other attempt was cancelled
	}
	if target == PaymentStatusRefunded || target == PaymentStatusPartiallyRefunded {
		if !movesMoney(current) && current != PaymentStatusCancelled {
			// The news of the payment itself is late, or was lost.
			if input.Payment.Captured == "" {
				return PaymentTransitionResult{}, ErrRefundBeforePayment
			}
			payment := input
			payment.EventType, payment.ProviderEventID = "payment.captured", eventID+":payment"
			payment.Payment = PaymentFacts{Amount: input.Payment.Captured, Currency: input.Payment.Currency, ObjectID: input.Payment.ObjectID}
			if !input.Payment.CapturedAt.IsZero() {
				payment.OccurredAt = input.Payment.CapturedAt
			}
			input.Payment.Captured = ""
			if _, err := r.applyPaymentIntentEvent(ctx, tx, payment); err != nil {
				return PaymentTransitionResult{}, err
			}
			return r.applyPaymentIntentEvent(ctx, tx, input)
		}
		known, whole, err := persistRefund(ctx, tx, intent.ID, amount, intent.Currency, target == PaymentStatusRefunded, input)
		if err != nil {
			return PaymentTransitionResult{}, err
		}
		if err := refundsKnown(ctx, tx, input.CompanyID, intent.ID); err != nil {
			return PaymentTransitionResult{}, err
		}
		if known {
			return PaymentTransitionResult{Duplicate: true, FromStatus: current, ToStatus: current, IgnoredReason: "refund is known already"}, nil
		}
		// What has been refunded decides, not the name of the event.
		if input.EventType = "payment.partially_refunded"; whole {
			input.EventType = "payment.refunded"
		}
	}

	var lastEventAt time.Time
	if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(occurred_at), 'epoch') FROM payment_intent_transitions WHERE payment_intent_id = $1`, intent.ID).Scan(&lastEventAt); err != nil {
		return PaymentTransitionResult{}, err
	}
	transition, err := ApplyPaymentTransition(from, lastEventAt, PaymentEvent{EventType: input.EventType, ProviderEventID: eventID, OccurredAt: input.OccurredAt})
	if err != nil {
		return PaymentTransitionResult{}, err
	}
	if !transition.Applied {
		// A refund that gets here is a new one. News of money that change nothing need a person.
		refund := target == PaymentStatusRefunded || target == PaymentStatusPartiallyRefunded
		transition.Duplicate = transition.Duplicate && !refund
		if refund || returned || !transition.Duplicate && (target == PaymentStatusDisputed || current == PaymentStatusCancelled && movesMoney(target)) {
			err = openPaymentIssue(ctx, tx, input, intent.ID, PaymentIssueUnexpectedNews, fmt.Sprintf("The payment is %s: %s", current, transition.IgnoredReason))
		}
		return transition, err
	}

	transition.FromStatus = current
	returns, err := returnsOf(ctx, tx, intent.ID)
	if err != nil {
		return PaymentTransitionResult{}, err
	}

	if input.OccurredAt.IsZero() {
		input.OccurredAt = time.Now()
	}
	if err := storeTransition(ctx, tx, intent.ID, transition, input); err != nil {
		return PaymentTransitionResult{}, err
	}
	if input.Payment.DisputeOver || current == PaymentStatusDisputed && transition.ToStatus == PaymentStatusRefunded {
		if err := resolvePaymentIssue(ctx, tx, input.CompanyID, intent.ID, PaymentIssueDisputed); err != nil {
			return PaymentTransitionResult{}, err
		}
	} else if transition.ToStatus == PaymentStatusDisputed {
		if err := openPaymentIssue(ctx, tx, input, intent.ID, PaymentIssueDisputed, fmt.Sprintf("%s %s: %s", input.Payment.Amount, input.Payment.Currency, input.Payment.Reason)); err != nil {
			return PaymentTransitionResult{}, err
		}
	}
	if _, err := tx.Exec(ctx, `
		UPDATE payment_intents
		SET status = $2, provider_object_id = COALESCE(NULLIF($4, ''), provider_object_id), checkout_url = CASE WHEN $5 THEN NULL ELSE checkout_url END, updated_at = NOW()
		WHERE id = $1 AND company_id = $3`,
		intent.ID, string(transition.ToStatus), input.CompanyID, input.Payment.ObjectID, input.Payment.PageClosed); err != nil {
		return PaymentTransitionResult{}, err
	}
	if returned {
		input.EventType = "payment.refunded"
	}
	return transition, r.publishNews(ctx, tx, intent, input, returns)
}

func storeTransition(ctx context.Context, tx pgx.Tx, intentID int64, transition PaymentTransitionResult, input PaymentIntentEventInput) error {
	rawPayload := input.RawPayload
	if len(rawPayload) == 0 {
		rawPayload = []byte(`{}`)
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO payment_intent_transitions (payment_intent_id, from_status, to_status, provider_event_id, occurred_at, raw_payload)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6)`,
		intentID, string(transition.FromStatus), string(transition.ToStatus), input.ProviderEventID, input.OccurredAt, rawPayload)
	return err
}

// publishNews tells the other modules what happened to a payment.
func (r *PGRepository) publishNews(ctx context.Context, tx pgx.Tx, intent PaymentIntent, input PaymentIntentEventInput, returns int) error {
	news := PaymentNews{IntentID: intent.ID, SourceType: intent.SourceType, SourceID: intent.SourceID, Reference: intent.ProviderReference,
		Amount: input.Payment.Amount, Currency: strings.ToUpper(input.Payment.Currency), OccurredAt: input.OccurredAt, Returns: returns}
	if news.Currency == "" {
		news.Currency = strings.ToUpper(intent.Currency)
	}
	switch input.EventType {
	case "payment.refunded", "payment.partially_refunded", refundFailedEvent:
		news.RefundID = input.Payment.RefundID
	}
	_, err := r.outbox.InsertEventTx(ctx, tx, outbox.PublishRequest{
		CompanyID: input.CompanyID, CorrelationID: uuid.New(), EventType: input.EventType,
		AggregateType: "PaymentIntent", AggregateID: intent.ID, Payload: map[string]any{"payment": news},
	})
	return err
}

// returnsOf counts how often the provider had taken all of a payment back, so that another attempt could be made.
func returnsOf(ctx context.Context, tx pgx.Tx, intentID int64) (returns int, err error) {
	err = tx.QueryRow(ctx, `SELECT COUNT(*) FROM payment_intent_transitions WHERE payment_intent_id = $1 AND to_status = 'CANCELLED' AND from_status IN ('CAPTURED', 'SETTLED')`, intentID).Scan(&returns)
	return returns, err
}

// disputeOver begins the name under which the end of a dispute is kept that has not begun here yet.
const disputeOver = "dispute-over:"

// applyCorrection takes back what earlier news had said: a refund that did not reach the customer, or a dispute that
// ended well. The state of the payment follows from the refunds that are left.
func (r *PGRepository) applyCorrection(ctx context.Context, tx pgx.Tx, input PaymentIntentEventInput, intent PaymentIntent, current PaymentStatus) (PaymentTransitionResult, error) {
	ignored := PaymentTransitionResult{Duplicate: true, FromStatus: current, ToStatus: current, IgnoredReason: "there is nothing to correct"}
	if input.OccurredAt.IsZero() {
		input.OccurredAt = time.Now()
	}
	next := "status" // a dispute goes on, whatever became of a refund
	if input.EventType == disputeClosedEvent {
		if current != PaymentStatusDisputed {
			// The news that it began may still come.
			_, err := tx.Exec(ctx, `INSERT INTO payment_intent_transitions (payment_intent_id, from_status, to_status, provider_event_id, occurred_at, raw_payload) SELECT $1, $2::text, $2::text, $3::text, $4::timestamptz, '{}'::jsonb WHERE $3::text <> $5::text
				AND NOT EXISTS (SELECT 1 FROM payment_intent_transitions WHERE payment_intent_id = $1 AND provider_event_id = $3)`, intent.ID, string(current), disputeOver+input.Payment.DisputeID, input.OccurredAt, disputeOver)
			return ignored, err
		}
		if err := resolvePaymentIssue(ctx, tx, input.CompanyID, intent.ID, PaymentIssueDisputed); err != nil {
			return PaymentTransitionResult{}, err
		}
	} else {
		// It is kept also if nobody has heard of the refund: the news that it was made may still come, and is old then.
		var before string
		err := tx.QueryRow(ctx, `
			WITH before AS (SELECT id, status FROM payment_refunds WHERE payment_intent_id = $1 AND provider_reference = $2 FOR UPDATE),
			known AS (UPDATE payment_refunds r SET status = 'RETURNED', updated_at = NOW() FROM before WHERE r.id = before.id),
			fresh AS (INSERT INTO payment_refunds (payment_intent_id, amount, currency, reason, status, provider_reference)
				SELECT $1, COALESCE(NULLIF($3, '')::numeric, 0), $4, NULLIF($5, ''), 'RETURNED', $2 WHERE NOT EXISTS (SELECT 1 FROM before))
			SELECT COALESCE((SELECT status FROM before), '')`, intent.ID, input.Payment.RefundID, input.Payment.Amount, intent.Currency, input.Payment.Reason).Scan(&before)
		if err != nil {
			return PaymentTransitionResult{}, err
		}
		if before == "RETURNED" {
			return ignored, nil
		}
		if err := refundsKnown(ctx, tx, input.CompanyID, intent.ID); err != nil {
			return PaymentTransitionResult{}, err
		}
		made := before == "REFUNDED" || before == "PARTIALLY_REFUNDED" || before == "SUCCEEDED"
		if err := openPaymentIssue(ctx, tx, input, intent.ID, PaymentIssueRefundFailed, strings.TrimSuffix(fmt.Sprintf("%s %s %s: %s", input.Payment.Amount, input.Payment.Currency, input.Payment.RefundID, input.Payment.Reason), ": ")); err != nil {
			return PaymentTransitionResult{}, err
		}
		if !made {
			return ignored, nil // it was only asked for, and is in no books
		}
		returns, err := returnsOf(ctx, tx, intent.ID)
		if err != nil {
			return PaymentTransitionResult{}, err
		}
		if err := r.publishNews(ctx, tx, intent, input, returns); err != nil {
			return PaymentTransitionResult{}, err
		}
	}
	if current != PaymentStatusDisputed || input.EventType == disputeClosedEvent {
		next = `CASE WHEN EXISTS (SELECT 1 FROM payment_refunds r WHERE r.payment_intent_id = i.id AND r.status IN ('REFUNDED', 'PARTIALLY_REFUNDED', 'SUCCEEDED')) THEN 'PARTIALLY_REFUNDED' ELSE 'CAPTURED' END`
	}
	transition := PaymentTransitionResult{Applied: true, FromStatus: current}
	if err := tx.QueryRow(ctx, `UPDATE payment_intents i SET updated_at = NOW(), status = `+next+` WHERE i.id = $1 AND i.company_id = $2 RETURNING i.status`, intent.ID, input.CompanyID).Scan(&transition.ToStatus); err != nil {
		return PaymentTransitionResult{}, err
	}
	return transition, storeTransition(ctx, tx, intent.ID, transition, input)
}

// oneLine keeps each thing that an issue says on a line of its own.
func oneLine(details string) string {
	return strings.Join(strings.Fields(shared.CleanText(details, 2000)), " ")
}

// openPaymentIssue shows people something about a payment that the program cannot settle.
func openPaymentIssue(ctx context.Context, tx pgx.Tx, input PaymentIntentEventInput, intentID int64, kind, details string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO payment_reconciliation_issues AS i (company_id, connection_id, payment_intent_id, provider, provider_reference, issue_type, observed_status, details)
		SELECT company_id, id, NULLIF($3::bigint, 0), provider, $4, $5, $6, $7 FROM connector_connections WHERE id = $2 AND company_id = $1
		ON CONFLICT (company_id, connection_id, provider_reference, issue_type)
		DO UPDATE SET status = 'OPEN', observed_status = EXCLUDED.observed_status, resolved_at = NULL, last_seen_at = NOW(), updated_at = NOW(),
		    -- What is open already stays, with the new below it.
		    details = CASE WHEN i.status <> 'OPEN' THEN EXCLUDED.details WHEN EXCLUDED.details = ANY(STRING_TO_ARRAY(i.details, E'\n')) THEN i.details ELSE RIGHT(COALESCE(i.details || E'\n', '') || EXCLUDED.details, 20000) END,
		    alerted_at = CASE WHEN i.status = 'OPEN' AND EXCLUDED.details = ANY(STRING_TO_ARRAY(i.details, E'\n')) THEN i.alerted_at END`,
		input.CompanyID, input.ConnectionID, intentID, input.ProviderReference, kind, input.EventType, oneLine(details))
	return err
}

func resolvePaymentIssue(ctx context.Context, tx pgx.Tx, companyID, intentID int64, kind string) error {
	_, err := tx.Exec(ctx, `UPDATE payment_reconciliation_issues SET status = 'RESOLVED', resolved_at = NOW(), updated_at = NOW() WHERE company_id = $1 AND payment_intent_id = $2 AND issue_type = $3 AND status = 'OPEN'`, companyID, intentID, kind)
	return err
}

// PaymentNews tells other modules what happened to a payment that was started for one of
// their documents. It is the "payment" of the outbox event.
type PaymentNews struct {
	IntentID   int64     `json:"intent_id"`
	SourceType string    `json:"source_type"`
	SourceID   int64     `json:"source_id"`
	Reference  string    `json:"reference"`
	Amount     string    `json:"amount"` // as the provider said, or empty
	Currency   string    `json:"currency"`
	OccurredAt time.Time `json:"occurred_at"`
	Returns    int       `json:"returns,omitempty"` // how often money had come and gone before
	RefundID   string    `json:"refund_id,omitempty"`
}

// persistRefund stores a refund that the provider has made. known says that this one was
// stored before, whole that nothing of the payment is left. claimsAll is what the event is
// called; it is only used for a provider that does not say how much it was.
func persistRefund(ctx context.Context, tx pgx.Tx, intentID int64, paid, currency string, claimsAll bool, input PaymentIntentEventInput) (known, whole bool, err error) {
	reference := strings.TrimSpace(input.Payment.RefundID)
	if reference == "" {
		reference = strings.TrimSpace(input.ProviderEventID)
	}
	if reference == "" {
		return false, false, errors.New("connectors: refund callback provider reference is required")
	}
	amount := strings.TrimSpace(input.Payment.Amount)
	if amount == "" && !claimsAll {
		return false, false, errors.New("connectors: refund callback amount is unavailable")
	}
	if amount != "" {
		if value, err := shared.ParseAmount(amount); err != nil || value <= 0 {
			return false, false, fmt.Errorf("connectors: invalid refund amount %q", amount)
		}
	}
	// Without an amount it is what was left of the payment.
	err = tx.QueryRow(ctx, `
		WITH before AS (
			SELECT COALESCE(SUM(amount) FILTER (WHERE provider_reference IS DISTINCT FROM $2), 0) AS other,
			       COALESCE(BOOL_OR(provider_reference = $2), FALSE) AS this
			FROM payment_refunds -- one that has failed since is known, too
			WHERE payment_intent_id = $1 AND (status IN ('REFUNDED', 'PARTIALLY_REFUNDED', 'SUCCEEDED') OR status = 'RETURNED' AND provider_reference = $2)
		), refund AS (
			SELECT this, other, COALESCE(NULLIF($3, '')::numeric, $4::numeric - other) AS amount FROM before
		), stored AS (
			INSERT INTO payment_refunds (payment_intent_id, amount, currency, reason, status, provider_reference)
			SELECT $1, amount, $5, NULLIF($6, ''), CASE WHEN other + amount >= $4::numeric THEN 'REFUNDED' ELSE 'PARTIALLY_REFUNDED' END, $2
			FROM refund WHERE NOT this
			ON CONFLICT (payment_intent_id, provider_reference)
			WHERE provider_reference IS NOT NULL AND provider_reference <> ''
			DO UPDATE SET amount = EXCLUDED.amount, currency = EXCLUDED.currency,
			              reason = COALESCE(EXCLUDED.reason, payment_refunds.reason),
			              status = EXCLUDED.status, updated_at = NOW()
		)
		SELECT this, other + amount >= $4::numeric FROM refund`,
		intentID, reference, amount, paid, currency, input.Payment.Reason).Scan(&known, &whole)
	return known, whole, err
}

// ApplyWebhook does everything that a stored callback means, once: canonical events, states
// of payments, news for other modules, and the note that it is done.
func (r *PGRepository) ApplyWebhook(ctx context.Context, inbox InboxEvent, events []*CanonicalEvent) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var processed bool
		if err := tx.QueryRow(ctx, `SELECT processed FROM connector_inbox_events WHERE id = $1 AND company_id = $2 FOR UPDATE`, inbox.ID, inbox.CompanyID).Scan(&processed); err != nil {
			return err
		}
		if processed {
			return nil
		}
		for _, event := range events {
			if _, err := tx.Exec(ctx, `
				INSERT INTO connector_canonical_events (company_id, connection_id, event_type, event_time, correlation_id, causation_id, payload)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				inbox.CompanyID, inbox.ConnectionID, event.EventType, event.EventTime, event.CorrelationID, event.CausationID, event.Payload); err != nil {
				return fmt.Errorf("store canonical event: %w", err)
			}
			if err := r.tellModules(ctx, tx, inbox, event); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE connector_inbox_events SET processed = TRUE, processed_at = NOW(), problem = '' WHERE id = $1`, inbox.ID)
		return err
	})
}

func (r *PGRepository) tellModules(ctx context.Context, tx pgx.Tx, inbox InboxEvent, event *CanonicalEvent) error {
	if isPaymentEvent(event.EventType) {
		eventID := inbox.ProviderEventID
		if event.Payment.RefundID != "" { // a callback may list several
			eventID += ":" + event.Payment.RefundID
		}
		input := PaymentIntentEventInput{
			CompanyID: inbox.CompanyID, ConnectionID: inbox.ConnectionID, ProviderReference: event.CorrelationID, EventType: event.EventType,
			// The id of the callback, and not of the payment: Midtrans uses one
			// transaction_id for all states of a payment.
			ProviderEventID: eventID, OccurredAt: event.EventTime, RawPayload: event.Payload, Payment: event.Payment,
		}
		_, err := r.applyPaymentIntentEvent(ctx, tx, input)
		if errors.Is(err, pgx.ErrNoRows) {
			// Another shop may use the same merchant account. It is kept and shown,
			// but nothing is booked for it.
			err = openPaymentIssue(ctx, tx, input, 0, PaymentIssueMissingIntent, "The payment was not started here")
		}
		if err != nil {
			return fmt.Errorf("apply payment event: %w", err)
		}
		return nil
	}
	if strings.HasPrefix(event.EventType, "payment.") {
		var intentID int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM payment_intents WHERE company_id = $1 AND connection_id = $2 AND provider_reference = $3`, inbox.CompanyID, inbox.ConnectionID, event.CorrelationID).Scan(&intentID); err != nil {
			return err
		}
		return openPaymentIssue(ctx, tx, PaymentIntentEventInput{CompanyID: inbox.CompanyID, ConnectionID: inbox.ConnectionID, ProviderReference: event.CorrelationID, EventType: event.EventType}, intentID, PaymentIssueUnexpectedNews, "The provider reported a state that is not known here")
	}
	correlation, err := uuid.Parse(event.CorrelationID)
	if err != nil {
		correlation = uuid.New()
	}
	var causation *uuid.UUID
	if id, err := uuid.Parse(event.CausationID); err == nil {
		causation = &id
	}
	var payload map[string]any
	exact := json.NewDecoder(bytes.NewReader(event.Payload))
	exact.UseNumber() // numbers of a provider can be longer than what a float keeps
	if err := exact.Decode(&payload); err != nil {
		payload = map[string]any{"raw": string(event.Payload)}
	}
	if _, err := r.outbox.InsertEventTx(ctx, tx, outbox.PublishRequest{
		CompanyID: inbox.CompanyID, CorrelationID: correlation, CausationID: causation, EventType: event.EventType,
		AggregateType: "ConnectorConnection", AggregateID: inbox.ConnectionID, Payload: payload,
	}); err != nil {
		return fmt.Errorf("route event to outbox: %w", err)
	}
	return nil
}

// ListPaymentReconciliationCandidates returns the payments to ask providers about next, and
// notes that they were asked: whatever the answer, the others have their turn first. Where
// the money has come, news of a refund may have been lost; once a day is enough for that.
func (r *PGRepository) ListPaymentReconciliationCandidates(ctx context.Context, limit int, staleBefore time.Time) ([]PaymentReconciliationCandidate, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.pool.Query(ctx, `
		UPDATE payment_intents p SET looked_up_at = NOW()
		FROM connector_connections c
		WHERE c.id = p.connection_id AND c.company_id = p.company_id AND p.id IN (
			SELECT q.id FROM payment_intents q JOIN connector_connections d ON d.id = q.connection_id AND d.company_id = q.company_id
			WHERE q.provider_reference IS NOT NULL AND q.status NOT IN ('EXPIRED', 'CANCELLED', 'REFUNDED', 'DISPUTED') AND d.status <> 'disabled' AND q.updated_at <= $1
			  AND CASE WHEN q.status IN ('CREATED', 'PENDING', 'AUTHORIZED') THEN COALESCE(q.looked_up_at, q.created_at) <= $1 AND q.created_at > NOW() - INTERVAL '180 days'
			           -- While the page can live, and once after that.
			           WHEN q.status = 'FAILED' THEN COALESCE(q.looked_up_at, q.created_at) <= LEAST($1, q.created_at + INTERVAL '2 days') AND q.created_at > NOW() - INTERVAL '180 days'
			           WHEN q.status IN ('CAPTURED', 'SETTLED', 'PARTIALLY_REFUNDED') THEN COALESCE(q.looked_up_at, q.updated_at) <= NOW() - INTERVAL '1 day' AND q.created_at > NOW() - INTERVAL '180 days'
			      END
			ORDER BY q.looked_up_at NULLS FIRST, q.id
			LIMIT $2 FOR UPDATE OF q SKIP LOCKED)
		RETURNING p.id, p.company_id, p.connection_id, p.source_type, p.source_id,
		       p.amount::text, p.currency, p.status, COALESCE(p.provider_reference, ''),
		       COALESCE(p.checkout_url, ''), COALESCE(p.provider_object_id, ''), p.created_at, p.updated_at,
		       c.id, c.company_id, c.provider, c.type, c.name, c.secret_ref, c.status,
		       c.created_at, c.updated_at`, staleBefore, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	candidates := make([]PaymentReconciliationCandidate, 0, limit)
	for rows.Next() {
		var intent PaymentIntent
		var connection Connection
		var amountText string
		if err := rows.Scan(
			&intent.ID, &intent.CompanyID, &intent.ConnectionID, &intent.SourceType, &intent.SourceID,
			&amountText, &intent.Currency, &intent.Status, &intent.ProviderReference, &intent.CheckoutURL, &intent.ProviderObjectID,
			&intent.CreatedAt, &intent.UpdatedAt,
			&connection.ID, &connection.CompanyID, &connection.Provider, &connection.Type,
			&connection.Name, &connection.SecretRef, &connection.Status, &connection.CreatedAt, &connection.UpdatedAt,
		); err != nil {
			return nil, err
		}
		intent.Amount, _ = strconv.ParseFloat(amountText, 64)
		candidates = append(candidates, PaymentReconciliationCandidate{Intent: intent, Connection: connection})
	}
	return candidates, rows.Err()
}

func (r *PGRepository) RecordPaymentReconciliationRun(ctx context.Context, run PaymentReconciliationRun) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO payment_reconciliation_runs (
			started_at, finished_at, status, scanned_count, recovered_count, matched_count,
			unmatched_count, unsupported_count, error_count, refunds_persisted, dead_letter_count, error_message
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,NULLIF($12,''))`,
		run.StartedAt, run.FinishedAt, run.Status, run.ScannedCount, run.RecoveredCount,
		run.MatchedCount, run.UnmatchedCount, run.UnsupportedCount, run.ErrorCount,
		run.RefundsPersisted, run.DeadLetterCount, shared.CleanText(run.ErrorMessage, 4000))
	return err
}

func (r *PGRepository) UpsertPaymentReconciliationIssue(ctx context.Context, issue PaymentReconciliationIssue) (bool, error) {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	issue.Details = shared.CleanText(issue.Details, 2000)
	now := time.Now()
	var issueID int64
	var status string
	var alertedAt *time.Time
	err = tx.QueryRow(ctx, `
		SELECT id, status, alerted_at
		FROM payment_reconciliation_issues
		WHERE company_id = $1 AND connection_id = $2 AND provider_reference = $3 AND issue_type = $4
		FOR UPDATE`, issue.CompanyID, issue.ConnectionID, issue.ProviderReference, issue.IssueType).Scan(&issueID, &status, &alertedAt)
	due := true
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `
			INSERT INTO payment_reconciliation_issues (
				company_id, connection_id, payment_intent_id, provider, provider_reference,
				issue_type, expected_status, observed_status, details
			) VALUES ($1,$2,NULLIF($3,0),$4,$5,$6,NULLIF($7,''),NULLIF($8,''),$9)
			RETURNING id`, issue.CompanyID, issue.ConnectionID, issue.PaymentIntentID, issue.Provider,
			issue.ProviderReference, issue.IssueType, string(issue.ExpectedStatus), issue.ObservedStatus, issue.Details).Scan(&issueID)
	} else if err == nil {
		due = status == "RESOLVED" || (alertedAt == nil || alertedAt.Before(now.Add(-time.Hour)))
		_, err = tx.Exec(ctx, `
			UPDATE payment_reconciliation_issues
			SET payment_intent_id = NULLIF($3,0), provider = $4, expected_status = NULLIF($5,''),
			    observed_status = NULLIF($6,''), details = $7, status = 'OPEN',
			    last_seen_at = $8, resolved_at = NULL, updated_at = $8
			WHERE company_id = $1 AND connection_id = $2 AND provider_reference = $9 AND issue_type = $10`,
			issue.CompanyID, issue.ConnectionID, issue.PaymentIntentID, issue.Provider,
			string(issue.ExpectedStatus), issue.ObservedStatus, issue.Details, now,
			issue.ProviderReference, issue.IssueType)
	}
	if err != nil {
		return false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return false, err
	}
	return due, nil
}

func (r *PGRepository) MarkPaymentReconciliationIssueAlerted(ctx context.Context, issue PaymentReconciliationIssue, at time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE payment_reconciliation_issues
		SET alerted_at = $5, updated_at = $5
		WHERE company_id = $1 AND connection_id = $2 AND provider_reference = $3 AND issue_type = $4 AND status = 'OPEN'`,
		issue.CompanyID, issue.ConnectionID, issue.ProviderReference, issue.IssueType, at)
	return err
}

func (r *PGRepository) ResolvePaymentReconciliationIssues(ctx context.Context, companyID, connectionID int64, providerReference string) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE payment_reconciliation_issues
		SET status = 'RESOLVED', resolved_at = NOW(), updated_at = NOW()
		WHERE company_id = $1 AND connection_id = $2 AND provider_reference = $3 AND status = 'OPEN'
		  AND issue_type IN ('PROVIDER_UNAVAILABLE', 'LOOKUP_FAILED', 'UNKNOWN_PROVIDER_STATUS', 'STATE_MISMATCH')`,
		companyID, connectionID, providerReference)
	return err
}

func (r *PGRepository) RecordConnectorDeadLetter(ctx context.Context, command OutboxCommand, cause error) error {
	if cause == nil {
		return errors.New("connectors: dead-letter cause is required")
	}
	_, err := r.pool.Exec(ctx, `
		INSERT INTO connector_dead_letter_events (
			command_id, company_id, connection_id, command_type, correlation_id, attempts, error_message
		) VALUES ($1,$2,$3,$4,$5,$6,LEFT($7,2000))
		ON CONFLICT (command_id) DO UPDATE
		SET attempts = EXCLUDED.attempts, error_message = EXCLUDED.error_message,
		    dead_lettered_at = NOW(), alerted_at = NULL, replayed_at = NULL, updated_at = NOW()`,
		command.ID, command.CompanyID, command.ConnectionID, command.CommandType,
		command.CorrelationID, command.Attempts, shared.CleanText(cause.Error(), 2000))
	return err
}

func (r *PGRepository) ListConnectorDeadLetters(ctx context.Context, limit int) ([]ConnectorDeadLetter, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := r.pool.Query(ctx, `
		SELECT d.id, d.command_id, d.company_id, d.connection_id, c.provider,
		       d.command_type, d.correlation_id, d.attempts, d.error_message,
		       d.dead_lettered_at, d.alerted_at, d.replayed_at
		FROM connector_dead_letter_events d
		JOIN connector_connections c ON c.id = d.connection_id AND c.company_id = d.company_id
		JOIN connector_outbox_commands o ON o.id = d.command_id AND o.state = 'dead_letter' -- and not sent again since
		WHERE d.replayed_at IS NULL
		ORDER BY d.alerted_at IS NOT NULL, d.dead_lettered_at ASC, d.id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]ConnectorDeadLetter, 0, limit)
	for rows.Next() {
		var item ConnectorDeadLetter
		if err := rows.Scan(&item.ID, &item.CommandID, &item.CompanyID, &item.ConnectionID,
			&item.Provider, &item.CommandType, &item.CorrelationID, &item.Attempts,
			&item.ErrorMessage, &item.DeadLetteredAt, &item.AlertedAt, &item.ReplayedAt); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (r *PGRepository) MarkConnectorDeadLetterAlerted(ctx context.Context, companyID, deadLetterID int64, at time.Time) error {
	_, err := r.pool.Exec(ctx, `
		UPDATE connector_dead_letter_events SET alerted_at = $2, updated_at = $2
		WHERE id = $1 AND company_id = $3 AND replayed_at IS NULL`, deadLetterID, at, companyID)
	return err
}

func (r *PGRepository) EnqueueOutboxCommand(ctx context.Context, input OutboxEnqueueInput) (int64, error) {
	row, err := r.queries.EnqueueOutboxCommand(ctx, sqlc.EnqueueOutboxCommandParams{
		CompanyID:     input.CompanyID,
		ConnectionID:  input.ConnectionID,
		CommandType:   input.CommandType,
		CorrelationID: input.CorrelationID,
		Payload:       input.Payload,
	})
	return row.ID, err
}

func (r *PGRepository) InsertInboxEvent(ctx context.Context, input InboxEventInput) (InboxEvent, error) {
	row, err := r.queries.InsertInboxEvent(ctx, sqlc.InsertInboxEventParams{
		CompanyID:       input.CompanyID,
		ConnectionID:    input.ConnectionID,
		ProviderEventID: input.ProviderEventID,
		RawPayload:      input.RawPayload,
	})
	if err != nil {
		return InboxEvent{}, err
	}
	return mapInboxEvent(row), nil
}

// NoteRefusal implements RefusalNotes.
func (r *PGRepository) NoteRefusal(ctx context.Context, inbox InboxEvent, problem string) error {
	return r.queries.NoteWebhookRefusal(ctx, sqlc.NoteWebhookRefusalParams{Problem: problem, ID: inbox.ID, CompanyID: inbox.CompanyID})
}

func (r *PGRepository) GetPendingOutboxCommands(ctx context.Context, limit int32) ([]OutboxCommand, error) {
	rows, err := r.queries.GetPendingOutboxCommands(ctx, limit)
	if err != nil {
		return nil, err
	}
	commands := make([]OutboxCommand, len(rows))
	for i, row := range rows {
		commands[i] = mapOutboxCommand(row)
	}
	return commands, nil
}

func (r *PGRepository) ClaimOutboxCommand(ctx context.Context, companyID, id int64) (OutboxCommand, error) {
	row, err := r.queries.ClaimOutboxCommand(ctx, sqlc.ClaimOutboxCommandParams{ID: id, CompanyID: companyID})
	if err != nil {
		return OutboxCommand{}, err
	}
	return mapOutboxCommand(row), nil
}

func (r *PGRepository) DeadLetterExhaustedOutboxCommands(ctx context.Context) ([]OutboxCommand, error) {
	rows, err := r.queries.BuryLostCommands(ctx, LostCommand)
	if err != nil {
		return nil, err
	}
	commands := make([]OutboxCommand, len(rows))
	for i, row := range rows {
		commands[i] = mapOutboxCommand(row)
	}
	return commands, nil
}

func (r *PGRepository) UpdateOutboxCommandState(ctx context.Context, update OutboxCommandStateUpdate) error {
	_, err := r.queries.UpdateOutboxCommandState(ctx, sqlc.UpdateOutboxCommandStateParams{
		CompanyID:   update.CompanyID,
		ID:          update.ID,
		State:       update.State,
		NextAttempt: pgtype.Timestamptz{Time: update.NextAttempt, Valid: true},
		Problem:     optionalText(update.Problem),
		Answer:      update.Answer,
		Unclear:     update.Unclear,
	})
	return err
}

func mapConnection(row sqlc.ConnectorConnection) Connection {
	return Connection{
		ID:          row.ID,
		CompanyID:   row.CompanyID,
		Provider:    row.Provider,
		Type:        row.Type,
		Name:        row.Name,
		SecretRef:   row.SecretRef,
		Status:      ConnectionStatus(row.Status),
		LastSync:    timestampPtr(row.LastSync),
		LastError:   textPtr(row.LastError),
		TokenExpiry: timestampPtr(row.TokenExpiry),
		CreatedAt:   row.CreatedAt.Time,
		UpdatedAt:   row.UpdatedAt.Time,

		CheckedAt:    timestampPtr(row.CheckedAt),
		FailingSince: timestampPtr(row.FailingSince),
	}
}

func mapInboxEvent(row sqlc.ConnectorInboxEvent) InboxEvent {
	return InboxEvent{
		ID:              row.ID,
		CompanyID:       row.CompanyID,
		ConnectionID:    row.ConnectionID,
		ProviderEventID: row.ProviderEventID,
		RawPayload:      row.RawPayload,
		Processed:       row.Processed,
		CreatedAt:       row.CreatedAt.Time,
		ProcessedAt:     timestampPtr(row.ProcessedAt),
	}
}

func mapOutboxCommand(row sqlc.ConnectorOutboxCommand) OutboxCommand {
	return OutboxCommand{
		ID:            row.ID,
		CompanyID:     row.CompanyID,
		ConnectionID:  row.ConnectionID,
		CommandType:   row.CommandType,
		CorrelationID: row.CorrelationID,
		Payload:       row.Payload,
		State:         row.State,
		Attempts:      int(row.Attempts),
		Uncertain:     row.Uncertain,
		NextAttempt:   row.NextAttempt.Time,
		CreatedAt:     row.CreatedAt.Time,
		UpdatedAt:     row.UpdatedAt.Time,
	}
}

func mapPaymentIntent(row sqlc.PaymentIntent) PaymentIntent {
	return PaymentIntent{
		ID:                row.ID,
		CompanyID:         row.CompanyID,
		ConnectionID:      row.ConnectionID,
		SourceType:        row.SourceType,
		SourceID:          row.SourceID,
		Amount:            numericToFloat64(row.Amount),
		Currency:          row.Currency,
		Status:            PaymentStatus(row.Status),
		ProviderReference: row.ProviderReference.String,
		ProviderObjectID:  row.ProviderObjectID.String,
		CheckoutURL:       row.CheckoutUrl.String,
		CreatedAt:         row.CreatedAt.Time,
		UpdatedAt:         row.UpdatedAt.Time,
	}
}

func numericToFloat64(value pgtype.Numeric) float64 {
	if !value.Valid {
		return 0
	}
	parsed, err := value.Float64Value()
	if err != nil || !parsed.Valid {
		return 0
	}
	return parsed.Float64
}

func numericOf(value float64) pgtype.Numeric {
	var numeric pgtype.Numeric
	_ = numeric.Scan(fmt.Sprintf("%.2f", value))
	return numeric
}

func optionalTimestamp(value *time.Time) pgtype.Timestamptz {
	if value == nil {
		return pgtype.Timestamptz{}
	}
	return pgtype.Timestamptz{Time: *value, Valid: true}
}

func timestampPtr(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	result := value.Time
	return &result
}

func optionalText(value string) pgtype.Text {
	return pgtype.Text{String: value, Valid: value != ""}
}

func textPtr(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	result := value.String
	return &result
}
