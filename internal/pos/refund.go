package pos

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/inventory"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Return is what a customer brings back.
type Return struct {
	Reason string
	// Lines are the quantities of the lines of the ticket. Without any, all that is
	// left goes back.
	Lines map[int64]int64
	// Method is how the money goes back, as far as it had come that way.
	Method string
	// Request is the name of the form, so that it counts once.
	Request string
}

// methods are the ways money comes and goes, in the order in which it goes back.
var methods = []string{"CASH", "CARD", "BANK"}

// held is the money of a ticket by one method that has not gone back yet.
type held struct {
	Method  string
	Cents   int64
	Account int64
}

func money(all []held) []Money {
	out := make([]Money, len(all))
	for i, one := range all {
		out[i] = Money{Method: one.Method, Amount: float64(one.Cents) / 100, Account: one.Account}
	}
	return out
}

func moneyLeft(ctx context.Context, tx pgx.Tx, ticketID int64) ([]held, error) {
	rows, err := tx.Query(ctx, `SELECT p.method,((SUM(p.amount)-COALESCE((SELECT SUM(b.amount) FROM pos_refund_payments b JOIN pos_refunds r ON r.id=b.refund_id WHERE r.ticket_id=$1 AND b.method=p.method),0))*100)::bigint,COALESCE(MAX(p.account_id),0)
		FROM pos_payments p WHERE p.ticket_id=$1 GROUP BY p.method ORDER BY ARRAY_POSITION($2::text[],p.method)`, ticketID, methods)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[held])
}

// share takes an amount out of what is left, first by the method that somebody chose.
func share(left []held, method string, cents int64) (back []held, short int64) {
	take := func(chosen bool) {
		for _, one := range left {
			if (one.Method == method) != chosen {
				continue
			}
			if one.Cents = min(one.Cents, cents); one.Cents > 0 {
				back, cents = append(back, one), cents-one.Cents
			}
		}
	}
	take(true)
	take(false)
	return back, cents
}

// Refund gives money back, the cash out of the drawer that is open at the terminal of
// the sale, takes the goods back at the cost at which they left, and posts it. A ticket
// that is only paid in part is voided: it has moved nothing.
func (t *Till) Refund(ctx context.Context, c Cashier, ticketID int64, in Return) (Ticket, error) {
	reason := shared.CleanText(strings.TrimSpace(in.Reason), 500)
	if reason == "" {
		return Ticket{}, ErrReason
	}
	var sold Ticket
	var moved []inventory.AdjustmentInput
	err := t.inTx(ctx, func(tx pgx.Tx) error {
		var err error
		if sold, err = ticket(ctx, tx, c.CompanyID, ticketID); err != nil {
			return err
		}
		if in.Request != "" {
			var known bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pos_refunds WHERE ticket_id=$1 AND request=$2)`, ticketID, in.Request).Scan(&known); err != nil {
				return err
			}
			if known {
				return ErrRecorded
			}
		}
		completed := sold.Status == "COMPLETED"
		if !completed && (sold.Status != "DRAFT" || sold.PaidCents == 0 || len(in.Lines) > 0) {
			return ErrInvalidState
		}
		left, err := moneyLeft(ctx, tx, ticketID)
		if err != nil {
			return err
		}
		session, open := sold.SessionID, true
		err = tx.QueryRow(ctx, `SELECT s.id FROM pos_sessions s WHERE s.terminal_id=(SELECT terminal_id FROM pos_sessions WHERE id=$1) AND s.status='OPEN' ORDER BY (s.id=$1) DESC,s.id DESC LIMIT 1 FOR SHARE`, sold.SessionID).Scan(&session)
		if errors.Is(err, pgx.ErrNoRows) {
			open = false
		} else if err != nil {
			return err
		}
		var refund int64
		if err := tx.QueryRow(ctx, `INSERT INTO pos_refunds(ticket_id,session_id,cash_amount,reason,created_by,request) VALUES($1,$2,0,$3,$4,NULLIF($5,'')) RETURNING id`, ticketID, session, reason, c.UserID, in.Request).Scan(&refund); err != nil {
			return err
		}
		event := RefundPostedEvent{TicketID: ticketID, RefundID: refund, ActorID: c.UserID, Whole: true}
		back := left
		sold.Status = "VOID"
		if completed {
			var all bool
			var gross, taxes int64
			if all, event.Whole, gross, taxes, err = linesBack(ctx, tx, refund, ticketID, in.Lines); err != nil {
				return err
			}
			sold.Status = "COMPLETED"
			if all {
				sold.Status = "REFUNDED"
			} else {
				var short int64
				if back, short = share(left, in.Method, gross); short > 0 {
					return ErrInvalidAmount
				}
			}
			event.Gross, event.Tax = float64(gross)/100, float64(taxes)/100
		}
		back = slices.DeleteFunc(back, func(part held) bool { return part.Cents <= 0 })
		event.Money, sold.Returned = money(back), []MethodCents{}
		for _, part := range back {
			sold.Returned = append(sold.Returned, MethodCents{Method: part.Method, Cents: part.Cents})
			if part.Method == "CASH" {
				if !open {
					return ErrNoDrawer
				}
				if _, err := tx.Exec(ctx, `UPDATE pos_refunds SET cash_amount=$2/100.0 WHERE id=$1`, refund, part.Cents); err != nil {
					return err
				}
			}
			if _, err := tx.Exec(ctx, `INSERT INTO pos_refund_payments(refund_id,method,amount,account_id) VALUES($1,$2,$3/100.0,NULLIF($4::bigint,0))`, refund, part.Method, part.Cents, part.Account); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE pos_tickets SET status=$2 WHERE id=$1 AND status<>$2`, ticketID, sold.Status); err != nil || !completed {
			return err
		}
		if moved, err = goodsBack(ctx, tx, refund, c.UserID); err != nil {
			return err
		}
		if len(moved) > 0 {
			if _, err := t.stock.PostAdjustmentsTx(ctx, tx, moved); err != nil {
				return err
			}
		}
		return t.ledger.HandlePOSRefunded(ctx, tx, event)
	})
	if err != nil {
		return Ticket{}, err
	}
	for _, move := range moved {
		t.stock.RecordAdjustmentAudit(ctx, move)
	}
	return sold, nil
}

// linesBack writes down what comes back, so many of the unit of each line, or all that is left. Price and tax of a line are divided by its quantity
// without losing a cent: what is left takes the rest. all says that nothing stays, and whole that it all came back
// at once.
func linesBack(ctx context.Context, tx pgx.Tx, refund, ticketID int64, wanted map[int64]int64) (all, whole bool, gross, taxes int64, err error) {
	lines, quantities := make([]int64, 0, len(wanted)), make([]int64, 0, len(wanted))
	for line, quantity := range wanted {
		if quantity < 0 {
			return false, false, 0, 0, ErrInvalidAmount
		}
		if quantity > 0 {
			lines, quantities = append(lines, line), append(quantities, quantity)
		}
	}
	if len(wanted) > 0 && len(lines) == 0 {
		return false, false, 0, 0, ErrInvalidAmount
	}
	var uneven bool // a third of a kilo is no quantity: with the two others it is
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pos_ticket_lines l JOIN UNNEST($2::bigint[],$3::bigint[]) AS w(line,quantity) ON w.line=l.id WHERE l.ticket_id=$1 AND MOD(w.quantity*l.written_num*10000,l.written_den)<>0)`, ticketID, lines, quantities).Scan(&uneven); err != nil || uneven {
		return false, false, 0, 0, cmp.Or(err, ErrUneven)
	}
	written, err := tx.Exec(ctx, `INSERT INTO pos_refund_lines(refund_id,ticket_line_id,quantity,amount,tax_amount)
		SELECT $1,l.id,b.quantity,ROUND((COALESCE(l.written_qty*l.written_price,l.quantity*l.unit_price)-l.discount)*(g.quantity+b.quantity)/l.quantity,2)-g.amount,ROUND(l.tax_amount*(g.quantity+b.quantity)/l.quantity,2)-g.tax
		FROM pos_ticket_lines l
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(quantity),0) AS quantity,COALESCE(SUM(amount),0) AS amount,COALESCE(SUM(tax_amount),0) AS tax FROM pos_refund_lines WHERE ticket_line_id=l.id) g
		LEFT JOIN UNNEST($3::bigint[],$4::bigint[]) AS w(line,quantity) ON w.line=l.id
		CROSS JOIN LATERAL (SELECT CASE WHEN CARDINALITY($3::bigint[])=0 THEN l.quantity-g.quantity ELSE w.quantity*COALESCE(l.written_num,1)/COALESCE(l.written_den,1) END AS quantity) b
		WHERE l.ticket_id=$2 AND b.quantity>0`, refund, ticketID, lines, quantities)
	if err != nil {
		return false, false, 0, 0, err
	}
	if len(lines) > 0 && written.RowsAffected() != int64(len(lines)) {
		return false, false, 0, 0, ErrNotFound
	}
	var tooMany, old bool
	err = tx.QueryRow(ctx, `SELECT COALESCE(BOOL_OR(x.back>l.quantity),FALSE),COALESCE(BOOL_AND(x.back=l.quantity),TRUE),COALESCE(BOOL_AND(x.now=l.quantity),TRUE),(COALESCE(SUM(x.price+x.tax),0)*100)::bigint,(COALESCE(SUM(x.tax),0)*100)::bigint,COALESCE(BOOL_OR(t.completed_at IS NULL),FALSE)
		FROM pos_ticket_lines l JOIN pos_tickets t ON t.id=l.ticket_id
		CROSS JOIN LATERAL (SELECT COALESCE(SUM(quantity),0) AS back,COALESCE(SUM(quantity) FILTER (WHERE refund_id=$1),0) AS now,SUM(amount) FILTER (WHERE refund_id=$1) AS price,SUM(tax_amount) FILTER (WHERE refund_id=$1) AS tax FROM pos_refund_lines WHERE ticket_line_id=l.id) x
		WHERE l.ticket_id=$2`, refund, ticketID).Scan(&tooMany, &all, &whole, &gross, &taxes, &old)
	switch {
	case err != nil:
	case tooMany:
		err = ErrTooMany
	case old && !whole: // it booked no tax, and a whole refund reverses what it did book
		err = ErrOldTicket
	}
	return all, whole, gross, taxes, err
}

// goodsBack turns round what the sale has moved, as far as a refund brings it back. An earlier release could
// complete a ticket whose goods never left stock.
func goodsBack(ctx context.Context, tx pgx.Tx, refund, actorID int64) ([]inventory.AdjustmentInput, error) {
	rows, err := tx.Query(ctx, `SELECT l.id,x.code,l.product_id,r.quantity::float8,m.warehouse_id FROM pos_refund_lines r JOIN pos_ticket_lines l ON l.id=r.ticket_line_id JOIN pos_tickets t ON t.id=l.ticket_id JOIN pos_sessions s ON s.id=t.session_id JOIN pos_terminals m ON m.id=s.terminal_id
			JOIN inventory_tx x ON x.code='POS-SALE-'||t.id||'-'||l.id
		WHERE r.refund_id=$1 AND m.warehouse_id IS NOT NULL ORDER BY l.id`, refund)
	if err != nil {
		return nil, err
	}
	var back []inventory.AdjustmentInput
	var line, product, warehouse int64
	var sale string
	var quantity float64
	_, err = pgx.ForEachRow(rows, []any{&line, &sale, &product, &quantity, &warehouse}, func() error {
		back = append(back, inventory.AdjustmentInput{Code: fmt.Sprintf("POS-REFUND-%d-%d", refund, line), CostOf: sale, WarehouseID: warehouse, ProductID: product, Qty: quantity, Note: "POS refund", ActorID: actorID, RefModule: "POS"})
		return nil
	})
	return back, err
}

// Accept takes note of what a drawer had too much or too little, and posts it unless somebody has
// done so already. Neither its cashier nor who counted it can do this.
func (t *Till) Accept(ctx context.Context, c Cashier, sessionID int64, day time.Time, note string, booked bool) error {
	if note = shared.CleanText(strings.TrimSpace(note), 500); note == "" {
		return ErrReason
	}
	return t.inTx(ctx, func(tx pgx.Tx) error {
		var differenceCents int64
		var own, accepted, closed bool
		var opened time.Time
		err := tx.QueryRow(ctx, `SELECT (COALESCE(variance,0)*100)::bigint,$3 IN (cashier_id,COALESCE(closed_by,cashier_id)),accepted_at IS NOT NULL,status='CLOSED',opened_at FROM pos_sessions WHERE id=$1 AND company_id=$2 FOR UPDATE`, sessionID, c.CompanyID, c.UserID).Scan(&differenceCents, &own, &accepted, &closed, &opened)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return err
		case !closed || differenceCents == 0:
			return ErrNoDifference
		case accepted:
			return ErrAccepted
		case own:
			return ErrOwnDrawer
		case !booked && (day.Before(shared.BusinessDate(opened)) || day.After(shared.BusinessToday())):
			return ErrDrawerDay
		}
		if _, err := tx.Exec(ctx, `UPDATE pos_sessions SET accepted_by=$2,accepted_at=NOW(),accepted_note=$3 WHERE id=$1`, sessionID, c.UserID, note); err != nil {
			return err
		}
		if !booked {
			if err := t.ledger.HandleDrawerAccepted(ctx, tx, DrawerPostedEvent{SessionID: sessionID, ActorID: c.UserID, Difference: float64(differenceCents) / 100, Day: day}); err != nil {
				return err
			}
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: c.CompanyID, ActorID: c.UserID, Action: "pos.difference.accepted", Entity: "pos_session", EntityID: strconv.FormatInt(sessionID, 10), Meta: map[string]any{"cents": differenceCents, "note": note, "booked_before": booked}})
	})
}
