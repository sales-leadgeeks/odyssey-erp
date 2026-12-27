package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const (
	ordersPath    = "/sales/shop-orders"
	ordersPerPage = 50
)

// Pages lists the orders of shops, for those who deal with sales orders.
type Pages struct {
	pool      *pgxpool.Pool
	queries   *sqlc.Queries
	templates *view.Engine
	csrf      *shared.CSRFManager
	rbac      rbac.Middleware
	logger    *slog.Logger
}

// NewPages returns the pages.
func NewPages(pool *pgxpool.Pool, templates *view.Engine, csrf *shared.CSRFManager, permissions rbac.Middleware, logger *slog.Logger) *Pages {
	return &Pages{pool: pool, queries: sqlc.New(pool), templates: templates, csrf: csrf, rbac: permissions, logger: logger}
}

// MountRoutes adds the routes below /sales/shop-orders.
func (p *Pages) MountRoutes(r chi.Router) {
	r.With(p.rbac.RequireAny(shared.PermSalesOrderView)).Get("/", p.list)
	create, edit := r.With(p.rbac.RequireAll(shared.PermSalesOrderCreate)), r.With(p.rbac.RequireAll(shared.PermSalesOrderEdit))
	create.Post("/again", p.press("Dicoba lagi dalam beberapa menit / They are tried again within some minutes", "again", "marketplace_order", p.tryAll))
	create.Post("/{id}/again", p.press("Dicoba lagi dalam beberapa menit / It is tried again within some minutes", "again", "marketplace_order", p.try))
	create.Post("/{id}/leave", p.press("Ditinggalkan / Left out", "leave", "marketplace_order", p.leave))
	create.Post("/notices/{id}/done", p.press("Dicatat / Noted", "done", "connector_notice", p.noticeDone))
	edit.Post("/{id}/settle", p.press("Dicatat / Noted", "settle", "marketplace_order", p.settle))
	edit.Post("/{id}/ship", p.press("Toko diberi tahu lagi dalam beberapa menit / The shop is told again within some minutes", "ship", "marketplace_order", p.ship))
	edit.Post("/{id}/shipped", p.press("Dicatat / Noted", "shipped", "marketplace_order", p.shipped))
}

// OrderRow is an order in the list.
type OrderRow struct {
	sqlc.ListShopOrdersRow
	Lines    []connectors.ShopLine
	Contact  *connectors.ShopContact
	Problems []string
	Troubles []string
	Seen     string // the version that is shown
	Test     bool
	Unpaid   bool
}

// CanTry says whether somebody can have it taken over, and CanLeave whether they can leave it out.
func (o OrderRow) CanTry() bool {
	if o.SalesOrderID != 0 || o.CancelledAt.Valid || o.Test || !o.ImportOrders {
		return false
	}
	return o.State != Waiting || o.Trouble != "" || o.TooOld
}

// CanLeave says whether an order is not decided yet.
func (o OrderRow) CanLeave() bool {
	return o.SalesOrderID == 0 && (o.State == Waiting || o.State == Problem)
}

func sentences(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

// Count is how many orders are in a state.
type Count struct {
	State  string
	Orders int64
}

func (p *Pages) list(w http.ResponseWriter, r *http.Request) {
	who, _ := shared.IdentityFromContext(r.Context())
	query := r.URL.Query()
	state, search := query.Get("state"), strings.TrimSpace(query.Get("q"))
	shop, _ := strconv.ParseInt(query.Get("shop"), 10, 64)
	page, _ := strconv.Atoi(query.Get("page"))
	page = min(max(page, 1), 100000)
	rows, err := p.queries.ListShopOrders(r.Context(), sqlc.ListShopOrdersParams{CompanyID: who.CompanyID, ConnectionID: shop, State: state, Search: search, Rows: ordersPerPage + 1, Skip: int32((page - 1) * ordersPerPage)})
	if err != nil {
		p.fail(w, r, err)
		return
	}
	more := len(rows) > ordersPerPage
	if more {
		rows = rows[:ordersPerPage]
	}
	list := make([]OrderRow, len(rows))
	for i, row := range rows {
		var order connectors.ShopOrder
		if err := json.Unmarshal(row.Snapshot, &order); err != nil {
			p.fail(w, r, err)
			return
		}
		list[i] = OrderRow{ListShopOrdersRow: row, Lines: order.Lines, Test: order.Test, Unpaid: order.Unpaid, Problems: sentences(row.Problem), Troubles: sentences(row.Trouble), Seen: row.RemoteUpdatedAt.Time.UTC().Format(time.RFC3339Nano)}
		if row.Contact != nil {
			if err := json.Unmarshal(row.Contact, &list[i].Contact); err != nil {
				p.fail(w, r, err)
				return
			}
		}
	}
	counts, err := p.queries.ShopOrderCounts(r.Context(), who.CompanyID)
	if err != nil {
		p.fail(w, r, err)
		return
	}
	var refused []sqlc.RefusedNoticesRow
	if page == 1 && search == "" && (state == "" || state == Problem) {
		if refused, err = p.queries.RefusedNotices(r.Context(), sqlc.RefusedNoticesParams{CompanyID: who.CompanyID, ConnectionID: shop}); err != nil {
			p.fail(w, r, err)
			return
		}
	}
	states := []Count{{State: Problem}, {State: Waiting}, {State: Imported}, {State: Cancelled}, {State: Skipped}}
	type named struct {
		ID   int64
		Name string
	}
	var shops []named
	for _, count := range counts {
		if len(shops) == 0 || shops[len(shops)-1].ID != count.ConnectionID {
			shops = append(shops, named{count.ConnectionID, count.ConnectionName})
		}
		for i := range states {
			if states[i].State == count.State && (shop == 0 || shop == count.ConnectionID) {
				states[i].Orders += count.Orders
			}
		}
	}
	granted, _ := p.rbac.Granted(r)
	may := func(permission string) bool {
		for _, one := range granted {
			if strings.EqualFold(strings.TrimSpace(one), permission) {
				return true
			}
		}
		return false
	}
	sess := shared.SessionFromContext(r.Context())
	token, _ := p.csrf.EnsureToken(r.Context(), sess)
	filter := url.Values{}
	for name, value := range map[string]string{"state": state, "q": search, "shop": query.Get("shop")} {
		if value != "" {
			filter.Set(name, value)
		}
	}
	if err := p.templates.Render(w, "pages/sales/shop_orders.html", view.TemplateData{Title: "Pesanan toko / Orders of shops", CSRFToken: token, Flash: sess.PopFlash(), CurrentPath: ordersPath, Data: map[string]any{
		"Refused": refused, "Orders": list, "States": states, "State": state, "Search": search, "Shops": shops, "Shop": shop, "Filter": filter.Encode(), "Newer": page - 1, "Older": page + 1, "More": more,
		"Creates": may(shared.PermSalesOrderCreate), "Edits": may(shared.PermSalesOrderEdit), "SeesDetail": may(shared.PermOrgView) || may(shared.PermOrgEdit)}}); err != nil {
		p.logger.ErrorContext(r.Context(), "render orders of shops", slog.Any("error", err))
	}
}

func (p *Pages) fail(w http.ResponseWriter, r *http.Request, err error) {
	p.logger.ErrorContext(r.Context(), "orders of shops", slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

// press does something to an order and notes who did it. do returns the name of the order, or pgx.ErrNoRows if there is
// nothing to do any more.
func (p *Pages) press(message, action, entity string, do func(ctx context.Context, q *sqlc.Queries, companyID, id int64, form url.Values) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, _ := shared.IdentityFromContext(r.Context())
		id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		err := pgx.BeginFunc(r.Context(), p.pool, func(tx pgx.Tx) error {
			name, err := do(r.Context(), p.queries.WithTx(tx), who.CompanyID, id, r.PostForm)
			if errors.Is(err, pgx.ErrNoRows) {
				return connectors.ErrNothingToDo
			}
			if err != nil {
				return err
			}
			return shared.RecordAudit(r.Context(), tx, shared.AuditLog{CompanyID: who.CompanyID, ActorID: who.UserID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: map[string]any{"order": name}})
		})
		flash := shared.FlashMessage{Kind: "success", Message: message}
		if err != nil {
			p.logger.WarnContext(r.Context(), "press a button of an order of a shop", slog.String("path", r.URL.Path), slog.Any("error", err))
			flash = shared.FlashMessage{Kind: "danger", Message: shared.UserMessage(err)}
		}
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			sess.AddFlash(flash)
		}
		to := ordersPath
		if back, err := url.ParseQuery(r.PostFormValue("back")); err == nil && len(back) > 0 {
			to += "?" + back.Encode()
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}

func (p *Pages) tryAll(ctx context.Context, q *sqlc.Queries, companyID, _ int64, _ url.Values) (string, error) {
	tried, err := q.TryAllShopOrdersAgain(ctx, companyID)
	if err == nil && tried == 0 {
		err = pgx.ErrNoRows
	}
	return fmt.Sprintf("%d", tried), err
}

// noticeDone notes that somebody has entered by hand what a notice was about that could not be read.
func (p *Pages) noticeDone(ctx context.Context, q *sqlc.Queries, companyID, id int64, _ url.Values) (string, error) {
	return q.RefusedNoticeDone(ctx, sqlc.RefusedNoticeDoneParams{ID: id, CompanyID: companyID})
}

func (p *Pages) try(ctx context.Context, q *sqlc.Queries, companyID, id int64, _ url.Values) (string, error) {
	return q.TryShopOrderAgain(ctx, sqlc.TryShopOrderAgainParams{ID: id, CompanyID: companyID})
}

func (p *Pages) leave(ctx context.Context, q *sqlc.Queries, companyID, id int64, _ url.Values) (string, error) {
	who, _ := shared.IdentityFromContext(ctx)
	people, err := q.NamesOfUsers(ctx, []int64{who.UserID})
	if err != nil || len(people) == 0 {
		return "", errors.Join(err, pgx.ErrNoRows)
	}
	return q.LeaveShopOrderOut(ctx, sqlc.LeaveShopOrderOutParams{Problem: say("Ditinggalkan oleh %s", "Left out by %s", people[0].Name), ID: id, CompanyID: companyID})
}

// settle notes that somebody has dealt with what changed at the shop, as it was when they saw it.
func (p *Pages) settle(ctx context.Context, q *sqlc.Queries, companyID, id int64, form url.Values) (string, error) {
	seen, err := time.Parse(time.RFC3339Nano, form.Get("seen"))
	if err != nil {
		return "", pgx.ErrNoRows
	}
	row, err := q.ShopOrder(ctx, sqlc.ShopOrderParams{ID: id, CompanyID: companyID})
	if err != nil {
		return "", err
	}
	if !row.SalesOrderID.Valid {
		return "", pgx.ErrNoRows
	}
	var order connectors.ShopOrder
	var before content
	if err := errors.Join(json.Unmarshal(row.Snapshot, &order), json.Unmarshal(row.Settled, &before)); err != nil {
		return "", err
	}
	return q.SettleShopOrder(ctx, sqlc.SettleShopOrderParams{Settled: written(contentOf(order, row.CancelledAt.Valid, before)), ID: id, CompanyID: companyID, Seen: at(seen), Cancelled: row.CancelledAt.Valid})
}

func (p *Pages) ship(ctx context.Context, q *sqlc.Queries, companyID, id int64, _ url.Values) (string, error) {
	return q.TryShopShipmentAgain(ctx, sqlc.TryShopShipmentAgainParams{ID: id, CompanyID: companyID})
}

// shipped notes that the shop knows of all deliveries until now, because somebody has told it.
func (p *Pages) shipped(ctx context.Context, q *sqlc.Queries, companyID, id int64, _ url.Values) (string, error) {
	name, err := q.ShopOrderWorked(ctx, sqlc.ShopOrderWorkedParams{ID: id, CompanyID: companyID, OnlyTrouble: true})
	if err != nil {
		return "", err
	}
	return name, q.ShopKnowsDeliveries(ctx, sqlc.ShopKnowsDeliveriesParams{OrderID: id, CompanyID: companyID})
}
