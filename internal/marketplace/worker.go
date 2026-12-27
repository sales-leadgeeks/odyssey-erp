package marketplace

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

const (
	atOnce  = 4                // shops
	runFor  = 3 * time.Minute  // no other shop is begun after that
	shopFor = 75 * time.Second // that one shop gets of a run; the rest comes in the next one
	// shopAtMost is when even an answer that is waited for is given up.
	shopAtMost = shopFor + 30*time.Second
	// refusals in a row after which the rest of a part waits for the next run: the shop may refuse all of it.
	refusals = 3
	// failures in a row, each about something else, after which the shop is left alone although it says that it works.
	inARow = 3
)

// Timeout is how long a run can take: that of a shop that was begun last, and an answer that it waits for.
const Timeout = runFor + shopAtMost + 15*time.Second

// Shops opens shops. *connectors.Service is one.
type Shops interface {
	Shop(ctx context.Context, companyID, connectionID int64) (*connectors.Shop, error)
	// SameShop returns the first of these connections that leads to the same shop as another one, or pgx.ErrNoRows.
	SameShop(ctx context.Context, companyID, connectionID int64, others []int64) (connectors.Connection, error)
}

// Orders is what is asked of the sales module besides making orders. *orders.Service is one.
type Orders interface {
	SalesOrders
	CancelUntouched(ctx context.Context, companyID, id, cancelledBy int64, reason string) (*orders.SalesOrder, error)
}

// Notifier sends a notice to somebody.
type Notifier interface {
	Dispatch(context.Context, notifications.Message) error
}

// Worker does what is to be done between the company and its shops.
type Worker struct {
	pool     *pgxpool.Pool
	queries  *sqlc.Queries
	shops    Shops
	sales    Orders
	importer *Importer
	actor    int64
	notifier Notifier
	logger   *slog.Logger
}

// NewWorker returns a worker that acts in the name of the system user.
func NewWorker(pool *pgxpool.Pool, shops Shops, sales Orders, users SystemUser, systemUserID int64, notifier Notifier, logger *slog.Logger) *Worker {
	return &Worker{pool: pool, queries: sqlc.New(pool), shops: shops, sales: sales, importer: NewImporter(sales, NewRecords(pool), users, systemUserID), actor: systemUserID, notifier: notifier, logger: logger}
}

type records struct{ queries *sqlc.Queries }

// NewRecords reads mappings and products of a database.
func NewRecords(pool *pgxpool.Pool) Records { return records{queries: sqlc.New(pool)} }

func (r records) Mapped(ctx context.Context, companyID, connectionID int64, kind, remoteID string) (int64, error) {
	row, err := r.queries.GetObjectMappingByRemote(ctx, sqlc.GetObjectMappingByRemoteParams{CompanyID: companyID, ConnectionID: connectionID, RemoteEntityType: kind, RemoteEntityID: remoteID})
	return row.LocalEntityID, err
}

func (r records) Product(ctx context.Context, companyID, productID int64) (Product, error) {
	row, err := r.queries.ProductToSell(ctx, sqlc.ProductToSellParams{ID: productID, CompanyID: companyID})
	return Product{SKU: row.Sku, Unit: row.Unit, Active: row.Active}, err
}

// Run works for every shop that is due, for several at once and for none longer than for the others. What goes wrong with a
// shop is stored with it and is no error of the run.
func (w *Worker) Run(ctx context.Context) error {
	failures := []error{w.queries.OpenAllShopSettings(ctx), w.tidy(ctx)}
	due, err := w.queries.ShopsToWorkFor(ctx)
	if err != nil {
		return errors.Join(append(failures, fmt.Errorf("marketplace: look for shops: %w", err))...)
	}
	var mu sync.Mutex
	var working sync.WaitGroup
	free := make(chan struct{}, atOnce)
	until := time.Now().Add(runFor)
	for _, shop := range due {
		free <- struct{}{}
		if ctx.Err() != nil || time.Now().After(until) {
			<-free
			break
		}
		working.Go(func() {
			defer func() { <-free }()
			if err := w.work(ctx, shop.CompanyID, shop.ConnectionID); err != nil {
				mu.Lock()
				failures = append(failures, fmt.Errorf("marketplace: connection %d: %w", shop.ConnectionID, err))
				mu.Unlock()
			}
		})
	}
	working.Wait()
	return errors.Join(failures...)
}

// run is the work for one shop.
type run struct {
	*Worker
	company, connection int64
	settings            sqlc.ShopSettingsRow
	shop                *connectors.Shop
	began               time.Time
	trouble             string  // for the page of the connection
	failures            []error // that are not those of the shop
	works               bool    // the shop, as it has said after a failure
	failing             int     // things in a row about which it has failed
}

// down is an error of the shop itself, and not about one record: nothing else is asked of it in this run.
type down struct{ error }

func (d down) Unwrap() error { return d.error }

// enough is an error of a shop that works, as it says, and has failed about several things in a row: a part of the work ends,
// and the others have their turn. It would be a pity if orders that cannot be read kept the stock from being told.
type enough struct{ error }

func (e enough) Unwrap() error { return e.error }

// broken is an error of the shop when it was asked about one record: it may be the record, or the shop.
type broken struct{ error }

func (b broken) Unwrap() error { return b.error }

// asked sorts the errors of a shop: a refusal is about what was asked, and so is an answer that makes no sense. If the shop
// does not let us in, or wants to be left alone, it is about the shop. Of anything else nobody knows yet.
func asked(err error) error {
	var busy connectors.TooBusy
	switch {
	case err == nil || refusedOnly(err) || errors.Is(err, connectors.ErrShopUnreadable):
		return err
	case errors.Is(err, connectors.ErrShopShut) || errors.As(err, &busy):
		return down{err}
	}
	return broken{err}
}

// blame finds out whether the shop has failed, or only what it was asked about, which is then to be noted. what is the name
// of that. It returns an error if nothing else is to be asked.
func (r *run) blame(ctx context.Context, what string, err error, note func() error) error {
	if !r.works {
		if itself := r.shop.Answers(ctx); itself != nil || ctx.Err() != nil {
			return down{errors.Join(itself, ctx.Err())}
		}
		r.works = true
	}
	if err := note(); err != nil {
		return err
	}
	if r.failing++; r.failing >= inARow {
		return enough{errors.New(say("Toko gagal untuk %d hal berturut-turut, terakhir %s: %s", "The shop has failed about %d things in a row, the last one %s: %s", r.failing, what, err.Error()))}
	}
	return nil
}

func refusedOnly(err error) bool {
	return errors.Is(err, connectors.ErrRefused) && !errors.Is(err, connectors.ErrShopShut)
}

func (w *Worker) work(ctx context.Context, companyID, connectionID int64) error {
	mine, err := w.queries.TakeShop(ctx, sqlc.TakeShopParams{Seconds: (shopAtMost + time.Minute).Seconds(), ConnectionID: connectionID, CompanyID: companyID})
	if errors.Is(err, pgx.ErrNoRows) { // somebody else has it
		return nil
	}
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, shopAtMost)
	defer cancel()
	return errors.Join(w.workFor(ctx, companyID, connectionID), w.queries.ReturnShop(context.WithoutCancel(ctx), sqlc.ReturnShopParams{ConnectionID: connectionID, CompanyID: companyID, Until: mine}))
}

func (w *Worker) workFor(ctx context.Context, companyID, connectionID int64) (err error) {
	r := &run{Worker: w, company: companyID, connection: connectionID, began: time.Now()}
	if r.settings, err = w.queries.ShopSettings(ctx, sqlc.ShopSettingsParams{ConnectionID: connectionID, CompanyID: companyID}); err != nil {
		return err
	}
	if r.shop, err = w.shops.Shop(ctx, companyID, connectionID); errors.Is(err, connectors.ErrConnectionDisabled) {
		return nil
	} else if err != nil {
		return err
	}
	ran := sqlc.ShopRanParams{ConnectionID: connectionID, CompanyID: companyID}
	// What has happened at the shop comes before what it is told.
	ended := 0
	for _, do := range []func(context.Context) error{r.review, r.imports, r.shipments, r.stock} {
		err := do(ctx)
		var shop down
		var much enough
		if errors.As(err, &much) {
			r.trouble = much.Error()
			if ended++; ended == 1 {
				continue
			}
			err = down{much} // the next part has failed as well, before anything of it worked
		}
		if errors.As(err, &shop) {
			if ran.Failed = !errors.Is(ctx.Err(), context.Canceled); ran.Failed { // otherwise it was us who stopped
				r.trouble = shop.Error()
			}
			var busy connectors.TooBusy
			if errors.As(shop, &busy) {
				ran.Pause = busy.For.Seconds()
			}
			break
		}
		r.mine(err)
	}
	ctx = context.WithoutCancel(ctx)
	ran.Trouble = shared.CleanText(r.trouble, 500)
	r.mine(w.queries.ShopRan(ctx, ran))
	r.mine(r.tell(ctx))
	return errors.Join(r.failures...)
}

func (r *run) mine(err error) {
	if err != nil {
		r.failures = append(r.failures, err)
	}
}

// late says that others have their turn now. share is what a part of the work may have used of the time, with those before.
func (r *run) late(share float64) bool {
	return time.Since(r.began) > time.Duration(share*float64(shopFor))
}

func (r *run) note(ctx context.Context, action string, orderID int64, meta map[string]any) {
	r.mine(shared.RecordAudit(ctx, r.pool, shared.AuditLog{CompanyID: r.company, ActorID: r.actor, Action: action, Entity: "marketplace_order", EntityID: strconv.FormatInt(orderID, 10), Meta: meta}))
}

// failed notes why something about an order did not work. It is tried again, and the others go on.
func (r *run) failed(ctx context.Context, orderID int64, text string) error {
	return r.queries.ShopOrderTrouble(context.WithoutCancel(ctx), sqlc.ShopOrderTroubleParams{Trouble: shared.CleanText(text, 500), ID: orderID, CompanyID: r.company})
}

// oneByOne does something for each record, until the time is up, the shop is down or it has refused several in a row. What
// has failed is noted with the record, which has a pause of its own then, and the others go on.
func (r *run) oneByOne(ctx context.Context, ids []int64, share float64, do func(ctx context.Context, id int64) error) error {
	refused := 0
	for _, id := range ids {
		if ctx.Err() != nil || r.late(share) || refused >= refusals {
			return nil
		}
		err := safely(func() error { return do(ctx, id) })
		var shop down
		var one broken
		switch {
		case err == nil:
			refused, r.failing = 0, 0
		case errors.As(err, &shop):
			return err
		case errors.As(err, &one):
			row, _, _ := r.order(ctx, id)
			if err := r.blame(ctx, row.Name, one, func() error { return r.failed(ctx, id, one.Error()) }); err != nil {
				return err
			}
		case refusedOnly(err), errors.Is(err, connectors.ErrShopUnreadable):
			if r.failing = 0; refusedOnly(err) {
				refused++
			}
			if err := r.failed(ctx, id, err.Error()); err != nil {
				return err
			}
		case ctx.Err() != nil:
			return nil
		default:
			r.logger.ErrorContext(ctx, "order of a shop", slog.Int64("company_id", r.company), slog.Int64("connection_id", r.connection), slog.Int64("order_id", id), slog.Any("error", err))
			if err := r.failed(ctx, id, shared.UserMessage(err)); err != nil {
				return err
			}
		}
	}
	return nil
}

// safely turns a panic into an error: what a shop writes is not to stop the worker, and everything else with it.
func safely(do func() error) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("marketplace: panic: %v", cause)
		}
	}()
	return do()
}

// tell tells people of orders that need somebody, once an hour.
func (r *run) tell(ctx context.Context) error {
	found, err := r.queries.ShopProblemsToTell(ctx, sqlc.ShopProblemsToTellParams{ConnectionID: r.connection, CompanyID: r.company})
	if errors.Is(err, pgx.ErrNoRows) || r.notifier == nil {
		return nil
	}
	if err != nil {
		return err
	}
	people, err := r.queries.PeopleForShopOrders(ctx, r.company)
	if err != nil {
		return err
	}
	for _, person := range people {
		if err := r.notifier.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeShopOrders, DedupeKey: fmt.Sprintf("shop-orders:%d:%d", r.connection, found.Latest.Time.Unix()),
			Title: "Pesanan toko perlu ditindaklanjuti / Orders of a shop need somebody", Body: notifications.Plain(fmt.Sprintf("%s (%d)", found.Name, found.Orders)), URL: shared.InCompany(ordersPath+"?state="+Problem, r.company)}); err != nil {
			return err
		}
	}
	return r.queries.ShopProblemsTold(ctx, sqlc.ShopProblemsToldParams{ConnectionID: r.connection, CompanyID: r.company})
}

// tidy takes out who has ordered, some time after an order is done.
func (w *Worker) tidy(ctx context.Context) error {
	due, err := w.queries.ShopsToTidy(ctx)
	if err != nil {
		return fmt.Errorf("marketplace: look for shops to tidy: %w", err)
	}
	var failures []error
	for _, shop := range due {
		_, err := w.queries.ForgetShopContacts(ctx, sqlc.ForgetShopContactsParams(shop))
		if err == nil {
			err = w.queries.ForgetShopNotices(ctx, sqlc.ForgetShopNoticesParams(shop))
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}
