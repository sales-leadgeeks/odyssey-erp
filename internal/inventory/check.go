package inventory

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Every movement changes the balance, the stock card and the lots in one transaction. This finds stock where they do
// not agree all the same: from earlier releases, imports, or corrections by hand.

var (
	errNoDifference = shared.NewValidationError("", "Selisih ini sudah berubah atau sudah tidak ada; lihat daftarnya sekarang / This difference has changed or is gone; see the list as it is now")
	errNoReason     = shared.NewValidationError("", "Tuliskan asal selisih ini / Say where the difference comes from")
)

// Difference is stock of a product in a warehouse that does not agree with how it came about.
type Difference struct {
	CompanyID   int64
	WarehouseID int64
	ProductID   int64
	Warehouse   string
	Product     string
	Sku         string
	// Kind is MOVEMENTS when the quantity is not that of all movements, COST when the average cost is not that of the
	// last one, and LOTS when the lots together hold more than the stock.
	Kind     string
	Stock    string
	Expected string
}

// differences is about company $1, product $2 and warehouse $3, 0 for all. A movement that leaves less than 0.0001 leaves nothing, so quantities
// may differ by a little.
const differences = `WITH moved AS (
	SELECT c.warehouse_id, c.product_id, SUM(c.qty_in - c.qty_out) AS qty, (ARRAY_AGG(c.balance_cost ORDER BY c.id DESC))[1] AS cost
	FROM inventory_cards c JOIN warehouses w ON w.id = c.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE ($1 = 0 OR b.company_id = $1) AND ($2 = 0 OR c.product_id = $2) AND ($3 = 0 OR c.warehouse_id = $3) GROUP BY 1, 2
), lots AS (
	SELECT warehouse_id, product_id, SUM(qty_on_hand) AS qty FROM inventory_lots WHERE qty_on_hand > 0 AND ($2 = 0 OR product_id = $2) GROUP BY 1, 2
), stock AS (
	SELECT COALESCE(s.warehouse_id, m.warehouse_id) AS warehouse_id, COALESCE(s.product_id, m.product_id) AS product_id,
		COALESCE(s.qty, 0) AS qty, COALESCE(s.avg_cost, 0) AS cost, COALESCE(m.qty, 0) AS moved, COALESCE(m.cost, 0) AS moved_cost
	FROM (SELECT * FROM inventory_balances WHERE ($2 = 0 OR product_id = $2) AND ($3 = 0 OR warehouse_id = $3)) s FULL JOIN moved m ON m.warehouse_id = s.warehouse_id AND m.product_id = s.product_id
)
SELECT b.company_id, s.warehouse_id, s.product_id, w.name, p.name, p.sku, k.kind, TRIM_SCALE(k.stock)::text, TRIM_SCALE(k.expected)::text
FROM stock s JOIN warehouses w ON w.id = s.warehouse_id JOIN branches b ON b.id = w.branch_id JOIN products p ON p.id = s.product_id
LEFT JOIN lots l ON l.warehouse_id = s.warehouse_id AND l.product_id = s.product_id
CROSS JOIN LATERAL (VALUES (1, 'MOVEMENTS', s.qty, s.moved, ABS(s.qty - s.moved) > 0.001), (2, 'COST', s.cost, s.moved_cost, s.qty > 0 AND s.cost <> s.moved_cost AND ABS(s.qty - s.moved) <= 0.001),
	(3, 'LOTS', s.qty, COALESCE(l.qty, 0), COALESCE(l.qty, 0) > GREATEST(s.qty, 0) + 0.001)) k(rank, kind, stock, expected, wrong)
WHERE k.wrong AND ($1 = 0 OR b.company_id = $1) ORDER BY b.company_id, w.name, p.name, s.product_id, k.rank`

type reader interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// Differences lists what does not agree in a company, or in all of them for 0.
func Differences(ctx context.Context, db reader, companyID int64) ([]Difference, error) {
	return differencesOf(ctx, db, companyID, 0, 0)
}

func differencesOf(ctx context.Context, db reader, companyID, productID, warehouseID int64) ([]Difference, error) {
	rows, err := db.Query(ctx, differences, companyID, productID, warehouseID)
	if err != nil {
		return nil, fmt.Errorf("compare stock with movements: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Difference])
}

// TellAboutDifferences tells those who may change the stock of a company what does not agree there: at once when that
// is something else than before, and once a week as long as it stays. It returns how many differences there are.
func TellAboutDifferences(ctx context.Context, pool *pgxpool.Pool, notifier Notifier) (int, error) {
	found, err := Differences(ctx, pool, 0)
	if err != nil {
		return 0, err
	}
	var failures []error
	year, week := shared.BusinessToday().ISOWeek()
	for rest := found; len(rest) > 0; {
		company, n, names, state := rest[0].CompanyID, 0, []string{}, fnv.New64a()
		for ; n < len(rest) && rest[n].CompanyID == company; n++ {
			d := rest[n]
			_, _ = fmt.Fprintln(state, d.WarehouseID, d.ProductID, d.Kind, d.Stock, d.Expected)
			if n < 5 {
				names = append(names, fmt.Sprintf("%s (%s)", d.Product, d.Warehouse))
			}
		}
		rest = rest[n:]
		list := strings.Join(names, "; ")
		if n > len(names) {
			list += fmt.Sprintf(" (+%d)", n-len(names))
		}
		people, err := notifications.PeopleWith(ctx, pool, company, shared.PermInventoryEdit)
		for _, person := range people {
			err = errors.Join(err, notifier.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeStockDiffers, DedupeKey: fmt.Sprintf("stock-differs:%d:%d-%d:%x", company, year, week, state.Sum64()),
				URL: shared.InCompany("/inventory/check", company), Title: "Stok tidak sama dengan mutasinya / Stock does not agree with its movements", Body: notifications.Plain(list)}))
		}
		failures = append(failures, err)
	}
	return len(found), errors.Join(failures...)
}

// Reconcile writes the difference of a product in a warehouse down as a movement, so that the movements lead to the
// stock as it is. Quantity, cost and value of the stock stay, and nothing reaches the ledger. The movement is on the
// stock card only and has no lines: nothing came or went, so it is no receipt for FIFO, and no lot or serial number
// moved with it. d is what somebody saw.
func (r *Repository) Reconcile(ctx context.Context, actorID int64, d Difference, reason string) error {
	if reason = strings.TrimSpace(reason); reason == "" {
		return errNoReason
	}
	return r.WithTx(ctx, func(ctx context.Context, repo TxRepository) error {
		tx := repo.PGXTx()
		if _, err := repo.GetBalanceForUpdate(ctx, d.WarehouseID, d.ProductID); err != nil {
			return err
		}
		found, err := differencesOf(ctx, tx, d.CompanyID, d.ProductID, d.WarehouseID)
		if err != nil {
			return err
		}
		still := false
		for _, now := range found {
			still = still || now.Kind == d.Kind && now.Stock == d.Stock && now.Expected == d.Expected
		}
		if !still || d.Kind == "LOTS" { // lots are counted on their own page
			return errNoDifference
		}
		var id int64
		if err := tx.QueryRow(ctx, `WITH stock AS (
			SELECT s.qty, s.avg_cost, s.qty - COALESCE((SELECT SUM(c.qty_in - c.qty_out) FROM inventory_cards c WHERE c.warehouse_id = $1 AND c.product_id = $2), 0) AS missing
			FROM inventory_balances s WHERE s.warehouse_id = $1 AND s.product_id = $2
		), moved AS (
			INSERT INTO inventory_tx (code, tx_type, warehouse_id, ref_module, note, posted_at, created_by, company_id)
			SELECT 'CHECK-' || nextval('inventory_tx_id_seq'), 'ADJUST', $1, 'INVENTORY.CHECK', $3, NOW(), $4, $5 FROM stock RETURNING id, code
		)
		INSERT INTO inventory_cards (warehouse_id, product_id, tx_id, tx_code, tx_type, qty_in, qty_out, balance_qty, unit_cost, balance_cost, posted_at, note)
		SELECT $1, $2, m.id, m.code, 'ADJUST', GREATEST(s.missing, 0), GREATEST(-s.missing, 0), s.qty, s.avg_cost, s.avg_cost, NOW(), $3 FROM moved m, stock s RETURNING tx_id`,
			d.WarehouseID, d.ProductID, reason, actorID, d.CompanyID).Scan(&id); err != nil {
			return fmt.Errorf("write a difference down: %w", err)
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: d.CompanyID, ActorID: actorID, Action: "reconcile", Entity: "inventory_tx", EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{
			"warehouse_id": d.WarehouseID, "product_id": d.ProductID, "kind": d.Kind, "stock": d.Stock, "movements": d.Expected, "reason": reason,
		}})
	})
}

func (h *Handler) showCheck(w http.ResponseWriter, r *http.Request) {
	found, err := Differences(r.Context(), h.pool, sessionCompany(r))
	if err != nil {
		h.logger.Error("compare stock with movements", slog.Any("error", err))
		http.Error(w, "Gagal membandingkan stok / The stock could not be compared", http.StatusInternalServerError)
		return
	}
	const shown = 500
	h.render(w, r, "pages/inventory/check.html", map[string]any{"Differences": found[:min(len(found), shown)], "More": max(len(found)-shown, 0), "Checked": time.Now()}, http.StatusOK)
}

func (h *Handler) reconcile(w http.ResponseWriter, r *http.Request) {
	number := func(name string) int64 {
		id, _ := strconv.ParseInt(r.PostFormValue(name), 10, 64)
		return id
	}
	d := Difference{CompanyID: sessionCompany(r), WarehouseID: number("warehouse_id"), ProductID: number("product_id"), Kind: r.PostFormValue("kind"), Stock: r.PostFormValue("stock"), Expected: r.PostFormValue("expected")}
	err := h.lots.Reconcile(r.Context(), currentUserID(shared.SessionFromContext(r.Context())), d, r.PostFormValue("reason"))
	message := shared.FlashMessage{Kind: "success", Message: "Selisih dicatat sebagai mutasi / The difference was written down as a movement"}
	if err != nil {
		h.logger.Warn("write a difference down", slog.Any("error", err))
		message = shared.FlashMessage{Kind: "error", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(message)
	}
	http.Redirect(w, r, "/inventory/check", http.StatusSeeOther)
}
