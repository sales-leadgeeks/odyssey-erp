package banking

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/journals"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Payments of customers and to suppliers can name the bank account through which the money went. Their journal takes the
// ledger account of that bank account in place of the one for all payments, and the movement is there when the statement
// of the bank arrives. Side is "ar" or "ap", as in the names of the tables.

// ErrOtherCurrency refuses a payment through an account in another currency.
var ErrOtherCurrency = errors.New("banking: account is in another currency")

func init() {
	shared.RegisterUserSafeMessage(ErrOtherCurrency, "Rekening bank ini dalam mata uang lain; pilih yang sama dengan pembayarannya / This bank account is in another currency; choose one in that of the payment")
}

// ofSide keeps names of tables to the two that there are.
func ofSide(side, query string) string {
	if side != "ar" {
		side = "ap"
	}
	return fmt.Sprintf(query, side)
}

// OfPayment returns the ledger account of the bank account that a payment names, or zero.
func OfPayment(ctx context.Context, tx pgx.Tx, side string, payment int64) (int64, error) {
	var ledger int64
	var usable, sameCurrency bool
	err := tx.QueryRow(ctx, ofSide(side, `SELECT b.gl_account_id,b.is_active AND a.is_active,b.currency=p.currency FROM %s_payments p JOIN bank_accounts b ON b.id=p.bank_account_id AND b.company_id=p.company_id JOIN accounts a ON a.id=b.gl_account_id WHERE p.id=$1`), payment).Scan(&ledger, &usable, &sameCurrency)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return 0, nil
	case err != nil:
		return 0, err
	case !usable:
		return 0, ErrInactive
	case !sameCurrency:
		return 0, ErrOtherCurrency
	}
	return ledger, nil
}

// Moved records the movement of the bank account that a payment names, once its journal is there: money of a customer in,
// money to a supplier out, and for refunds and reversals the opposite, as their amounts are below zero.
func Moved(ctx context.Context, tx pgx.Tx, side string, payment int64) error {
	var named, refund bool
	var reverses *int64
	if err := tx.QueryRow(ctx, ofSide(side, `SELECT bank_account_id IS NOT NULL,refunds_id IS NOT NULL,reverses_id FROM %s_payments WHERE id=$1`), payment).Scan(&named, &refund, &reverses); err != nil || !named {
		return err
	}
	of := payment
	if reverses != nil {
		of = *reverses
	}
	// The sources under which internal/integration posts them.
	module, key := map[string]string{"ar": "AR.PAYMENT", "ap": "PROCUREMENT.AP_PAYMENT"}[side], map[string]string{"ar": "ARPAY:%d", "ap": "APPAY:%d"}[side]
	if refund {
		module, key = map[string]string{"ar": "AR.REFUND", "ap": "PROCUREMENT.AP_REFUND"}[side], map[string]string{"ar": "ARREF:%d", "ap": "APREF:%d"}[side]
	}
	var journal *int64
	err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT je_id FROM source_links WHERE module=$1 AND ref_id=$2),
		(SELECT g.entity_id::bigint FROM payment_settlement_effect_links l JOIN payment_settlement_effect_links g ON g.company_id=l.company_id AND g.effect_key=l.effect_key AND g.link_type='settlement.gl_journal' WHERE $3='ap' AND l.entity_type='ap_payment' AND l.entity_id=$4::bigint::text))`,
		module, uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, key, of)), side, of).Scan(&journal)
	if err != nil {
		return err
	}
	if reverses != nil && journal != nil {
		if err := tx.QueryRow(ctx, `SELECT (SELECT je_id FROM source_links WHERE ref_id=$1)`, journals.ReversalSourceID(*journal)).Scan(&journal); err != nil {
			return err
		}
	}
	party := `(SELECT s.name FROM suppliers s WHERE s.id=p.supplier_id)`
	if side == "ar" {
		party = `(SELECT c.name FROM customers c WHERE c.id=COALESCE(p.customer_id,(SELECT i.customer_id FROM ar_invoices i WHERE i.id=p.ar_invoice_id)))`
	}
	_, err = tx.Exec(ctx, ofSide(side, `INSERT INTO bank_transactions(id,bank_account_id,date,amount,description,reference,status,gl_journal_id)
		SELECT $2,p.bank_account_id,p.paid_at::date,CASE WHEN $3='ar' THEN p.amount ELSE -p.amount END,p.number||COALESCE(' · '||`+party+`,''),p.number,'CLEARED',$4 FROM %s_payments p WHERE p.id=$1`),
		payment, movementOf(side, payment), side, journal)
	return err
}

// movementOf names the movement of a bank account that a payment has made.
func movementOf(side string, payment int64) uuid.UUID {
	return uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "bank movement:%s:%d", side, payment))
}

// Unclaimed is a row of a statement that waits for somebody to say what it is.
type Unclaimed struct {
	ID          uuid.UUID
	Bank        BankAccount
	Day         time.Time
	Amount      fx.Decimal // above zero, in the currency of the account
	Out         bool
	Description string
	Recorded    bool // an entry that was recorded here can be the same money
}

func (t Transaction) unclaimed(bank BankAccount) (Unclaimed, error) {
	amount, err := fx.ParseDecimal(t.Amount)
	if err != nil {
		return Unclaimed{}, err
	}
	if !t.Waiting() {
		return Unclaimed{}, ErrBooked
	}
	return Unclaimed{ID: t.ID, Bank: bank, Day: t.Date, Amount: positive(amount), Out: amount.Cmp(fx.Decimal{}) < 0, Description: t.Description}, bank.usable()
}

// Unclaimed returns a waiting row of a statement of a company.
func (s *Service) Unclaimed(ctx context.Context, company int64, id uuid.UUID) (u Unclaimed, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		t, bank, err := lockTransaction(ctx, tx, company, id)
		if err != nil {
			return err
		}
		if u, err = t.unclaimed(bank); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bank_transactions t JOIN bank_transactions r ON `+sameMoney+` AND r.import_run_id IS NULL WHERE t.id=$1)`, id).Scan(&u.Recorded)
	})
	return u, err
}

// Take holds a waiting row of a statement for whoever records what it is, until the transaction ends.
func (s *Service) Take(ctx context.Context, tx pgx.Tx, company int64, id uuid.UUID) (Unclaimed, error) {
	t, bank, err := lockTransaction(ctx, tx, company, id)
	if err != nil {
		return Unclaimed{}, err
	}
	return t.unclaimed(bank)
}

// MatchPayment counts a row that was taken with the movement of the payment that was recorded for it.
func (s *Service) MatchPayment(ctx context.Context, tx pgx.Tx, actor Actor, row uuid.UUID, side string, payment int64) error {
	t, _, err := lockTransaction(ctx, tx, actor.CompanyID, row)
	if err != nil {
		return err
	}
	return s.match(ctx, tx, actor, t, movementOf(side, payment))
}
