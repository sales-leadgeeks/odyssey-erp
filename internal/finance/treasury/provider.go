package treasury

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/finance/automation"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/payments"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Opens is the first moment from now on in which the bank takes payments.
func (p PaymentPolicy) Opens(now time.Time) time.Time {
	at := now.In(shared.BusinessLocation)
	for range 400 { // more holidays than days
		if p.Closed(at) == nil {
			return at
		}
		at = time.Date(at.Year(), at.Month(), at.Day()+1, 0, 0, 0, 0, at.Location())
	}
	return at
}

// MaySend looks at a payment of a batch in the last moment before it goes to a provider. Since the batch was sent, the
// account may have been put on hold and the bank may have closed.
func (r *PGRepository) MaySend(ctx context.Context, execution payments.PaymentExecution) error {
	reference := execution.Instruction.Reference
	batchID, itemID, err := treasuryBatchItemIDs(reference.ObjectID)
	if err != nil {
		return err
	}
	var onItsWay, connected, payable bool
	err = r.pool.QueryRow(ctx, `SELECT b.status='PROCESSING' AND t.status='ACTIVE',EXISTS (SELECT 1 FROM connector_connections c WHERE c.id=$4 AND c.company_id=b.company_id AND c.status<>'disabled'),a.verification_status='VERIFIED' AND NOT a.hold_payments AND a.effective_from<=NOW() AND (a.effective_to IS NULL OR a.effective_to>=NOW()) AND a.currency=b.currency
		FROM treasury_payment_batches b JOIN treasury_payment_batch_items t ON t.batch_id=b.id JOIN treasury_supplier_bank_accounts a ON a.id=t.bank_account_id AND a.company_id=b.company_id
		WHERE b.id=$1 AND b.company_id=$2 AND t.id=$3`, batchID, reference.Connection.CompanyID, itemID, reference.Connection.ConnectionID).Scan(&onItsWay, &connected, &payable)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || err == nil && !onItsWay:
		return &payments.NotSent{Why: "Tidak dikirim: pembayaran ini sudah tidak ada dalam batch / Not sent: this payment is no longer in the batch"}
	case err != nil:
		return fmt.Errorf("treasury: look at a payment before it is sent: %w", err)
	case !connected:
		return &payments.NotSent{Why: "Tidak dikirim: koneksi ke penyedia dimatikan / Not sent: the connection to the provider is switched off"}
	case !payable:
		return &payments.NotSent{Why: "Tidak dikirim: rekening pemasok ditahan, ditutup, atau belum disetujui / Not sent: the account of the supplier is on hold, closed, or not approved"}
	}
	policy, err := r.GetPaymentPolicy(ctx, reference.Connection.CompanyID)
	if err != nil {
		return err
	}
	now := time.Now()
	if closed := policy.Closed(now); closed != nil {
		return &automation.Postponed{Until: policy.Opens(now), Why: shared.UserMessage(closed)}
	}
	return nil
}

// FinishPayments ends the payments of batches that did not go out or that a provider did not make, so that their
// invoices can be paid some other way, and the batches of which nothing is on its way any more.
func (r *PGRepository) FinishPayments(ctx context.Context) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE treasury_payment_batch_items t SET status=CASE WHEN EXISTS (SELECT 1 FROM payment_settlement_results s WHERE s.company_id=e.company_id AND s.instruction_id=e.object_id AND s.effect_applied) THEN 'SETTLED' ELSE 'FAILED' END
			FROM treasury_payment_batches b,payment_executions e
			WHERE b.id=t.batch_id AND b.status='PROCESSING' AND t.status='ACTIVE' AND e.company_id=b.company_id AND e.object_id='treasury-batch-'||b.id||'-item-'||t.id AND e.state IN ('FAILED','CANCELLED')`); err != nil {
			return fmt.Errorf("treasury: end payments: %w", err)
		}
		_, err := tx.Exec(ctx, `UPDATE treasury_payment_batches b SET status=CASE WHEN EXISTS (SELECT 1 FROM treasury_payment_batch_items t WHERE t.batch_id=b.id AND t.status='SETTLED') THEN 'SETTLED' ELSE 'CANCELLED' END,
			settled_at=CASE WHEN EXISTS (SELECT 1 FROM treasury_payment_batch_items t WHERE t.batch_id=b.id AND t.status='SETTLED') THEN NOW() END,updated_at=NOW()
			WHERE b.status='PROCESSING' AND NOT EXISTS (SELECT 1 FROM treasury_payment_batch_items t WHERE t.batch_id=b.id AND t.status='ACTIVE')`)
		return err
	})
}

// Payouts is what people do with single payments of a batch that go through a provider.
type Payouts struct {
	*BatchExecutionEnqueuer
	service *Service
	pool    *pgxpool.Pool
}

// NewPayouts returns them.
func NewPayouts(enqueuer *BatchExecutionEnqueuer, service *Service, pool *pgxpool.Pool) *Payouts {
	return &Payouts{BatchExecutionEnqueuer: enqueuer, service: service, pool: pool}
}

// PayoutConnectionType is what connections of the providers are called that pay suppliers.
const PayoutConnectionType = "payout"

// Connection is a provider through which a company can pay.
type Connection struct {
	ID   int64
	Name string
}

// Connections lists the providers through which a company can pay now, and nothing when it does not want to.
func (p *Payouts) Connections(ctx context.Context, companyID int64) ([]Connection, error) {
	rows, err := p.pool.Query(ctx, `SELECT c.id,c.name||' ('||c.provider||')' FROM connector_connections c JOIN finance_automation_settings s ON s.company_id=c.company_id AND s.payment_scheduling_enabled AND s.payment_execution_enabled
		WHERE c.company_id=$1 AND c.type=$2 AND c.status='healthy' ORDER BY c.name,c.id`, companyID, PayoutConnectionType)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Connection])
}

// Send sends an approved batch through a provider, or once more what has not gone out of one that is on its way.
func (p *Payouts) Send(ctx context.Context, companyID, batchID, connectionID, actorID int64) (ExecutionBatchResult, error) {
	if connectionID > 0 {
		// Nothing of an approved batch has gone out, so it may still go another way.
		done, err := p.pool.Exec(ctx, `UPDATE treasury_payment_batches b SET payment_connection_id=c.id FROM connector_connections c
			WHERE b.id=$1 AND b.company_id=$2 AND b.status='APPROVED' AND c.id=$3 AND c.company_id=$2 AND c.type=$4 AND c.status='healthy'`, batchID, companyID, connectionID, PayoutConnectionType)
		if err != nil {
			return ExecutionBatchResult{}, err
		}
		if done.RowsAffected() == 0 {
			return ExecutionBatchResult{}, refuse("Batch harus disetujui dan penyedia pembayaran harus terhubung / The batch has to be approved and the payment provider connected")
		}
	}
	return p.service.ExecuteBatch(ctx, companyID, batchID, actorID)
}

// What people can do with a payment.
const (
	StopPayment   = "stop"   // before it goes out, or while the provider has not made it
	FoundPayment  = "found"  // the provider has it, under a number
	AbsentPayment = "absent" // the provider does not have it, or will not pay the rest
)

// Decide does one of them.
func (p *Payouts) Decide(ctx context.Context, companyID, batchID, itemID, actorID int64, what, number string) error {
	batch, err := p.repo.GetPaymentBatch(ctx, companyID, batchID)
	if err != nil {
		return err
	}
	if batch.Status != "PROCESSING" || batch.PaymentConnectionID == nil {
		return ErrBatchOnItsWay
	}
	connection, err := p.connectionResolver(ctx, companyID, *batch.PaymentConnectionID)
	if err != nil {
		return err
	}
	reference := automation.ExternalReference{Connection: connection, ObjectType: "treasury_payment_item", ObjectID: fmt.Sprintf("treasury-batch-%d-item-%d", batchID, itemID)}
	execution, err := p.coordinator.Get(ctx, reference)
	if errors.Is(err, payments.ErrExecutionNotFound) {
		return pgx.ErrNoRows
	}
	if err != nil {
		return err
	}
	// Once the provider has paid, nobody can say that it has not, also while the books do not have it. The provider is asked
	// first: what is booked between this and the end changes the payment, and the end then fails.
	if what != StopPayment && execution.State == payments.StateAmbiguous && time.Since(execution.UpdatedAt) < 2*time.Minute {
		return refuse("Pembayaran ini mungkin masih dalam perjalanan ke penyedia; coba lagi setelah dua menit / This payment may still be on its way to the provider; try again after two minutes")
	}
	paidUnbooked := refuse("Penyedia sudah membayar, dan pembayarannya belum dibukukan; tunggu beberapa menit, lalu lihat Operasi pembayaran / The provider has paid, and the payment is not booked yet; wait some minutes, then see Payment operations")
	if what == AbsentPayment {
		says, known, err := p.coordinator.Known(ctx, execution)
		if err != nil {
			return inWords(err)
		}
		if known && (says.Status == payments.SettlementStatusSettled || says.Status == payments.SettlementStatusPartial) {
			var news bool
			if err := p.pool.QueryRow(ctx, `SELECT $3::numeric>COALESCE((SELECT SUM(amount) FROM payment_settlement_effect_links WHERE company_id=$1 AND entity_type='ap_payment' AND result_id IN (SELECT result_id FROM payment_settlement_results WHERE company_id=$1 AND instruction_id=$2)),0)`, companyID, reference.ObjectID, says.SettledAmount.Amount.String()).Scan(&news); err != nil {
				return err
			}
			if news {
				return paidUnbooked
			}
		}
	}
	var paid bool
	if err := p.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_settlement_results WHERE company_id=$1 AND instruction_id=$2 AND state IN ('SETTLED','PARTIALLY_SETTLED') AND NOT effect_applied)`, companyID, reference.ObjectID).Scan(&paid); err != nil {
		return err
	}
	if paid {
		return paidUnbooked
	}
	switch what {
	case StopPayment:
		if execution.State == payments.StateAmbiguous || execution.State == payments.StatePartiallySettled {
			return refuse("Cari dahulu pembayaran ini di penyedia / Look for this payment at the provider first")
		}
		execution, err = p.coordinator.Cancel(ctx, reference, actorID)
	case FoundPayment:
		execution, err = p.coordinator.Found(ctx, reference, number)
	default:
		// To say that nothing was paid frees the invoice, so it is not for whoever sent the payment.
		settings, settingsErr := p.service.automationSettings.Settings(ctx, companyID)
		if settingsErr != nil {
			return settingsErr
		}
		if settings.PaymentExecutorSeparationEnabled && execution.ExecutorID == actorID {
			return refuse("Minta orang lain memeriksanya di penyedia: Anda yang mengirim pembayaran ini / Ask somebody else to look at the provider: you sent this payment")
		}
		execution, err = p.coordinator.Absent(ctx, execution, actorID)
	}
	if err != nil {
		return inWords(err)
	}
	if err := shared.RecordAudit(ctx, p.pool, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "payment_" + what, Entity: batchEntity, EntityID: strconv.FormatInt(batchID, 10), Meta: map[string]any{"item_id": itemID, "state": string(execution.State), "number": number}}); err != nil {
		return err
	}
	return p.repo.(*PGRepository).FinishPayments(ctx)
}

// inWords shows people what a provider answers.
func inWords(err error) error {
	var said *automation.ProviderError
	if errors.As(err, &said) && !errors.Is(err, payments.ErrLookupRequired) {
		return refuse("Penyedia menjawab: " + said.Message + " / The provider answers: " + said.Message)
	}
	return err
}

func init() {
	shared.RegisterUserSafeMessage(payments.ErrOtherPayment, "Nomor ini milik pembayaran lain di penyedia: keterangan atau jumlahnya tidak sama / At the provider this number is another payment: its reference or amount differs")
	shared.RegisterUserSafeMessage(payments.ErrLookupRequired, "Penyedia tidak mengenal nomor ini atau tidak menjawab / The provider does not know this number, or does not answer")
	shared.RegisterUserSafeMessage(payments.ErrInvalidTransition, "Pembayaran ini sudah berubah; muat ulang halamannya / This payment has changed; load the page again")
	shared.RegisterUserSafeMessage(payments.ErrExecutionConflict, "Pembayaran ini sedang dikirim; muat ulang halamannya / This payment is just being sent; load the page again")
	shared.RegisterUserSafeMessage(payments.ErrCancellationPending, "Penyedia belum menjawab apakah pembayaran ini dibatalkan / The provider has not said yet whether this payment is cancelled")
	shared.RegisterUserSafeMessage(payments.ErrInvalidInstruction, "Tulis nomor pembayaran di penyedia / Enter the number of the payment at the provider")
}
