package credits

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// A tax invoice says what of it an advance has had before. So somebody chooses on the draft of an invoice which advances it
// uses, and that happens in the transaction that posts it, before anybody can write the tax invoice.

// Plan is an advance that an invoice in draft is to use.
type Plan struct {
	PaymentID            int64
	Number, Amount, Note string
}

// the statements about plans take the side as $1 and the company as $2.
const planned = `FROM advance_plans a JOIN payment_credits k ON k.side=$1 AND k.company_id=a.company_id AND k.id=COALESCE(a.ar_payment_id,a.ap_payment_id) WHERE a.company_id=$2 AND CASE $1 WHEN 'ar' THEN a.ar_invoice_id ELSE a.ap_invoice_id END=$3`

// Plans returns what an invoice is to use.
func (s *Service) Plans(ctx context.Context, side Side, companyID, invoiceID int64) ([]Plan, error) {
	return plans(ctx, s.pool, side, companyID, invoiceID)
}

func plans(ctx context.Context, db querier, side Side, companyID, invoiceID int64) ([]Plan, error) {
	rows, err := db.Query(ctx, `SELECT k.id,k.number,a.amount::text,a.note `+planned+` ORDER BY a.id`, side, companyID, invoiceID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Plan])
}

// draft locks an invoice that has to be in draft.
func draft(ctx context.Context, tx pgx.Tx, side Side, companyID, invoiceID int64) error {
	found, err := tx.Exec(ctx, Mover{Side: side}.sql(`SELECT 1 FROM {ar}_invoices WHERE id=$1 AND company_id=$2 AND status='DRAFT' FOR UPDATE`), invoiceID, companyID)
	if err == nil && found.RowsAffected() == 0 {
		err = ErrPlan
	}
	return err
}

// Plan lets an invoice in draft use amount of an advance once it is posted. It replaces an earlier plan for both.
func (s *Service) Plan(ctx context.Context, side Side, companyID, actorID, id, invoiceID int64, text, note string) error {
	amount, err := money(text)
	if err != nil {
		return err
	}
	note = strings.TrimSpace(note)
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := draft(ctx, tx, side, companyID, invoiceID); err != nil {
			return err
		}
		credit, open, err := free(ctx, tx, side, companyID, id)
		if err != nil {
			return err
		}
		var fits, same bool
		var number, left string
		if err := tx.QueryRow(ctx, `SELECT i.party_id=$4 AND i.currency=$5,i.number,i.balance::text,invoice_of_order(i.side,i.id,$6) FROM invoice_balances i WHERE i.side=$1 AND i.company_id=$2 AND i.id=$3`, side, companyID, invoiceID, credit.PartyID, credit.Currency, credit.OrderID).Scan(&fits, &number, &left, &same); err != nil {
			return err
		}
		if !fits || !credit.Advance {
			return ErrPlan
		}
		if credit.OrderID != 0 && !same && note == "" {
			return ErrOtherOrder
		}
		due, err := fx.ParseDecimal(left)
		if err != nil {
			return err
		}
		if amount.Cmp(open) > 0 || amount.Cmp(due) > 0 {
			return ErrTooMuch
		}
		if _, err := tx.Exec(ctx, Mover{Side: side}.sql(`INSERT INTO advance_plans(company_id,{ar}_invoice_id,{ar}_payment_id,amount,note,created_by) VALUES($1,$2,$3,$4::numeric,$5,$6)
			ON CONFLICT ({ar}_invoice_id,{ar}_payment_id) DO UPDATE SET amount=EXCLUDED.amount,note=EXCLUDED.note,created_by=EXCLUDED.created_by,created_at=NOW()`), companyID, invoiceID, id, amount.String(), note, actorID); err != nil {
			return err
		}
		return audit(ctx, tx, side, companyID, actorID, "plan", id, map[string]any{"payment": credit.Number, "invoice": number, "amount": amount.String(), "note": note})
	})
}

// Unplan takes a plan back.
func (s *Service) Unplan(ctx context.Context, side Side, companyID, actorID, id, invoiceID int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := draft(ctx, tx, side, companyID, invoiceID); err != nil {
			return err
		}
		if err := shared.ChangedBy(tx.Exec(ctx, Mover{Side: side}.sql(`DELETE FROM advance_plans WHERE company_id=$1 AND {ar}_invoice_id=$2 AND {ar}_payment_id=$3`), companyID, invoiceID, id)); err != nil {
			return err
		}
		return audit(ctx, tx, side, companyID, actorID, "unplan", id, map[string]any{"invoice_id": invoiceID})
	})
}

// Planner uses what was planned when an invoice of its side is posted.
type Planner struct {
	Service *Service
	Side    Side
}

// Hold locks the advances that an invoice is to use, before its journal locks the ledger for everybody else. The invoice has
// to be locked.
func (p Planner) Hold(ctx context.Context, tx pgx.Tx, companyID, invoiceID int64) error {
	_, err := tx.Exec(ctx, Mover{Side: p.Side}.sql(`SELECT 1 FROM {ar}_payments WHERE id IN (SELECT {ar}_payment_id FROM advance_plans WHERE company_id=$1 AND {ar}_invoice_id=$2) ORDER BY id FOR UPDATE`), companyID, invoiceID)
	return err
}

// Use uses them for the invoice, which is posted in the same transaction. All of them, or the invoice stays in draft.
func (p Planner) Use(ctx context.Context, tx pgx.Tx, companyID, invoiceID, actorID int64) error {
	list, err := plans(ctx, tx, p.Side, companyID, invoiceID)
	if err != nil {
		return err
	}
	for _, plan := range list {
		amount, err := fx.ParseDecimal(plan.Amount)
		if err != nil {
			return err
		}
		err = p.Service.settle(ctx, tx, p.Side, companyID, actorID, plan.PaymentID, invoiceID, amount, plan.Note, true)
		for _, expected := range []error{ErrTooMuch, ErrInvoice, ErrNotFound, ErrLessVAT, ErrOtherOrder, ErrWithhold} {
			if errors.Is(err, expected) {
				return fmt.Errorf("%w: %s: %s", ErrPlanned, plan.Number, err)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// GiveBack takes back that an invoice which is voided has used advances, with their VAT, on the day of the void. The invoice has
// to be locked. What else has settled it stays.
func (p Planner) GiveBack(ctx context.Context, tx pgx.Tx, companyID, invoiceID, actorID int64, why string) error {
	rows, err := tx.Query(ctx, Mover{Side: p.Side}.sql(`SELECT p.id FROM {ar}_payments p WHERE p.company_id=$1 AND p.advance_account_id IS NOT NULL AND p.reverses_id IS NULL AND NOT EXISTS (SELECT 1 FROM {ar}_payments r WHERE r.reverses_id=p.id)
		AND (SELECT SUM(a.amount) FROM {ar}_payment_allocations a WHERE a.{ar}_payment_id=p.id AND a.{ar}_invoice_id=$2)>0 AND p.id IN (SELECT a.{ar}_payment_id FROM {ar}_payment_allocations a WHERE a.{ar}_invoice_id=$2) ORDER BY p.id FOR UPDATE`), companyID, invoiceID)
	if err != nil {
		return err
	}
	used, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, id := range used {
		if err := p.Service.release(ctx, tx, p.Side, companyID, actorID, id, invoiceID, why); err != nil {
			return err
		}
	}
	return nil
}
