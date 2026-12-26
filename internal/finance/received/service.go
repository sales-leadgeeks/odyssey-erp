// Package received is about goods that were received and not invoiced: what each order has left on that account of the
// ledger, and clearing it when nothing more is to come.
package received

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
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Path is where the page is.
const Path = "/finance/ap/received"

var (
	// ErrNotFound means that the company has no such clearing.
	ErrNotFound = errors.New("received: not found")
	errChanged  = shared.NewValidationError("", "Isinya sudah berubah; periksa lagi / It has changed since; look again")
)

// Order is an order, or a receipt without one, with what its documents have done to the account. Receipts are above zero.
type Order struct {
	OrderID, ReceiptID                          int64 // one of them is zero
	Number, Supplier                            string
	LastDay                                     time.Time
	FirstReceipt                                *time.Time
	Received, Returned, Invoiced, Cleared, Left string // in the currency of the company
	WaitsFor                                    string // INVOICE, GOODS (or a note for them), or nothing. MOVED: its receipts are on another account
}

// Key names it in a form, together with what the page showed.
func (o Order) Key() string { return fmt.Sprintf("%d:%d:%s", o.OrderID, o.ReceiptID, o.Left) }

// Ledger posts clearings and takes them back.
type Ledger interface {
	PostClearingTx(ctx context.Context, tx pgx.Tx, id, receiptID int64, number, left string, day time.Time, actorID int64) error
	UndoClearingTx(ctx context.Context, tx pgx.Tx, id, receiptID int64, day time.Time, actorID int64) error
}

// Service knows what is left, and clears it.
type Service struct {
	pool   *pgxpool.Pool
	ledger Ledger
}

// NewService returns a service.
func NewService(pool *pgxpool.Pool, ledger Ledger) *Service {
	return &Service{pool: pool, ledger: ledger}
}

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// orders reads from the ledger itself, by the documents that have posted there, so that its sum can be compared with the
// account. Without ids it returns all that have something left.
func orders(ctx context.Context, db querier, companyID int64, orderIDs, receiptIDs []int64) ([]Order, error) {
	rows, err := db.Query(ctx, `
WITH grir AS (
	SELECT account_id AS id FROM account_mappings m WHERE m.module = 'GRN' AND m.key = 'grn.grir' AND (m.company_id = $1::bigint OR m.company_id IS NULL)
	ORDER BY m.company_id NULLS LAST LIMIT 1
), documents AS (
	SELECT 'RECEIPT' AS kind, g.po_id, g.id AS grn_id, 'PROCUREMENT.GRN' AS module, uuid_generate_v5(uuid_nil(), 'GRN:' || g.id) AS source
	FROM grns g LEFT JOIN pos o ON o.id = g.po_id JOIN warehouses w ON w.id = g.warehouse_id JOIN branches b ON b.id = w.branch_id
	WHERE COALESCE(g.company_id, o.company_id, b.company_id) = $1::bigint AND g.status = 'POSTED'
	UNION ALL
	SELECT 'RETURN', g.po_id, g.id, 'PROCUREMENT.GOODS_RETURN', uuid_generate_v5(uuid_nil(), 'ADJ:GRN-RET-' || r.id || '-' || l.id || ':' || l.product_id)
	FROM goods_return_grns r JOIN goods_return_grn_lines l ON l.goods_return_grn_id = r.id JOIN grns g ON g.id = r.grn_id WHERE r.company_id = $1::bigint
	UNION ALL
	SELECT 'INVOICE', COALESCE(i.po_id, g.po_id), i.grn_id, 'PROCUREMENT.AP_INVOICE', uuid_generate_v5(uuid_nil(), 'APINV:' || i.id)
	FROM ap_invoices i JOIN suppliers s ON s.id = i.supplier_id LEFT JOIN grns g ON g.id = i.grn_id
	WHERE COALESCE(i.company_id, s.company_id) = $1::bigint AND COALESCE(i.po_id, i.grn_id) IS NOT NULL
	UNION ALL
	SELECT 'NOTE', COALESCE(i.po_id, g.po_id), COALESCE(i.grn_id, r.grn_id), 'PROCUREMENT.AP_DEBIT_NOTE', uuid_generate_v5(uuid_nil(), 'APDN:' || n.id)
	FROM ap_debit_notes n JOIN ap_invoices i ON i.id = n.ap_invoice_id JOIN suppliers s ON s.id = i.supplier_id LEFT JOIN goods_return_grns r ON r.id = n.goods_return_grn_id LEFT JOIN grns g ON g.id = COALESCE(i.grn_id, r.grn_id)
	WHERE COALESCE(i.company_id, s.company_id) = $1::bigint AND COALESCE(i.po_id, i.grn_id, r.grn_id) IS NOT NULL
	UNION ALL
	SELECT 'CLEARING', c.po_id, c.grn_id, 'PROCUREMENT.GRIR_CLEARING', uuid_generate_v5(uuid_nil(), 'GRIRCLEAR:' || c.id) FROM grir_clearings c WHERE c.company_id = $1::bigint
), posted AS (
	SELECT d.kind, d.po_id, CASE WHEN d.po_id IS NULL THEN d.grn_id END AS grn_id, e.id AS je_id
	FROM documents d JOIN source_links s ON s.module = d.module AND s.ref_id = d.source JOIN journal_entries e ON e.id = s.je_id
	WHERE $2::bigint[] IS NULL OR d.po_id = ANY ($2) OR d.po_id IS NULL AND d.grn_id = ANY ($3::bigint[])
), entries AS (
	SELECT kind, po_id, grn_id, je_id FROM posted
	UNION ALL
	-- The journal of a voided invoice or of a clearing that was taken back.
	SELECT p.kind, p.po_id, p.grn_id, s.je_id FROM posted p JOIN journal_entries e ON e.id = p.je_id
	JOIN source_links s ON s.module = e.source_module || ':REVERSAL' AND s.ref_id = uuid_generate_v5(uuid_nil(), 'journal-reversal:' || e.id)
), sums AS (
	SELECT n.po_id, n.grn_id, MAX(e.date)::date AS last_day,
		MIN(e.date) FILTER (WHERE n.kind = 'RECEIPT')::date AS first_receipt,
		COALESCE(SUM(l.credit - l.debit) FILTER (WHERE n.kind = 'RECEIPT'), 0) AS received,
		COALESCE(SUM(l.credit - l.debit) FILTER (WHERE n.kind = 'RETURN'), 0) AS returned,
		COALESCE(SUM(l.credit - l.debit) FILTER (WHERE n.kind IN ('INVOICE', 'NOTE')), 0) AS invoiced,
		COALESCE(SUM(l.credit - l.debit) FILTER (WHERE n.kind = 'CLEARING'), 0) AS cleared,
		COALESCE(SUM(l.credit - l.debit), 0) AS rest,
		BOOL_OR(n.kind = 'RECEIPT' AND l.id IS NULL) AS moved
	FROM entries n JOIN journal_entries e ON e.id = n.je_id AND e.status = 'POSTED' LEFT JOIN journal_lines l ON l.je_id = e.id AND l.account_id = (SELECT id FROM grir)
	GROUP BY n.po_id, n.grn_id
)
SELECT COALESCE(s.po_id, 0)::bigint AS po_id, COALESCE(s.grn_id, 0)::bigint AS grn_id, COALESCE(o.number, g.number, '')::text AS number, COALESCE(v.name, '')::text AS supplier, s.last_day, s.first_receipt,
	s.received::numeric(20, 2)::text AS received, s.returned::numeric(20, 2)::text AS returned, s.invoiced::numeric(20, 2)::text AS invoiced, s.cleared::numeric(20, 2)::text AS cleared, s.rest::numeric(20, 2)::text AS rest,
	CASE
		-- An account that was chosen later has the invoice, and an earlier one the receipt.
		WHEN s.moved THEN 'MOVED'
		WHEN s.po_id IS NULL AND NOT EXISTS (SELECT 1 FROM ap_invoices i WHERE i.grn_id = s.grn_id AND i.status IN ('POSTED', 'PAID')) THEN 'INVOICE'
		WHEN EXISTS (SELECT 1 FROM po_matching_facts f WHERE f.po_id = s.po_id AND f.received_qty > f.billed_qty) THEN 'INVOICE'
		WHEN EXISTS (SELECT 1 FROM po_matching_facts f WHERE f.po_id = s.po_id AND f.received_qty < f.billed_qty) THEN 'GOODS'
		ELSE '' END AS waits_for
FROM sums s
LEFT JOIN pos o ON o.id = s.po_id AND (o.company_id = $1::bigint OR o.company_id IS NULL)
LEFT JOIN grns g ON g.id = s.grn_id
LEFT JOIN suppliers v ON v.id = COALESCE(o.supplier_id, g.supplier_id)
WHERE s.rest <> 0
ORDER BY s.first_receipt NULLS FIRST, s.po_id, s.grn_id`, companyID, orderIDs, receiptIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Order])
}

// shownOrders is how many orders fit on the page.
const shownOrders = 500

// Overview is what the account consists of.
type Overview struct {
	Orders    []Order // that were searched for, see arrange
	More      int     // that do not fit
	Left      string  // of all orders
	Account   string  // in the ledger
	Other     string  // of entries that belong to no order
	Different bool    // whether there are any
	Clearings []sqlc.ClearingsRow
}

// arrange returns the orders for the page, and how many do not fit: those that somebody can clear now, those that wait, and
// those on another account, each with the oldest first.
func arrange(all []Order, search string) ([]Order, int) {
	search = strings.ToLower(strings.TrimSpace(search))
	found := slices.DeleteFunc(slices.Clone(all), func(o Order) bool {
		return !strings.Contains(strings.ToLower(o.Number+"\n"+o.Supplier), search)
	})
	place := map[string]int{"": 0, "INVOICE": 1, "GOODS": 1, "MOVED": 2}
	slices.SortStableFunc(found, func(a, b Order) int { return place[a.WaitsFor] - place[b.WaitsFor] })
	if len(found) <= shownOrders {
		return found, 0
	}
	return found[:shownOrders], len(found) - shownOrders
}

// Overview returns what a company has left. The sums are of all orders, whatever is searched for: a number or a supplier.
func (s *Service) Overview(ctx context.Context, companyID int64, search string) (o Overview, err error) {
	if o.Orders, err = orders(ctx, s.pool, companyID, nil, nil); err != nil {
		return o, err
	}
	q := sqlc.New(s.pool)
	if o.Account, err = q.ReceivedNotInvoicedInLedger(ctx, companyID); err != nil {
		return o, err
	}
	var left fx.Decimal
	for _, order := range o.Orders {
		left = left.Add(fx.MustDecimal(order.Left))
	}
	other := fx.MustDecimal(o.Account).Sub(left)
	o.Left, o.Other, o.Different = left.Round(2).String(), other.Round(2).String(), !other.IsZero()
	o.Orders, o.More = arrange(o.Orders, search)
	o.Clearings, err = q.Clearings(ctx, companyID)
	return o, err
}

// Clear posts what is left of orders to the account for differences. keys are those of the page. Somebody has to say that
// no invoice will come for orders that still wait for one.
func (s *Service) Clear(ctx context.Context, companyID, actorID int64, keys []string, day time.Time, reason string, noInvoice bool) (int, error) {
	reason = strings.TrimSpace(reason)
	switch {
	case len(keys) == 0:
		return 0, shared.NewValidationError("", "Pilih pesanan yang akan dibersihkan / Choose the orders to clear")
	case reason == "":
		return 0, shared.NewValidationError("", "Isi alasannya / Enter the reason")
	case day.After(shared.BusinessToday()):
		return 0, shared.NewValidationError("", "Tanggalnya belum tiba / The day has not come yet")
	}
	type wanted struct {
		order, receipt int64
		left           string
	}
	list := make([]wanted, 0, len(keys))
	for _, key := range keys {
		parts := strings.Split(key, ":")
		if len(parts) != 3 {
			return 0, errChanged
		}
		order, err1 := strconv.ParseInt(parts[0], 10, 64)
		receipt, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil || (order > 0) == (receipt > 0) {
			return 0, errChanged
		}
		list = append(list, wanted{order, receipt, parts[2]})
	}
	// Two people may choose the same orders.
	slices.SortFunc(list, func(a, b wanted) int {
		return cmp.Or(cmp.Compare(a.order, b.order), cmp.Compare(a.receipt, b.receipt), cmp.Compare(a.left, b.left))
	})
	list = slices.Compact(list)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := shared.FirstTime(ctx, tx); err != nil {
			return err
		}
		q := sqlc.New(tx)
		// All orders are locked before the first journal: that one locks the month, for which whoever posts an invoice of
		// another of these orders would wait.
		first, orderIDs, receiptIDs := make([]int64, len(list)), []int64{}, []int64{}
		for i, w := range list {
			var err error
			if w.order > 0 {
				orderIDs = append(orderIDs, w.order)
				first[i], err = q.LockOrderForClearing(ctx, sqlc.LockOrderForClearingParams{ID: w.order, CompanyID: companyID})
			} else {
				receiptIDs = append(receiptIDs, w.receipt)
				first[i], err = q.LockReceiptForClearing(ctx, sqlc.LockReceiptForClearingParams{ID: w.receipt, CompanyID: companyID})
			}
			if errors.Is(err, pgx.ErrNoRows) {
				return errChanged
			}
			if err != nil {
				return err
			}
		}
		found, err := orders(ctx, tx, companyID, orderIDs, receiptIDs)
		if err != nil {
			return err
		}
		chosen := make([]Order, len(list))
		for i, w := range list {
			at := slices.IndexFunc(found, func(o Order) bool { return o.OrderID == w.order && o.ReceiptID == w.receipt && o.Left == w.left })
			if at < 0 {
				return errChanged
			}
			chosen[i] = found[at]
			if err := clearable(chosen[i], first[i], day, noInvoice); err != nil {
				return err
			}
		}
		for i, order := range chosen {
			id, err := q.AddClearing(ctx, sqlc.AddClearingParams{CompanyID: companyID, PoID: order.OrderID, GrnID: first[i], Amount: order.Left, ClearedOn: pgtype.Date{Time: day, Valid: true}, Reason: reason, ClearedBy: actorID})
			if err != nil {
				return err
			}
			if err := s.ledger.PostClearingTx(ctx, tx, id, first[i], order.Number, order.Left, day, actorID); err != nil {
				return err
			}
			if err := audit(ctx, tx, companyID, actorID, "clear", id, map[string]any{"order": order.Number, "amount": order.Left, "day": day.Format(time.DateOnly), "reason": reason, "waited_for": order.WaitsFor}); err != nil {
				return err
			}
		}
		return nil
	})
	return len(list), err
}

// clearable says why an order cannot be cleared. nothingComes means that somebody has said that what it waits for will not
// come.
func clearable(order Order, firstReceipt int64, day time.Time, nothingComes bool) error {
	n := order.Number
	switch {
	case order.WaitsFor == "MOVED":
		return shared.NewValidationError("", n+" diterima ketika pemetaan menunjuk akun lain; betulkan dengan jurnal / "+n+" was received when the mapping named another account; put it right with a journal")
	case firstReceipt == 0:
		return shared.NewValidationError("", "Belum ada barang "+n+" yang datang; batalkan fakturnya bila tidak akan datang / Nothing of "+n+" has arrived; void its invoice if nothing will")
	case order.WaitsFor == "INVOICE" && !nothingComes:
		return shared.NewValidationError("", n+" masih menunggu tagihan; centang bila tidak akan datang / "+n+" still waits for an invoice; tick the box if none will come")
	case order.WaitsFor == "GOODS" && !nothingComes:
		return shared.NewValidationError("", n+" sudah ditagih lebih banyak daripada yang ada; ia menunggu barang atau nota debit. Centang bila tidak akan datang / More of "+n+" was invoiced than is here; it waits for goods or a debit note. Tick the box if none will come")
	case day.Before(order.LastDay):
		last := order.LastDay.Format("02 Jan 2006")
		return shared.NewValidationError("", n+" punya dokumen tanggal "+last+"; pilih hari itu atau sesudahnya / "+n+" has a document of "+last+"; choose that day or a later one")
	}
	return nil
}

// Undo takes a clearing back today.
func (s *Service) Undo(ctx context.Context, companyID, actorID, id int64, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" {
		return shared.NewValidationError("", "Isi alasannya / Enter the reason")
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		row, err := sqlc.New(tx).UndoClearing(ctx, sqlc.UndoClearingParams{ID: id, CompanyID: companyID, UndoneBy: actorID, Reason: reason})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if err := s.ledger.UndoClearingTx(ctx, tx, id, row.GrnID, shared.BusinessToday(), actorID); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "undo", id, map[string]any{"reason": reason})
	})
}

func audit(ctx context.Context, tx pgx.Tx, companyID, actorID int64, action string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: "grir_clearing", EntityID: strconv.FormatInt(id, 10), Meta: meta})
}
