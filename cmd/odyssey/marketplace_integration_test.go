//go:build integration

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
	"github.com/odyssey-erp/odyssey-erp/internal/marketplace"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/platform/db"
	"github.com/odyssey-erp/odyssey-erp/internal/sales"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type object = map[string]any

// shopStandIn is a shop with the paths and fields of the Admin API. Its orders are as somebody there made them.
type shopStandIn struct {
	mu      sync.Mutex
	orders  map[int64]object
	parcels map[int64][]object // by order
	stock   map[int64]int64    // by inventory item, which is the number of the variant and 1000
	set     int                // how often stock was set
	answers map[string]object  // to what else it is asked
	asked   []string
	// fault answers in the place of the shop. after says that the shop has done it nevertheless.
	fault func(req string) (status int, header http.Header, after bool)
	while func(req string)
}

func newShop() *shopStandIn {
	return &shopStandIn{orders: map[int64]object{}, parcels: map[int64][]object{}, stock: map[int64]int64{}}
}

var orderPath = regexp.MustCompile(`^/orders/(\d+)(/\w+)?\.json$`)

func (s *shopStandIn) RoundTrip(req *http.Request) (*http.Response, error) {
	path := strings.TrimPrefix(req.URL.Path, "/admin/api/2026-07")
	what := req.Method + " " + path
	if s.while != nil {
		s.while(what)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, what)
	answer := func(status int, body any, header http.Header) (*http.Response, error) {
		text, err := json.Marshal(body)
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(text)), Request: req}, err
	}
	if req.Header.Get("X-Shopify-Access-Token") != "shpat_good" {
		return answer(http.StatusUnauthorized, object{"errors": "[API] Invalid API key or access token " + req.Header.Get("X-Shopify-Access-Token")}, nil)
	}
	status, header, after := 0, http.Header(nil), true
	if s.fault != nil {
		status, header, after = s.fault(what)
	}
	var body any
	done := http.StatusNotFound
	if status == 0 || after {
		done, body = s.answer(req, path)
	}
	switch {
	case status < 0:
		return nil, errors.New("read tcp: connection reset by peer")
	case status > 0:
		return answer(status, object{"errors": "we do not want that"}, header)
	}
	return answer(done, body, nil)
}

func (s *shopStandIn) answer(req *http.Request, path string) (int, any) {
	sent := object{}
	if req.Method == http.MethodPost {
		_ = json.NewDecoder(req.Body).Decode(&sent)
	}
	missing := object{"errors": "Not Found"}
	switch m := orderPath.FindStringSubmatch(path); {
	case path == "/shop.json":
		return 200, object{"shop": object{"id": 1}}
	case path == "/locations.json":
		return 200, object{"locations": []object{{"id": 905, "name": "Gudang Jakarta", "active": true}, {"id": 906, "name": "Toko Bandung", "active": true}}}
	case s.answers[path] != nil:
		return 200, s.answers[path]
	case m != nil:
		id, _ := strconv.ParseInt(m[1], 10, 64)
		order := s.orders[id]
		if order == nil {
			return 404, missing
		}
		switch m[2] {
		case "":
			return 200, object{"order": order}
		case "/fulfillments":
			return 200, object{"fulfillments": append([]object{}, s.parcels[id]...)}
		case "/fulfillment_orders":
			lines := []object{}
			for _, item := range order["line_items"].([]object) {
				lines = append(lines, object{"id": item["id"].(int64) + 7000, "line_item_id": item["id"], "quantity": item["quantity"], "fulfillable_quantity": item["fulfillable_quantity"]})
			}
			return 200, object{"fulfillment_orders": []object{{"id": id + 1, "status": "open", "assigned_location_id": 905, "supported_actions": []string{"create_fulfillment"}, "line_items": lines}}}
		}
	case path == "/fulfillments.json" && req.Method == http.MethodPost:
		parcel := sent["fulfillment"].(object)
		group := parcel["line_items_by_fulfillment_order"].([]any)[0].(object)
		id := int64(group["fulfillment_order_id"].(float64)) - 1
		items := []object{}
		for _, one := range group["fulfillment_order_line_items"].([]any) {
			line, quantity := int64(one.(object)["id"].(float64))-7000, int64(one.(object)["quantity"].(float64))
			for _, item := range s.orders[id]["line_items"].([]object) {
				if item["id"].(int64) == line {
					if quantity > item["fulfillable_quantity"].(int64) {
						return 422, object{"errors": "Invalid fulfillment order line item quantity requested."}
					}
					item["fulfillable_quantity"] = item["fulfillable_quantity"].(int64) - quantity
				}
			}
			items = append(items, object{"id": line, "quantity": quantity})
		}
		tracking, _ := parcel["tracking_info"].(object)
		made := object{"id": 1, "status": "success", "line_items": items, "tracking_number": tracking["number"], "notified": parcel["notify_customer"]}
		s.parcels[id] = append(s.parcels[id], made)
		return 201, object{"fulfillment": made}
	case strings.HasPrefix(path, "/variants/"):
		id, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(path, "/variants/"), ".json"), 10, 64)
		if id == 404 {
			return 404, missing
		}
		return 200, object{"variant": object{"id": id, "inventory_item_id": id * 1000}}
	case path == "/inventory_levels/set.json":
		s.stock[int64(sent["inventory_item_id"].(float64))] = int64(sent["available"].(float64))
		s.set++
		return 200, object{"inventory_level": sent}
	}
	return 404, missing
}

func (s *shopStandIn) count(what string) (n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, asked := range s.asked {
		if strings.HasPrefix(asked, what) {
			n++
		}
	}
	return n
}

// item is a line of an order: pieces of a variant at 100,000 each.
func item(id, variant, quantity int64) object {
	return object{"id": id, "variant_id": variant, "title": fmt.Sprint("Barang ", variant), "quantity": quantity, "fulfillable_quantity": quantity, "current_quantity": quantity, "price": "100000.00"}
}

// place has a customer order something.
func (s *shopStandIn) place(id int64, day string, items ...object) object {
	total := int64(0)
	for _, one := range items {
		total += 100000 * one["quantity"].(int64)
	}
	order := object{"id": id, "name": fmt.Sprint("#", id), "email": "sari@customer.example", "currency": "IDR", "created_at": day + "T09:00:00+07:00", "updated_at": day + "T09:00:00+07:00",
		"total_price": fmt.Sprint(total, ".00"), "current_total_price": fmt.Sprint(total, ".00"), "total_tax": "0.00", "customer": object{"id": 77, "first_name": "Sari", "last_name": "Dewi"},
		"shipping_address": object{"first_name": "Sari", "last_name": "Dewi", "address1": "Jl. Melati 5", "city": "Bogor"}, "line_items": items}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orders[id] = order
	return order
}

// change changes an order at the shop, some minutes later.
func (s *shopStandIn) change(id int64, later time.Duration, with object) object {
	s.mu.Lock()
	defer s.mu.Unlock()
	then, _ := time.Parse(time.RFC3339, s.orders[id]["created_at"].(string))
	order := maps.Clone(s.orders[id])
	maps.Copy(order, with)
	order["updated_at"] = then.Add(later).Format(time.RFC3339)
	s.orders[id] = order
	return order
}

// marketSuite is a company that sells in a shop.
type marketSuite struct {
	*httpSuite
	shop                *shopStandIn
	company, connection int64
	customer, warehouse int64
	kaos, topi          int64 // products, that the shop knows as 555 and 556
	boss, seller        *sweepClient
	page                string
	systemUser          int64
	receiver            *outbox.Dispatcher
	worker              *marketplace.Worker
	mail                *noticeMail
	pool                *pgxpool.Pool // as the worker has it
}

const shopSecret = `{"shop_url":"https://kaos.myshopify.example","access_token":"shpat_good","webhook_secret":"whsec"}`

func newMarketSuite(t *testing.T) *marketSuite {
	shop := newShop()
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: shop} }
	t.Cleanup(func() { providerClient = client })
	m := &marketSuite{httpSuite: newHTTPSuiteFor(t, "full"), shop: shop, mail: &noticeMail{}}
	m.company, m.customer, _ = m.httpSuite.company("A")
	m.warehouse, m.kaos, m.topi = m.httpSuite.warehouse(m.company, "W"), m.product(m.company, "Kaos"), m.product(m.company, "Topi")
	m.user("boss", m.company, shared.PermOrgEdit, shared.PermOrgView)
	m.boss = m.signIn("boss")
	_, m.seller = m.everything("seller", m.company)
	m.systemUser = m.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'!','Worker') RETURNING id`, m.email("worker"))
	m.connection = m.connect("Toko Kaos")
	m.page = fmt.Sprintf("/settings/integrations/%d", m.connection)

	var err error
	m.pool, err = db.New(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(m.pool.Close)
	vault, err := shared.NewVault()
	require.NoError(t, err)
	logger := slog.New(slog.DiscardHandler)
	registry := connectors.NewRegistry()
	registry.Register("shopify", shopify.NewAdapter(logger, connectors.ProviderOptions{Vault: vault, HTTPClient: providerClient(false), RetryPolicy: connectors.RetryPolicy{BaseDelay: time.Millisecond}}))
	shops := connectors.NewService(connectors.NewRepository(m.pool), vault, registry)
	m.receiver = outbox.NewDispatcher(m.pool, outbox.NewRepository(m.pool), logger)
	marketplace.NewReceiver(m.pool, shops).Register(m.receiver)
	notices := notifications.NewRepository(m.pool)
	m.worker = marketplace.NewWorker(m.pool, shops, sales.NewService(m.pool).Orders, app.NewSystemUserChecker(m.pool), m.systemUser, notifications.NewDispatcher(notifications.NewService(notices), notices, m.mail, nil), logger)
	return m
}

func (m *marketSuite) connect(name string) int64 {
	// Each at an address of its own; the stand-in answers at all of them.
	return m.connectTo(name, strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(name, "Toko "), " ", "-"))+".myshopify.example")
}

func (m *marketSuite) connectTo(name, address string) int64 {
	m.boss.tell("/settings/integrations", url.Values{"provider": {"shopify"}, "name": {name}, "secret": {strings.Replace(shopSecret, "kaos.myshopify.example", address, 1)}})
	id := m.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, m.company)
	m.boss.tell(fmt.Sprintf("/settings/integrations/%d/status", id), url.Values{"status": {"healthy"}})
	require.Equal(m.t, "healthy", m.text(`SELECT status FROM connector_connections WHERE id=$1`, id))
	return id
}

func (m *marketSuite) mapAll(connection int64) {
	for _, one := range [][3]string{{"product", m.text(`SELECT sku FROM products WHERE id=$1`, m.kaos), "555"}, {"product", m.text(`SELECT sku FROM products WHERE id=$1`, m.topi), "556"},
		{"customer", m.text(`SELECT code FROM customers WHERE id=$1`, m.customer), "77"}, {"warehouse", m.text(`SELECT code FROM warehouses WHERE id=$1`, m.warehouse), "default"}} {
		_, said := m.boss.tell(fmt.Sprintf("/settings/integrations/%d/mappings", connection), url.Values{"kind": {one[0]}, "code": {one[1]}, "remote": {one[2]}})
		require.Contains(m.t, said, "Mapped")
	}
}

// set changes what the shop may do. What is not said is off.
func (m *marketSuite) set(connection int64, fields ...string) (int, string) {
	form := url.Values{"tolerance": {"0"}, "keep_back": {"0"}}
	for i := 0; i < len(fields); i += 2 {
		form.Set(fields[i], fields[i+1])
	}
	m.boss.quiet()
	return m.boss.tell(fmt.Sprintf("/settings/integrations/%d/shop", connection), form)
}

// notice sends a notice of the shop and returns the status of our answer.
func (m *marketSuite) notice(connection int64, topic, number string, order object) int {
	payload, err := json.Marshal(order)
	require.NoError(m.t, err)
	mac := hmac.New(sha256.New, []byte("whsec"))
	mac.Write(payload)
	return m.send(connection, topic, number, base64.StdEncoding.EncodeToString(mac.Sum(nil)), payload)
}

func (m *marketSuite) send(connection int64, topic, number, signature string, payload []byte) int {
	r, err := http.NewRequest(http.MethodPost, fmt.Sprintf("/webhooks/connectors/%d/%d", m.company, connection), bytes.NewReader(payload))
	require.NoError(m.t, err)
	m.peer++
	r.RemoteAddr = fmt.Sprintf("10.9.%d.%d:4000", m.peer>>8&255, m.peer&255)
	for name, value := range map[string]string{"Content-Type": "application/json", "X-Shopify-Topic": topic, "X-Shopify-Webhook-Id": number + m.suffix, "X-Shopify-Hmac-Sha256": signature} {
		r.Header.Set(name, value)
	}
	w := httptest.NewRecorder()
	m.router.ServeHTTP(w, r)
	return w.Code
}

// deliver hands the news to the worker, as it does every minute.
func (m *marketSuite) deliver() {
	m.t.Helper()
	require.NoError(m.t, m.receiver.ProcessPending(m.t.Context(), 1000))
}

// work is a run of the worker, when everything that waits for another attempt is due.
func (m *marketSuite) work() {
	m.t.Helper()
	m.deliver()
	m.exec(`UPDATE marketplace_orders SET next_attempt_at=NOW()-INTERVAL '1 second' WHERE company_id=$1`, m.company)
	m.exec(`UPDATE marketplace_stock SET next_attempt_at=NOW()-INTERVAL '1 second' WHERE company_id=$1`, m.company)
	m.exec(`UPDATE marketplace_settings SET paused_until=NULL WHERE company_id=$1`, m.company)
	require.NoError(m.t, m.worker.Run(m.t.Context()))
}

func (m *marketSuite) state(order int64) string {
	m.t.Helper()
	return m.text(`SELECT COALESCE((SELECT state||CASE WHEN sales_order_id IS NULL THEN '' ELSE ' made' END||CASE WHEN trouble='' THEN '' ELSE ' trouble' END FROM marketplace_orders WHERE company_id=$1 AND remote_id=$2::text),'unknown')`, m.company, fmt.Sprint(order))
}

func (m *marketSuite) problem(order int64) string {
	return m.text(`SELECT problem||trouble FROM marketplace_orders WHERE company_id=$1 AND remote_id=$2::text`, m.company, fmt.Sprint(order))
}

func (m *marketSuite) sale(order int64) int64 {
	m.t.Helper()
	return m.id(`SELECT sales_order_id FROM marketplace_orders WHERE company_id=$1 AND remote_id=$2::text`, m.company, fmt.Sprint(order))
}

func (m *marketSuite) sales() int64 {
	return m.id(`SELECT COUNT(*) FROM sales_orders WHERE company_id=$1`, m.company)
}

func (m *marketSuite) see(c *sweepClient, path string) string {
	m.t.Helper()
	w := c.do(http.MethodGet, path, nil, nil)
	require.Equal(m.t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

// press presses a button on the list, which has to be there.
func (m *marketSuite) press(c *sweepClient, order int64, button string, fields ...string) string {
	m.t.Helper()
	path := fmt.Sprintf("/sales/shop-orders/%d/%s", m.id(`SELECT id FROM marketplace_orders WHERE company_id=$1 AND remote_id=$2::text`, m.company, fmt.Sprint(order)), button)
	list := m.see(c, "/sales/shop-orders")
	require.Contains(m.t, list, `action="`+path+`"`)
	form := url.Values{}
	if button == "settle" {
		seen := regexp.MustCompile(`(?s)action="` + path + `">.*?name="seen" value="([^"]+)"`).FindStringSubmatch(list)
		require.NotNil(m.t, seen)
		form.Set("seen", strings.ReplaceAll(seen[1], "&#43;", "+"))
	}
	for i := 0; i < len(fields); i += 2 {
		form.Set(fields[i], fields[i+1])
	}
	c.quiet()
	_, said := c.tell(path, form)
	return said
}

// ship delivers pieces of a line of a sales order, as far as it is asked to.
func (m *marketSuite) ship(sale, product int64, quantity int, tracking string, steps ...string) int64 {
	m.t.Helper()
	line := m.id(`SELECT id FROM sales_order_lines WHERE sales_order_id=$1 AND product_id=$2 ORDER BY id LIMIT 1`, sale, product)
	m.seller.quiet()
	code, said := m.seller.tell("/delivery/orders", url.Values{"sales_order_id": {fmt.Sprint(sale)}, "warehouse_id": {fmt.Sprint(m.warehouse)}, "delivery_date": {time.Now().Format(time.DateOnly)}, "tracking_number": {tracking},
		"so_line_id[]": {fmt.Sprint(line)}, "product_id[]": {fmt.Sprint(product)}, "quantity[]": {fmt.Sprint(quantity)}})
	require.Equal(m.t, http.StatusSeeOther, code, said)
	delivery := m.id(`SELECT MAX(id) FROM delivery_orders WHERE sales_order_id=$1`, sale)
	for _, step := range steps {
		m.seller.quiet()
		_, said := m.seller.tell(fmt.Sprintf("/delivery/orders/%d/%s", delivery, step), url.Values{"delivered_at": {time.Now().Format(time.DateOnly)}})
		require.Contains(m.t, said, `data-flash-kind="success"`, step)
	}
	return delivery
}

func (m *marketSuite) confirm(sale int64) {
	m.t.Helper()
	m.seller.quiet()
	_, said := m.seller.tell(fmt.Sprintf("/sales/orders/%d/confirm", sale), url.Values{"override_reason": {"suite"}, "reason": {"suite"}})
	require.Equal(m.t, "CONFIRMED", m.text(`SELECT status::text FROM sales_orders WHERE id=$1`, sale), said)
}

// TestWhatAShopSellsIsTakenOver: an order waits until somebody switches the import on, becomes one draft with what the
// shop asked for, is told to the shop when it leaves, in parts, and the shop knows what can still be sold.
func TestWhatAShopSellsIsTakenOver(t *testing.T) {
	m := newMarketSuite(t)
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,10,5),($1,$3,3.5,5)`, m.warehouse, m.kaos, m.topi)
	old := m.shop.place(1000, "2026-11-20", item(1, 555, 1))
	first := m.shop.place(1001, "2026-12-02", item(11, 555, 3), item(12, 556, 1))
	first["financial_status"] = "pending"
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", old))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", first))
	m.work()
	require.Equal(t, "WAITING", m.state(1001))
	require.Zero(t, m.sales(), "nothing happens until somebody switches it on")
	require.Zero(t, m.shop.count("GET /orders"))
	require.Contains(t, m.see(m.seller, "/sales/shop-orders"), "the switch is off")
	require.NotContains(t, m.see(m.seller, "/sales/shop-orders"), "/again")

	// Whoever switches it on says from which day. What is refused stays in the form.
	code, said := m.set(m.connection, "import_orders", "on", "shipping_sku", "NOTHING")
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, said, "Choose from which day")
	require.Contains(t, said, `value="NOTHING"`)
	require.Regexp(t, `name="import_orders" checked`, said)
	_, said = m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "shipping_sku", "NOTHING")
	require.Contains(t, said, "Product NOTHING was not found")
	_, said = m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01")
	require.Contains(t, said, "Saved")
	require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='connection' AND action='marketplace' AND entity_id=$2::text AND (meta->>'import_orders')::boolean AND NOT (meta->>'import_orders_before')::boolean AND actor_id=(SELECT id FROM users WHERE email=$3)`, m.company, fmt.Sprint(m.connection), m.email("boss")))

	// Nothing takes the place of a mapping that is missing. All of them are said at once.
	m.work()
	require.Equal(t, "PROBLEM", m.state(1001))
	require.Equal(t, "WAITING", m.state(1000), "it is from before that day")
	list := m.see(m.seller, "/sales/shop-orders?state=PROBLEM")
	for _, text := range []string{"Not paid in full", "The customer of the shop with number 77 is not mapped", "The warehouse that ships is not mapped", "Barang 555 is not mapped: variant number 555", "Barang 556 is not mapped", "Jl. Melati 5, Bogor"} {
		require.Contains(t, list, text)
	}
	require.NotContains(t, list, "#1000")
	require.Zero(t, m.sales())
	require.True(t, m.told("Orders of a shop need somebody"))
	m.mapAll(m.connection)
	require.Contains(t, m.press(m.seller, 1001, "again"), "tried again")
	m.work()
	require.Equal(t, "IMPORTED made", m.state(1001))
	sale := m.sale(1001)
	require.Equal(t, "DRAFT 2026-12-02 400000.00 #1001", m.text(`SELECT status||' '||order_date||' '||total_amount||' '||notes FROM sales_orders WHERE id=$1 AND customer_id=$2 AND created_by=$3`, sale, m.customer, m.systemUser))
	require.Equal(t, "3.0000x100000.00 SHOP,1.0000x100000.00 SHOP", m.text(`SELECT STRING_AGG(quantity||'x'||unit_price||' '||price_source,',' ORDER BY line_order) FROM sales_order_lines WHERE sales_order_id=$1 AND fulfillment_warehouse_id=$2`, sale, m.warehouse))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", first))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/updated", "c", first))
	m.work()
	require.EqualValues(t, 1, m.sales(), "once")
	require.Contains(t, m.see(m.seller, "/sales/shop-orders"), fmt.Sprintf(`href="/sales/orders/%d"`, sale))
	require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='marketplace_order' AND action='import' AND actor_id=$2 AND (meta->>'sales_order_id')::bigint=$3`, m.company, m.systemUser, sale))

	// An older one is taken over if somebody asks for it.
	require.Contains(t, m.press(m.seller, 1000, "again"), "tried again")
	m.work()
	require.Equal(t, "IMPORTED made", m.state(1000))

	// Shipments, in parts, with a number for each.
	m.confirm(sale)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on")
	m.ship(sale, m.kaos, 2, "JNE-1", "confirm")
	m.work()
	require.Empty(t, m.shop.parcels, "nothing has left yet")
	m.set(m.connection, "import_from", "2026-12-01")
	m.seller.tell(fmt.Sprintf("/delivery/orders/%d/ship", m.id(`SELECT MAX(id) FROM delivery_orders WHERE sales_order_id=$1`, sale)), nil)
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "d", m.shop.place(1002, "2026-12-03", item(21, 556, 1))))
	m.work()
	require.Empty(t, m.shop.parcels, "that is a switch of its own")
	require.Equal(t, "WAITING", m.state(1002), "it was switched off again")
	m.press(m.seller, 1002, "leave")
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on")
	m.work()
	m.work()
	require.Equal(t, []object{{"id": 1, "status": "success", "line_items": []object{{"id": int64(11), "quantity": int64(2)}}, "tracking_number": "JNE-1", "notified": false}}, m.shop.parcels[1001], "once")
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on", "tell_customers", "on")
	m.ship(sale, m.kaos, 1, "JNE-2", "confirm", "ship", "complete")
	m.ship(sale, m.topi, 1, "JNE-3", "confirm", "ship", "complete")
	m.work()
	require.Len(t, m.shop.parcels[1001], 3)
	require.Equal(t, "JNE-2 true JNE-3 true", fmt.Sprint(m.shop.parcels[1001][1]["tracking_number"], " ", m.shop.parcels[1001][1]["notified"], " ", m.shop.parcels[1001][2]["tracking_number"], " ", m.shop.parcels[1001][2]["notified"]))
	require.Equal(t, "IMPORTED made", m.state(1001))

	// Stock: 10 less 3 that left, less 1 for the old order.
	code, said = m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_stock", "on", "place", "1")
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, said, "The shop has no such place. It has: 905 Gudang Jakarta, 906 Toko Bandung")
	_, said = m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_stock", "on", "place", "905")
	require.Contains(t, said, "Saved")
	m.work()
	require.Equal(t, map[int64]int64{555000: 6, 556000: 2}, m.shop.stock, "whole pieces")
	require.Equal(t, 2, m.shop.count("GET /variants"))
	m.exec(`UPDATE inventory_balances SET qty=qty-1 WHERE warehouse_id=$1 AND product_id=$2`, m.warehouse, m.kaos)
	m.work()
	require.Equal(t, map[int64]int64{555000: 5, 556000: 2}, m.shop.stock)
	require.Equal(t, 3, m.shop.set, "only what has changed")
	require.Equal(t, 2, m.shop.count("GET /variants"), "asked for once")
}

func (m *marketSuite) told(subject string) bool {
	return slices.ContainsFunc(*m.mail, func(mail notifications.Email) bool { return strings.Contains(mail.Subject, subject) })
}

// TestNoticesOfAShopInAnyOrder: whatever comes twice, late or in the wrong order, an order is here as it was last at the
// shop, and one that was cancelled is not taken over. That is also so for what an earlier release has held.
func TestNoticesOfAShopInAnyOrder(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-01-01")

	// Only the shop itself is believed.
	order := m.shop.place(2000, "2026-12-02", item(1, 555, 1))
	payload, _ := json.Marshal(order)
	require.Equal(t, http.StatusUnauthorized, m.send(m.connection, "orders/create", "x", "bm90IG91cnM=", payload))
	require.Equal(t, http.StatusUnauthorized, m.send(m.connection, "orders/create", "x", "", payload))
	m.deliver()
	require.Equal(t, "unknown", m.state(2000))
	require.Zero(t, m.id(`SELECT COUNT(*) FROM connector_inbox_events WHERE connection_id=$1`, m.connection))

	// Every order of arrival of the same four notices ends in the same.
	made := m.shop.place(1, "2026-12-02", item(1, 555, 1))
	bigger := maps.Clone(made)
	bigger["updated_at"], bigger["total_price"], bigger["current_total_price"], bigger["line_items"] = "2026-12-02T09:05:00+07:00", "200000.00", "200000.00", []object{item(1, 555, 2)}
	same := maps.Clone(bigger) // in the same second
	same["line_items"], same["current_total_price"] = []object{item(1, 555, 3)}, "300000.00"
	ended := maps.Clone(bigger)
	ended["cancelled_at"], ended["updated_at"] = "2026-12-02T09:04:00+07:00", "2026-12-02T09:04:00+07:00" // written before the others were
	type news struct {
		kind  string
		order object
	}
	all := []news{{marketplace.OrderCreated, made}, {marketplace.OrderUpdated, bigger}, {marketplace.OrderUpdated, same}, {marketplace.OrderCancelled, ended}}
	number := int64(3000)
	results := map[string]int{}
	var arrange func(done, left []news)
	arrange = func(done, left []news) {
		if len(left) == 0 {
			number++
			for _, n := range append(slices.Clone(done), done...) { // and all of them twice
				one := maps.Clone(n.order)
				one["id"], one["name"] = number, "same"
				text, err := json.Marshal(one)
				require.NoError(t, err)
				m.exec(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload) VALUES($1,gen_random_uuid(),$2,'ConnectorConnection',$3,$4)`, m.company, n.kind, m.connection, text)
				m.deliver()
			}
			results[m.text(`SELECT state||' '||total||' '||(cancelled_at IS NOT NULL)||' '||remote_updated_at||' '||(snapshot-'id') FROM marketplace_orders WHERE company_id=$1 AND remote_id=$2::text`, m.company, fmt.Sprint(number))]++
			return
		}
		for i := range left {
			arrange(append(slices.Clone(done), left[i]), slices.Delete(slices.Clone(left), i, i+1))
		}
	}
	arrange(nil, all)
	require.Len(t, results, 1, "%v", results)
	for result, times := range results {
		require.Equal(t, 24, times)
		require.Regexp(t, `^CANCELLED .*true 2026-12-02 .*"quantity": 3`, result, "the last of the same second is the same one, too")
	}

	// Held by an earlier release, some months ago: the shop is asked how things are now.
	held := m.shop.place(820982911946154508, "2026-10-02", item(1, 555, 1))
	payload, _ = json.Marshal(held)
	m.exec(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload,created_at,next_attempt_at) VALUES($1,gen_random_uuid(),'ecommerce.order.created','ConnectorConnection',$2,$3,NOW()-INTERVAL '60 days',NOW()-INTERVAL '60 days')`, m.company, m.connection, payload)
	parked := outbox.NewDispatcher(m.pool, outbox.NewRepository(m.pool), nil)
	marketplace.Park(parked, nil)
	require.NoError(t, parked.ProcessPending(t.Context(), 100))
	require.Equal(t, "ecommerce.order.created 0", m.text(`SELECT event_type||' '||publish_attempts FROM outbox_events WHERE company_id=$1 AND published_at IS NULL`, m.company), "a profile without pages for shops leaves it alone")
	m.shop.change(820982911946154508, time.Hour, object{"line_items": []object{item(1, 555, 4)}, "current_total_price": "400000.00"})
	m.work()
	require.Equal(t, "IMPORTED made", m.state(820982911946154508), m.problem(820982911946154508))
	require.Equal(t, "400000.00", m.text(`SELECT total_amount::text FROM sales_orders WHERE id=$1`, m.sale(820982911946154508)))
	require.EqualValues(t, 1, m.sales())
	require.Zero(t, m.id(`SELECT COUNT(*) FROM outbox_events WHERE company_id=$1 AND published_at IS NULL`, m.company))

	// A number that is longer than a float is stored as it came.
	m.shop.place(820982911946154507, "2026-12-02", item(1, 555, 1))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "long", m.shop.orders[820982911946154507]))
	m.deliver()
	require.Equal(t, "WAITING", m.state(820982911946154507))

	// Cancelled while nobody was looking: the notice did not come, and the shop says so.
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "gone", m.shop.place(2001, "2026-12-02", item(1, 555, 1))))
	m.shop.change(2001, time.Minute, object{"cancelled_at": "2026-12-02T09:01:00+07:00"})
	// What needs no sales order: tests, what the shop has shipped, what it does not know, and an order without content.
	test := m.shop.place(2002, "2026-12-02", item(1, 555, 1))
	test["test"] = true
	shipped := m.shop.place(2003, "2026-12-02", item(1, 555, 1))
	shipped["fulfillment_status"] = "fulfilled"
	partly := m.shop.place(2004, "2026-12-02", item(1, 555, 2))
	partly["fulfillment_status"] = "partial"
	lost := m.shop.place(2005, "2026-12-02", item(1, 555, 1))
	delete(m.shop.orders, 2005)
	empty := m.shop.place(2006, "2026-12-02", item(1, 555, 1))
	empty["line_items"].([]object)[0]["current_quantity"], empty["current_total_price"] = 0, "0.00"
	for i, one := range []object{test, shipped, partly, lost, empty} {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("n", i), one))
	}
	m.work()
	for order, want := range map[int64]string{2001: "CANCELLED", 2002: "SKIPPED", 2003: "SKIPPED", 2004: "PROBLEM", 2005: "PROBLEM", 2006: "SKIPPED"} {
		require.Equal(t, want, m.state(order), order)
	}
	require.Contains(t, m.problem(2005), "The shop does not know this order any more")
	require.EqualValues(t, 2, m.sales())
	require.NotContains(t, m.see(m.seller, "/sales/shop-orders?q=%232002"), "/again", "a test stays one")
	m.press(m.seller, 2004, "again")
	m.work()
	require.Equal(t, "IMPORTED made", m.state(2004), "somebody wants it nevertheless")

	// What cannot be read is refused, and what comes while the connection is off is sent again by the shop.
	require.Equal(t, http.StatusBadRequest, m.notice(m.connection, "orders/create", "bad", object{"name": "x"}))
	m.boss.tell(m.page+"/status", url.Values{"status": {"disabled"}})
	require.Equal(t, http.StatusServiceUnavailable, m.notice(m.connection, "orders/create", "off", order))
}

// TestAShopThatDoesNotAnswer: whatever fails, nothing counts as done that is not, nothing is done twice, others are not
// held up, and the page says what is the matter.
func TestAShopThatDoesNotAnswer(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,50,5),($1,$3,50,5)`, m.warehouse, m.kaos, m.topi)
	on := []string{"import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on", "send_stock", "on", "place", "905"}
	m.set(m.connection, on...)
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", m.shop.place(1, "2026-12-02", item(11, 555, 5))))
	m.deliver()
	how := func() string {
		return m.text(`SELECT failures||' '||CASE WHEN paused_until IS NULL THEN 'goes on' ELSE ROUND(EXTRACT(EPOCH FROM paused_until-ran_at)/60)||' min' END||' '||trouble FROM marketplace_settings WHERE connection_id=$1`, m.connection)
	}
	run := func() { require.NoError(t, m.worker.Run(t.Context())) }

	// Down: asked three times about an order, and three times whether it works at all; then left alone for longer and longer.
	m.shop.fault = func(string) (int, http.Header, bool) { return http.StatusBadGateway, nil, false }
	asked := len(m.shop.asked)
	run()
	require.Len(t, m.shop.asked, asked+6)
	require.Equal(t, []string{"GET /orders/1.json", "GET /shop.json"}, slices.Compact(slices.Clone(m.shop.asked[asked:])))
	require.Regexp(t, `^1 2 min shopify: the shop answered 502`, how())
	asked = len(m.shop.asked)
	run()
	require.Len(t, m.shop.asked, asked, "it is left alone")
	m.work()
	m.work()
	require.Regexp(t, `^3 8 min `, how())
	require.Equal(t, "WAITING", m.state(1))
	page := m.see(m.boss, m.page)
	for _, text := range []string{"The shop does not answer, or refuses.", "the shop answered 502", "Tried again"} {
		require.Contains(t, page, text)
	}
	require.Contains(t, page, m.page+"/shop/resume")
	m.boss.quiet()
	_, said := m.boss.tell(m.page+"/shop/resume", nil)
	require.Contains(t, said, "tried again within some minutes")
	_, said = m.boss.tell(m.page+"/shop/resume", nil)
	require.Contains(t, said, "nothing was done")

	// Too busy: nothing is asked until it wants to be asked again.
	m.shop.fault = func(string) (int, http.Header, bool) {
		return http.StatusTooManyRequests, http.Header{"Retry-After": {"900.0"}}, false
	}
	asked = len(m.shop.asked)
	run()
	require.Len(t, m.shop.asked, asked+1)
	require.Regexp(t, `^1 15 min .*wait 15m`, how())
	m.shop.fault = func(req string) (int, http.Header, bool) {
		if m.shopTurn(asked + 2) {
			return http.StatusTooManyRequests, http.Header{"Retry-After": {"0.01"}}, false
		}
		return 0, nil, true
	}
	m.work()
	require.Equal(t, "IMPORTED made", m.state(1), "a moment later it had time")
	require.Equal(t, "0 goes on ", how())

	// The secret is not good any more, and is not written down anywhere.
	other := m.connect("Toko lain")
	m.mapAll(other)
	m.set(other, "import_orders", "on", "import_from", "2026-12-01")
	require.Equal(t, http.StatusAccepted, m.notice(other, "orders/create", "o", m.shop.place(500, "2026-12-02", item(51, 555, 1))))
	m.boss.tell(m.page+"/secret", url.Values{"secret": {strings.Replace(shopSecret, "shpat_good", "shpat_stale", 1)}, "anyway": {"on"}})
	m.exec(`UPDATE connector_connections SET status='healthy' WHERE id=$1`, m.connection)
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", m.shop.place(2, "2026-12-03", item(12, 555, 1))))
	m.work()
	require.Regexp(t, `^1 2 min .*does not let us in.*\(401: .*access token \[…\]`, how())
	require.Zero(t, m.id(`SELECT COUNT(*) FROM marketplace_settings WHERE trouble LIKE '%shpat%'`))
	require.Equal(t, "WAITING", m.state(2))
	require.Equal(t, "IMPORTED made", m.state(500), "the other shop has nothing to do with it")
	m.boss.tell(m.page+"/secret", url.Values{"secret": {shopSecret}})

	// Refused: that one is tried again later, and the others go on.
	m.shop.fault = func(req string) (int, http.Header, bool) {
		if req == "GET /orders/2.json" {
			return http.StatusForbidden, nil, false
		}
		return 0, nil, true
	}
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "c", m.shop.place(3, "2026-12-04", item(13, 555, 1))))
	m.work()
	require.Equal(t, "WAITING trouble", m.state(2))
	require.Contains(t, m.problem(2), "the shop answered 403")
	require.Equal(t, "IMPORTED made", m.state(3))
	require.Equal(t, "0 goes on ", how())
	require.Contains(t, m.see(m.seller, "/sales/shop-orders?state=PROBLEM"), "the shop answered 403")
	m.shop.fault = nil
	m.work()
	require.Equal(t, "IMPORTED made", m.state(2))

	// The answer to a shipment is lost. The shop has it, or it has not: it is told once in either case.
	sale := m.sale(1)
	m.confirm(sale)
	for i, taken := range []bool{true, false} {
		m.ship(sale, m.kaos, 2, fmt.Sprint("JNE-", i), "confirm", "ship")
		m.shop.fault = func(req string) (int, http.Header, bool) {
			if req == "POST /fulfillments.json" {
				return -1, nil, taken
			}
			return 0, nil, true
		}
		before := m.shop.count("POST /fulfillments")
		m.work()
		require.Equal(t, before+1, m.shop.count("POST /fulfillments"), "it is not repeated at once")
		require.Equal(t, "0 goes on ", how(), "the shop itself works")
		require.Contains(t, m.problem(1), "connection reset")
		m.shop.fault = nil
		m.work()
		m.work()
		require.Len(t, m.shop.parcels[1], i+1)
		require.Equal(t, fmt.Sprint("JNE-", i), m.shop.parcels[1][i]["tracking_number"])
	}

	// A shipment that it refuses does not count as told, and says so where the order is.
	m.shop.fault = func(req string) (int, http.Header, bool) {
		if req == "POST /fulfillments.json" {
			return http.StatusUnprocessableEntity, nil, false
		}
		return 0, nil, true
	}
	m.ship(sale, m.kaos, 1, "JNE-9", "confirm", "ship")
	m.work()
	require.Equal(t, "IMPORTED made trouble", m.state(1))
	require.Contains(t, m.see(m.seller, "/sales/shop-orders?state=PROBLEM"), "the shop answered 422")
	m.shop.fault = nil
	require.Contains(t, m.press(m.seller, 1, "ship"), "told again within some minutes")
	run()
	require.Len(t, m.shop.parcels[1], 3)
	require.Equal(t, "IMPORTED made", m.state(1))

	// Goods that the order at the shop does not have: somebody tells the shop, and says so.
	sale = m.sale(2)
	m.confirm(sale)
	m.shop.orders[2]["line_items"].([]object)[0]["fulfillable_quantity"] = int64(0)
	m.ship(sale, m.kaos, 1, "", "confirm", "ship")
	m.work()
	require.Contains(t, m.problem(2), "the shop does not wait for 1 × Kaos")
	require.Regexp(t, `<td><div>[^<]*the shop does not wait for 1 × Kaos`, m.see(m.boss, m.page), "in the language of the page")
	require.Contains(t, m.press(m.seller, 2, "shipped"), "Noted")
	m.work()
	require.Equal(t, "IMPORTED made", m.state(2))
	require.Empty(t, m.shop.parcels[2])

	// Stock that it refuses, for a variant that is gone.
	m.exec(`UPDATE connector_object_mappings SET remote_entity_id='404' WHERE connection_id=$1 AND remote_entity_id='556'`, m.connection)
	m.exec(`UPDATE inventory_balances SET qty=qty-1 WHERE warehouse_id=$1`, m.warehouse)
	m.work()
	page = m.see(m.boss, m.page)
	require.Contains(t, page, "Stock that the shop refuses")
	require.Contains(t, page, "the shop does not have it")
	// 50, less 6 that have left, less one that was lost, less one that order 3 waits for, less one for the other shop.
	require.EqualValues(t, 41, m.shop.stock[555000], "of the others it is told")
}

func (m *marketSuite) shopTurn(until int) bool { return len(m.shop.asked) <= until }

// TestWhatChangesAtTheShopLater: an order that is cancelled there is cancelled here while nothing has happened with it.
// Everything else is for somebody to decide, who then says so.
func TestWhatChangesAtTheShopLater(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,50,5)`, m.warehouse, m.kaos)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01")
	for id := int64(1); id <= 7; id++ {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("c", id), m.shop.place(id, "2026-12-02", item(10+id, 555, 3))))
	}
	m.work()
	tell := func(topic string, id int64, later time.Duration, with object) {
		t.Helper()
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, topic, fmt.Sprint(topic, id, later), m.shop.change(id, later, with)))
	}
	cancelled := object{"cancelled_at": "2026-12-02T10:00:00+07:00"}
	status := func(id int64) string { return m.text(`SELECT status::text FROM sales_orders WHERE id=$1`, m.sale(id)) }

	// Cancelled: before anything has happened, with a draft of a delivery, when goods have left, and with an invoice.
	m.confirm(m.sale(2))
	m.confirm(m.sale(3))
	m.confirm(m.sale(4))
	m.ship(m.sale(3), m.kaos, 1, "")
	m.ship(m.sale(4), m.kaos, 1, "", "confirm", "ship", "complete")
	m.exec(`INSERT INTO ar_invoices(number,customer_id,company_id,so_id,currency,subtotal,tax_amount,total,status,due_at,created_by) VALUES($1,$2,$3,$4,'IDR',1,0,1,'DRAFT',NOW(),$5)`, "INV-"+m.suffix, m.customer, m.company, m.sale(5), m.systemUser)
	for id := int64(1); id <= 5; id++ {
		tell("orders/cancelled", id, time.Hour, cancelled)
	}
	m.work()
	for id, want := range map[int64]string{1: "CANCELLED made/CANCELLED", 2: "CANCELLED made/CANCELLED", 3: "PROBLEM made/CONFIRMED", 4: "PROBLEM made/PROCESSING", 5: "PROBLEM made/DRAFT"} {
		require.Equal(t, want, m.state(id)+"/"+status(id), id)
	}
	require.Equal(t, "Dibatalkan di toko: #1 / Cancelled at the shop: #1", m.text(`SELECT cancellation_reason FROM sales_orders WHERE id=$1 AND cancelled_by=$2`, m.sale(1), m.systemUser))
	require.Contains(t, m.problem(3), "here its goods are being delivered or have left")
	require.Contains(t, m.problem(5), "there is an invoice for it here")
	// Its notice can be older than what is known of the order.
	tell("orders/updated", 7, 3*time.Hour, object{"note": "x"})
	m.work()
	require.Equal(t, "IMPORTED made", m.state(7))
	tell("orders/cancelled", 7, time.Hour, cancelled)
	m.work()
	require.Equal(t, "CANCELLED made/CANCELLED", m.state(7)+"/"+status(7))
	require.Contains(t, m.press(m.seller, 4, "settle"), "Noted")
	require.Equal(t, "CANCELLED made", m.state(4))
	// The money goes back after that. There is nothing more to do about it.
	back := object{"current_total_price": "0.00", "refunds": []object{{"transactions": []object{{"kind": "refund", "status": "success", "amount": "300000.00"}}}}}
	tell("orders/updated", 1, 2*time.Hour, back)
	tell("orders/updated", 4, 2*time.Hour, back)
	m.work()
	require.Equal(t, "CANCELLED made", m.state(1))
	require.Equal(t, "CANCELLED made", m.state(4))

	// A notice of money that was given back names the order only: the shop is asked for it.
	less := object{"line_items": []object{item(16, 555, 3)}, "current_total_price": "200000.00", "refunds": []object{{"transactions": []object{{"kind": "refund", "status": "success", "amount": "100000.00"}}}}}
	less["line_items"].([]object)[0]["current_quantity"] = int64(2)
	m.shop.change(6, time.Hour, less)
	m.shop.fault = func(string) (int, http.Header, bool) { return http.StatusBadGateway, nil, false }
	require.Equal(t, http.StatusServiceUnavailable, m.notice(m.connection, "refunds/create", "r", object{"id": 1, "order_id": 6}), "it is sent again")
	m.shop.fault = nil
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "refunds/create", "r", object{"id": 1, "order_id": 6}))
	m.work()
	require.Equal(t, "PROBLEM made", m.state(6))
	list := m.see(m.seller, "/sales/shop-orders?state=PROBLEM")
	for _, text := range []string{"This order has changed at the shop; adjust its sales order", "Barang 555: 2 now, 3 before", "The total at the shop is IDR 200.000,00 now, and was IDR 300.000,00", "The shop has given back IDR 100.000,00 now, and IDR 0,00 before"} {
		require.Contains(t, list, text)
	}
	require.Equal(t, "DRAFT", status(6))
	require.Equal(t, "300000.00", m.text(`SELECT total_amount::text FROM sales_orders WHERE id=$1`, m.sale(6)), "nothing changes by itself")
	require.Zero(t, m.id(`SELECT COUNT(*) FROM ar_credit_notes WHERE company_id=$1`, m.company)+m.id(`SELECT COUNT(*) FROM ar_payments WHERE company_id=$1`, m.company))

	// Somebody deals with what they saw. What has changed since is another matter.
	seen := regexp.MustCompile(`name="seen" value="([^"]+)"`)
	form := url.Values{"seen": {seen.FindStringSubmatch(m.see(m.seller, "/sales/shop-orders?q=%236"))[1]}}
	less["line_items"].([]object)[0]["current_quantity"] = int64(1)
	tell("orders/updated", 6, 3*time.Hour, less)
	m.work()
	path := fmt.Sprintf("/sales/shop-orders/%d/settle", m.id(`SELECT id FROM marketplace_orders WHERE company_id=$1 AND remote_id='6'`, m.company))
	m.seller.quiet()
	_, said := m.seller.tell(path, form)
	require.Contains(t, said, "nothing was done")
	require.Equal(t, "PROBLEM made", m.state(6))
	require.Contains(t, m.press(m.seller, 6, "settle"), "Noted")
	require.Equal(t, "IMPORTED made", m.state(6))
	// That it was shipped, for example, is no change of the order.
	tell("orders/updated", 6, 4*time.Hour, object{"fulfillment_status": "partial"})
	m.work()
	require.Equal(t, "IMPORTED made", m.state(6))
	require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='marketplace_order' AND action='settle' AND meta->>'order'='#6'`, m.company))
}

// TestWhoMayDealWithOrdersOfShops: those who see sales orders see the list, those who make or change them press the
// buttons, and nobody of another company learns of it. Other release profiles have none of it.
func TestWhoMayDealWithOrdersOfShops(t *testing.T) {
	m := newMarketSuite(t)
	elsewhere, _, _ := m.httpSuite.company("B")
	m.user("viewer", m.company, "sales.order.view")
	m.user("nobody", m.company, "sales.customer.view")
	m.user("orgviewer", m.company, "org.view")
	_, stranger := m.everything("stranger", elsewhere)
	viewer, nobody, orgviewer := m.signIn("viewer"), m.signIn("nobody"), m.signIn("orgviewer")
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", m.shop.place(1, "2026-12-02", item(1, 555, 1))))
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01")
	m.work()
	require.Equal(t, "PROBLEM", m.state(1))
	order := m.id(`SELECT id FROM marketplace_orders WHERE company_id=$1`, m.company)
	const list = "/sales/shop-orders"
	require.Contains(t, m.see(viewer, "/"), `href="/sales/shop-orders"`)
	require.NotContains(t, m.see(nobody, "/"), `href="/sales/shop-orders"`)
	require.Contains(t, m.see(viewer, list), "#1")
	require.NotContains(t, m.see(viewer, list), "<form method=\"post\" action=\"/sales/shop-orders")
	require.Equal(t, http.StatusForbidden, nobody.do(http.MethodGet, list, nil, nil).Code)
	require.NotContains(t, m.see(stranger, list), "#1")
	require.NotContains(t, m.see(stranger, list), "Toko Kaos")
	for _, button := range []string{"again", "leave", "settle", "ship", "shipped"} {
		path := fmt.Sprintf("%s/%d/%s", list, order, button)
		require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, path, nil, nil).Code, button)
		require.Equal(t, http.StatusForbidden, nobody.do(http.MethodPost, path, nil, nil).Code, button)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path, nil, nil).Code, button)
	}
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, list+"/again", nil, nil).Code)
	stranger.tell(list+"/again", nil)
	require.Equal(t, "PROBLEM", m.state(1))
	require.Contains(t, m.see(orgviewer, m.page), "Make drafts of sales orders")
	require.NotContains(t, m.see(orgviewer, m.page), m.page+"/shop")
	for _, path := range []string{m.page + "/shop", m.page + "/shop/resume"} {
		require.Equal(t, http.StatusForbidden, orgviewer.do(http.MethodPost, path, nil, nil).Code, path)
		require.Equal(t, http.StatusForbidden, m.seller.do(http.MethodPost, path, nil, nil).Code, path)
	}
	m.user("theirs", elsewhere, "org.edit", "org.view")
	require.Equal(t, http.StatusNotFound, m.signIn("theirs").do(http.MethodPost, m.page+"/shop", url.Values{"tolerance": {"5"}}, nil).Code)
	require.Equal(t, "0.00", m.text(`SELECT tolerance::text FROM marketplace_settings WHERE connection_id=$1`, m.connection))

	// All of them again, after a mapping was missing for several; and leaving one out.
	m.mapAll(m.connection)
	m.seller.quiet()
	_, said := m.seller.tell(list+"/again", url.Values{"back": {"state=PROBLEM"}})
	require.Contains(t, said, "They are tried again")
	require.Contains(t, said, `value="PROBLEM" data-bilingual selected`)
	require.Equal(t, "WAITING", m.state(1))
	require.Contains(t, m.press(m.seller, 1, "leave"), "Left out by seller")
	m.work()
	require.Equal(t, "SKIPPED", m.state(1))
	require.Zero(t, m.sales())
	m.press(m.seller, 1, "again")
	m.work()
	require.Equal(t, "IMPORTED made", m.state(1))
	require.Equal(t, "again:1 leave:#1 again:#1", m.text(`SELECT STRING_AGG(action||':'||(meta->>'order'),' ' ORDER BY id) FROM audit_logs WHERE company_id=$1 AND entity='marketplace_order' AND actor_id<>$2`, m.company, m.systemUser))
}

// TestTwoWorkersForOneShop: whoever comes second leaves the shop to the first, so an order is taken over and shipped once.
func TestTwoWorkersForOneShop(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,50,5)`, m.warehouse, m.kaos)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on", "send_stock", "on", "place", "905")
	order := m.shop.place(1, "2026-12-02", item(11, 555, 10))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", order))
	m.deliver()
	both := func() {
		var running sync.WaitGroup
		m.shop.while = func(string) { time.Sleep(20 * time.Millisecond) }
		for range 8 {
			running.Go(func() {
				if err := m.worker.Run(t.Context()); err != nil {
					t.Error(err)
				}
			})
		}
		running.Wait()
		m.shop.while = nil
	}
	both()
	require.EqualValues(t, 1, m.sales())
	require.Equal(t, 1, m.shop.count("GET /orders/1.json"), "the others do not even ask")
	require.Equal(t, 2, m.shop.set, "each product once")
	m.confirm(m.sale(1))
	m.ship(m.sale(1), m.kaos, 2, "JNE-1", "confirm", "ship")
	both()
	require.Len(t, m.shop.parcels[1], 1, "more of it waits, so telling it twice would ship twice")
}

// TestWhatCanStillBeSold: what is there, less what is on hold, what orders wait for, here and in every shop that sells
// from this warehouse, and what is kept back.
func TestWhatCanStillBeSold(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,100,5),($1,$3,20.75,5)`, m.warehouse, m.kaos, m.topi)
	stock := []string{"send_stock", "on", "place", "905"}
	m.set(m.connection, stock...)
	left := func() string {
		t.Helper()
		m.work()
		return fmt.Sprint(m.shop.stock[555000], " ", m.shop.stock[556000])
	}
	require.Equal(t, "100 20", left())
	m.set(m.connection, append(stock, "keep_back", "5")...)
	require.Equal(t, "95 15", left())

	// Sales orders: drafts of people do not count, what was confirmed does, until it has left.
	clerk := m.id(`SELECT id FROM users WHERE email=$1`, m.email("seller"))
	sale := func(status string, quantity int, warehouse any) int64 {
		order := m.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES('SO-'||gen_random_uuid(),$1,$2,'2026-12-01',$3::sales_order_status,$4) RETURNING id`, m.company, m.customer, status, clerk)
		m.exec(`INSERT INTO sales_order_lines(sales_order_id,product_id,quantity,uom,unit_price,line_total,line_order,fulfillment_warehouse_id) VALUES($1,$2,$3::int,'PCS',7,7*$3::int,1,$4)`, order, m.kaos, quantity, warehouse)
		return order
	}
	sale("DRAFT", 10, m.warehouse)
	sale("CANCELLED", 10, m.warehouse)
	sale("CONFIRMED", 10, m.httpSuite.warehouse(m.company, "Other"))
	require.Equal(t, "95 15", left())
	confirmed := sale("CONFIRMED", 10, m.warehouse)
	require.Equal(t, "85 15", left())
	m.ship(confirmed, m.kaos, 4, "")
	require.Equal(t, "85 15", left(), "a draft of a delivery takes from what the order waits for")
	delivery := m.id(`SELECT MAX(id) FROM delivery_orders WHERE sales_order_id=$1`, confirmed)
	for _, step := range []string{"confirm", "ship", "complete"} {
		m.seller.tell(fmt.Sprintf("/delivery/orders/%d/%s", delivery, step), url.Values{"delivered_at": {time.Now().Format(time.DateOnly)}})
		require.Equal(t, "85 15", left(), step)
	}
	require.Equal(t, "96.0000", m.text(`SELECT qty::text FROM inventory_balances WHERE product_id=$1`, m.kaos))

	// Orders of shops that wait here, until somebody leaves them out or the shop has shipped them itself. Those from before
	// the day of the import are not waited for, and the ones of another shop count as well.
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", m.shop.place(1, "2026-12-02", item(11, 555, 7))))
	require.Equal(t, "78 15", left())
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/updated", "b", m.shop.change(1, time.Hour, object{"line_items": []object{{"id": 11, "variant_id": 555, "title": "x", "quantity": 7, "fulfillable_quantity": 2, "price": "100000.00"}}})))
	require.Equal(t, "83 15", left())
	m.press(m.seller, 1, "leave")
	require.Equal(t, "85 15", left())
	other := m.connect("Toko kedua")
	m.exec(`INSERT INTO connector_object_mappings(company_id,connection_id,local_entity_type,local_entity_id,remote_entity_type,remote_entity_id) SELECT company_id,$2,local_entity_type,local_entity_id,remote_entity_type,CASE WHEN remote_entity_id='555' THEN '9555' ELSE remote_entity_id END FROM connector_object_mappings WHERE connection_id=$1`, m.connection, other)
	require.Equal(t, http.StatusAccepted, m.notice(other, "orders/create", "c", m.shop.place(2, "2026-12-02", item(21, 9555, 6))))
	require.Equal(t, http.StatusAccepted, m.notice(other, "orders/create", "d", m.shop.place(3, "2026-11-02", item(31, 9555, 1))))
	require.Equal(t, "78 15", left())
	m.set(other, "import_orders", "on", "import_from", "2026-12-01")
	require.Equal(t, "79 15", left(), "it is a draft now, and the old one is not waited for")
	require.Equal(t, "IMPORTED made", m.state(2))

	// On hold: a lot, goods without one, and everything.
	m.exec(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number,qty_on_hand) VALUES($1,$2,'L1',30),($1,$2,'L2',20)`, m.kaos, m.warehouse)
	hold := func(product any, lot any) int64 {
		return m.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,lot_id) VALUES($1,'INVENTORY',1,'suite',$2,$3,$4) RETURNING id`, m.company, clerk, product, lot)
	}
	lot := hold(m.kaos, m.id(`SELECT id FROM inventory_lots WHERE product_id=$1 AND lot_number='L1'`, m.kaos))
	require.Equal(t, "49 15", left())
	all := hold(m.topi, nil)
	require.Equal(t, "49 0", left())
	m.exec(`UPDATE qms_holds SET status='RELEASED' WHERE id=ANY($1)`, []int64{lot, all})
	require.Equal(t, "79 15", left())

	// Never below nothing, and nothing of a product that is not sold any more.
	m.exec(`UPDATE inventory_balances SET qty=3 WHERE product_id=$1`, m.kaos)
	m.exec(`UPDATE products SET is_active=FALSE WHERE id=$1`, m.topi)
	require.Equal(t, "0 0", left())

	// Somebody has changed it at the shop: that is put right within a day.
	told := m.shop.set
	m.shop.stock[555000] = 12
	require.Equal(t, "12 0", left())
	m.exec(`UPDATE marketplace_stock SET sent_at=NOW()-INTERVAL '25 hours' WHERE connection_id=$1`, m.connection)
	require.Equal(t, "0 0", left())
	require.Equal(t, told+2, m.shop.set)

	// Without a warehouse there is nothing to count.
	m.exec(`DELETE FROM connector_object_mappings WHERE connection_id=$1 AND remote_entity_type='warehouse'`, m.connection)
	m.work()
	require.Contains(t, m.see(m.boss, m.page), "map the warehouse that ships first")
}

// TestWhoHasOrderedIsForgotten: some time after an order is done nobody finds here any more who has made it; what was sold
// stays.
func TestWhoHasOrderedIsForgotten(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01")
	for id := int64(1); id <= 3; id++ {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("c", id), m.shop.place(id, "2026-12-02", item(10+id, 555, 3))))
	}
	m.work()
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "w", m.shop.place(4, "2026-11-02", item(14, 555, 3)))) // it waits
	m.work()
	who := func() string {
		return m.text(`SELECT (SELECT COUNT(*) FROM marketplace_orders WHERE company_id=$1 AND contact::text LIKE '%Melati%')||' '||(SELECT COUNT(*) FROM connector_inbox_events WHERE company_id=$1 AND raw_payload::text LIKE '%Melati%')||' '||
			(SELECT COUNT(*) FROM connector_canonical_events WHERE company_id=$1 AND payload::text LIKE '%Melati%')||' '||(SELECT COUNT(*) FROM outbox_events WHERE company_id=$1 AND payload::text LIKE '%Melati%')`, m.company)
	}
	later := func(interval string) {
		m.exec(`UPDATE marketplace_orders SET updated_at=updated_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE sales_orders SET updated_at=updated_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE connector_inbox_events SET created_at=created_at-$2::interval,processed_at=processed_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE connector_canonical_events SET created_at=created_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE outbox_events SET published_at=published_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE marketplace_settings SET tidied_at=tidied_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.work()
	}
	require.Equal(t, "4 4 4 4", who())
	later("29 days")
	require.Equal(t, "4 4 4 4", who())
	later("2 days")
	require.Equal(t, "4 0 0 0", who(), "the order has what the notices said")
	require.Contains(t, m.see(m.seller, "/sales/shop-orders"), "Melati")
	m.exec(`UPDATE sales_orders SET updated_at=NOW() WHERE id=$1`, m.sale(3))
	later("60 days")
	require.Equal(t, "2 0 0 0", who(), "something has happened with one of them, and one waits")
	require.Contains(t, m.see(m.seller, "/sales/shop-orders?q=%231"), "The data of the customer was removed")
	require.Contains(t, m.see(m.seller, "/sales/shop-orders?q=%231"), "3 × Barang 555")
	later("300 days")
	require.Equal(t, "0 0 0 0", who())
}

// TestShopsAreServedByFullOnly: the other profiles have no page for them, and take no notices.
func TestShopsAreServedByFullOnly(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, _, _ := f.company("A")
			f.user("boss", company, shared.PermOrgEdit, shared.PermOrgView)
			boss := f.signIn("boss")
			_, seller := f.everything("seller", company)
			connection := f.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'shopify','marketplace','Toko','x','healthy') RETURNING id`, company)
			require.Equal(t, http.StatusNotFound, seller.do(http.MethodGet, "/sales/shop-orders", nil, nil).Code)
			require.Equal(t, http.StatusNotFound, seller.do(http.MethodPost, "/sales/shop-orders/again", nil, nil).Code)
			require.NotContains(t, seller.do(http.MethodGet, "/", nil, nil).Body.String(), "shop-orders")
			require.Equal(t, http.StatusNotFound, boss.do(http.MethodPost, fmt.Sprintf("/settings/integrations/%d/shop", connection), url.Values{"tolerance": {"0"}}, nil).Code)
			require.Equal(t, http.StatusNotFound, seller.do(http.MethodPost, fmt.Sprintf("/webhooks/connectors/%d/%d", company, connection), nil, nil).Code)
			require.NotContains(t, boss.do(http.MethodGet, fmt.Sprintf("/settings/integrations/%d", connection), nil, nil).Body.String(), "Make drafts of sales orders")
		})
	}
}

// TestTheSalesOrderHasTheTotalOfTheShop: with VAT in the prices, a discount and shipping, as it is stored; and what cannot
// be written to the cent waits until somebody accepts a cent. The cost of shipping is delivered here, and is no goods there.
func TestTheSalesOrderHasTheTotalOfTheShop(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	cost := m.product(m.company, "Ongkir")
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,50,5),($1,$3,1000,0)`, m.warehouse, m.kaos, cost)
	settings := []string{"import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on"}
	m.set(m.connection, settings...)
	vat := func(amount string) []object { return []object{{"rate": 0.11, "price": amount, "title": "PPN"}} }
	order := m.shop.place(1, "2026-12-02", item(11, 555, 3))
	line := order["line_items"].([]object)[0]
	line["discount_allocations"], line["tax_lines"] = []object{{"amount": "31000.00"}}, vat("26657.66")
	order["shipping_lines"] = []object{{"id": 91, "title": "JNE", "price": "22200.00", "tax_lines": vat("2200.00")}}
	order["taxes_included"], order["total_tax"], order["total_price"], order["current_total_price"] = true, "28857.66", "291200.00", "291200.00"
	fifty := m.shop.place(2, "2026-12-02", item(12, 556, 1))
	fifty["line_items"].([]object)[0]["price"], fifty["line_items"].([]object)[0]["tax_lines"] = "50000.00", vat("4954.95")
	fifty["taxes_included"], fifty["total_tax"], fifty["current_total_price"] = true, "4954.95", "50000.00"
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", order))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", fifty))
	m.work()
	require.Contains(t, m.problem(1), "Choose a product for the cost of shipping")
	require.Contains(t, m.problem(2), "The total would be IDR 49.999,99 here and is IDR 50.000,00 at the shop: IDR 0,01 apart")
	require.Zero(t, m.sales())
	m.set(m.connection, append(settings, "shipping_sku", m.text(`SELECT sku FROM products WHERE id=$1`, cost), "tolerance", "0.01")...)
	m.press(m.seller, 1, "again")
	m.press(m.seller, 2, "again")
	m.work()
	total := func(id int64) string {
		return m.text(`SELECT subtotal||' '||tax_amount||' '||total_amount||' '||(SELECT SUM(line_total) FROM sales_order_lines WHERE sales_order_id=o.id) FROM sales_orders o WHERE id=$1`, m.sale(id))
	}
	require.Equal(t, "262342.34 28857.66 291200.00 291200.00", total(1))
	require.Equal(t, "45045.04 4954.95 49999.99 49999.99", total(2))

	sale := m.sale(1)
	m.confirm(sale)
	m.ship(sale, cost, 1, "JNE-1", "confirm", "ship")
	m.set(m.connection, append(settings, "shipping_sku", "")...) // another way since
	m.work()
	require.Equal(t, "IMPORTED made", m.state(1), m.problem(1))
	require.Empty(t, m.shop.parcels[1])
}

// TestOneBadRecordDoesNotStopTheShop: what the shop fails about, or answers with nonsense, waits for itself, and is named on
// the page of the shop. Only when several things in a row fail it is the shop.
func TestOneBadRecordDoesNotStopTheShop(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,50,5),($1,$3,50,5)`, m.warehouse, m.kaos, m.topi)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01", "send_shipments", "on", "send_stock", "on", "place", "905")
	for id := int64(1); id <= 2; id++ {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("a", id), m.shop.place(id, "2026-12-02", item(10+id, 555, 2))))
	}
	m.work()
	for id := int64(1); id <= 2; id++ {
		m.confirm(m.sale(id))
		m.ship(m.sale(id), m.kaos, 1, fmt.Sprint("JNE-", id), "confirm", "ship")
	}
	run := func() { t.Helper(); m.deliver(); require.NoError(t, m.worker.Run(t.Context())) }
	how := func() string {
		return m.text(`SELECT failures||' '||CASE WHEN paused_until IS NULL THEN 'goes on' ELSE 'pause' END||' '||trouble FROM marketplace_settings WHERE connection_id=$1`, m.connection)
	}
	own := func(order int64) string {
		return m.text(`SELECT failures||' '||(next_attempt_at>NOW()+INTERVAL '1 minute') FROM marketplace_orders WHERE company_id=$1 AND remote_id=$2::text`, m.company, fmt.Sprint(order))
	}

	// Order 10 and the parcel of order 1 always end in a failure, order 12 is written in a way that nobody can read, and the
	// stock of one product cannot be set. Everything else goes on at once.
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", m.shop.place(10, "2026-12-02", item(110, 555, 1))))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "c", m.shop.place(12, "2026-12-02", item(112, 555, 1))))
	m.shop.orders[12] = maps.Clone(m.shop.orders[12])
	m.shop.orders[12]["current_total_price"] = "one third"
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "d", m.shop.place(11, "2026-12-03", item(111, 555, 1))))
	m.exec(`UPDATE marketplace_stock SET item='' WHERE connection_id=$1`, m.connection)
	m.exec(`UPDATE inventory_balances SET qty=qty+7 WHERE warehouse_id=$1`, m.warehouse)
	m.shop.fault = func(req string) (int, http.Header, bool) {
		switch req {
		case "GET /orders/10.json", "GET /orders/1/fulfillment_orders.json", "GET /variants/556.json":
			return http.StatusInternalServerError, nil, false
		}
		return 0, nil, true
	}
	itself := m.shop.count("GET /shop.json")
	run()
	require.Equal(t, "IMPORTED made", m.state(11))
	require.Equal(t, "WAITING trouble", m.state(10))
	require.Contains(t, m.problem(10), "the shop answered 500")
	require.Contains(t, m.problem(12), "the answer of the shop cannot be read")
	require.Equal(t, "1 true / 1 true / 1 true", own(10)+" / "+own(12)+" / "+own(1), "each has a pause of its own")
	require.Empty(t, m.shop.parcels[1])
	require.Len(t, m.shop.parcels[2], 1)
	require.EqualValues(t, 50+7-2-2-3, m.shop.stock[555000], "two have left, two are still to go, and three orders wait for one each")
	require.Equal(t, "0 goes on ", how())
	require.Equal(t, itself+1, m.shop.count("GET /shop.json"), "it is asked once whether it works")
	page := m.see(m.boss, m.page)
	for _, text := range []string{"Orders that fail at the shop", "#10", "#12", "#1<", "the shop answered 500", "Stock that the shop refuses"} {
		require.Contains(t, page, text)
	}
	require.NotContains(t, page, "The shop does not answer, or refuses.")
	asked := m.shop.count("GET /orders/10.json")
	run()
	require.Equal(t, asked, m.shop.count("GET /orders/10.json"), "it is not due")
	require.Equal(t, "0 goes on ", how())

	// Several that fail, but not in a row, or that cannot be read, do not make it the shop either.
	for id := int64(30); id <= 37; id++ {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("f", id), m.shop.place(id, "2026-12-04", item(100+id, 555, 1))))
		if id >= 35 {
			m.shop.orders[id] = maps.Clone(m.shop.orders[id])
			m.shop.orders[id]["current_total_price"] = "one third"
		}
	}
	m.shop.fault = func(req string) (int, http.Header, bool) {
		if req == "GET /orders/30.json" || req == "GET /orders/32.json" || req == "GET /orders/34.json" {
			return http.StatusInternalServerError, nil, false
		}
		return 0, nil, true
	}
	run()
	require.Equal(t, "0 goes on ", how())
	for id := int64(30); id <= 37; id++ {
		require.Equal(t, map[bool]string{true: "IMPORTED made", false: "WAITING trouble"}[id == 31 || id == 33], m.state(id), id)
		if id >= 35 {
			m.shop.orders[id]["current_total_price"] = "100000.00"
		}
	}

	// Three in a row, each about something else: no more orders in this run, but the stock is told, and the page says about what
	// the shop failed last. Those that have never failed come first afterwards.
	for id := int64(20); id <= 24; id++ {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("e", id), m.shop.place(id, "2026-12-04", item(100+id, 555, 1))))
	}
	bad := func(req string) bool { return req >= "GET /orders/20" && req < "GET /orders/23" }
	m.shop.fault = func(req string) (int, http.Header, bool) {
		if bad(req) {
			return http.StatusInternalServerError, nil, false
		}
		return 0, nil, true
	}
	m.exec(`UPDATE inventory_balances SET qty=qty+100 WHERE warehouse_id=$1`, m.warehouse)
	told := m.shop.stock[555000]
	run()
	require.Regexp(t, `^0 goes on .*/ The shop has failed about 3 things in a row, the last one #22: shopify: the shop answered 500`, how())
	require.Equal(t, "WAITING", m.state(23))
	require.Greater(t, m.shop.stock[555000], told+80, "orders that fail do not keep the stock back")
	require.Contains(t, m.see(m.boss, m.page), "The shop has failed about 3 things in a row, the last one #22")
	m.work()
	require.Equal(t, "IMPORTED made/IMPORTED made", m.state(23)+"/"+m.state(24), "three that fail for ever do not keep the others waiting")

	// If the next thing fails as well, whatever it is, the shop does not work, although it says so.
	m.exec(`UPDATE marketplace_orders SET next_attempt_at=NOW() WHERE connection_id=$1`, m.connection)
	m.exec(`UPDATE inventory_balances SET qty=qty-100 WHERE warehouse_id=$1`, m.warehouse)
	m.shop.fault = func(req string) (int, http.Header, bool) {
		if req == "GET /shop.json" {
			return 0, nil, true
		}
		return http.StatusInternalServerError, nil, false
	}
	run()
	require.Regexp(t, `^1 pause .*/ The shop has failed about 4 things in a row`, how())
	m.exec(`UPDATE marketplace_settings SET paused_until=NULL WHERE connection_id=$1`, m.connection)
	m.exec(`UPDATE marketplace_orders SET next_attempt_at=NOW() WHERE connection_id=$1`, m.connection)
	m.shop.fault = nil
	m.shop.orders[12]["current_total_price"] = "100000.00"
	m.work()
	for _, id := range []int64{10, 12, 20, 21, 22} {
		require.Equal(t, "IMPORTED made", m.state(id), id)
	}
	require.Len(t, m.shop.parcels[1], 1)
	require.NotContains(t, m.see(m.boss, m.page), "Orders that fail at the shop")
}

// TestASalesOrderIsThereOnlyWithItsNote: whatever stops the worker while it takes an order over, there is either a sales order
// that follows what happens at the shop, or none.
func TestASalesOrderIsThereOnlyWithItsNote(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01")
	place := func(id int64) {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", fmt.Sprint("a", id), m.shop.place(id, "2026-12-02", item(10+id, 555, 4))))
	}
	// The connection to the database dies when the sales order is to be noted.
	m.exec(`CREATE FUNCTION suite_dies() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.sales_order_id IS NOT NULL AND OLD.sales_order_id IS NULL THEN PERFORM pg_terminate_backend(pg_backend_pid()); PERFORM pg_sleep(1); END IF; RETURN NEW; END $$`)
	m.exec(`CREATE TRIGGER suite_dies BEFORE UPDATE ON marketplace_orders FOR EACH ROW EXECUTE FUNCTION suite_dies()`)
	t.Cleanup(func() {
		m.exec(`DROP TRIGGER IF EXISTS suite_dies ON marketplace_orders`)
		m.exec(`DROP FUNCTION suite_dies()`)
	})
	for id := int64(1); id <= 3; id++ {
		place(id)
	}
	m.work()
	require.Zero(t, m.sales(), "none without its note")
	require.Zero(t, m.id(`SELECT COUNT(*) FROM connector_object_mappings WHERE connection_id=$1 AND remote_entity_type='order'`, m.connection))
	require.Equal(t, "WAITING trouble", m.state(1))
	m.exec(`DROP TRIGGER suite_dies ON marketplace_orders`)

	// Meanwhile one is cancelled at the shop, one is changed there, and somebody leaves one out.
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/cancelled", "b", m.shop.change(1, time.Hour, object{"cancelled_at": "2026-12-02T10:00:00+07:00"})))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/updated", "c", m.shop.change(2, time.Hour, object{"line_items": []object{item(12, 555, 2)}, "current_total_price": "200000.00"})))
	m.deliver()
	m.press(m.seller, 3, "leave")
	m.work()
	require.Equal(t, "CANCELLED/IMPORTED made/SKIPPED", m.state(1)+"/"+m.state(2)+"/"+m.state(3))
	require.EqualValues(t, 1, m.sales())
	require.Equal(t, "200000.00", m.text(`SELECT total_amount::text FROM sales_orders WHERE id=$1`, m.sale(2)))

	// The same while the sales order is being made: it is not.
	for id, meanwhile := range map[int64]string{4: `cancelled_at=NOW(),state='CANCELLED'`, 5: `state='SKIPPED',problem='suite'`} {
		place(id)
		m.deliver()
		m.shop.while = func(req string) {
			if req == fmt.Sprintf("GET /orders/%d.json", id) { // after what is known was read, so that only the transaction can tell
				m.exec(`CREATE OR REPLACE FUNCTION suite_dies() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE marketplace_orders SET ` + meanwhile + ` WHERE id=(SELECT id FROM marketplace_orders WHERE remote_id=NEW.remote_entity_id AND connection_id=NEW.connection_id); RETURN NEW; END $$`)
				m.exec(`DROP TRIGGER IF EXISTS suite_dies ON connector_object_mappings`)
				m.exec(`CREATE TRIGGER suite_dies BEFORE INSERT ON connector_object_mappings FOR EACH ROW EXECUTE FUNCTION suite_dies()`)
			}
		}
		m.work()
		m.shop.while = nil
		m.exec(`DROP TRIGGER suite_dies ON connector_object_mappings`)
		require.EqualValues(t, 1, m.sales(), "order %d", id)
		require.Equal(t, "WAITING", m.state(id), "what the trigger did went with the transaction")
		m.press(m.seller, id, "leave")
	}

	// There is a sales order already, of which nobody knows what it was made of: somebody has to compare them.
	place(6)
	m.exec(`INSERT INTO connector_object_mappings(company_id,connection_id,local_entity_type,local_entity_id,remote_entity_type,remote_entity_id) VALUES($1,$2,'sales_order',(SELECT id FROM sales_orders WHERE id=$3),'order','6')`, m.company, m.connection,
		m.id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,created_by) VALUES('SO-'||gen_random_uuid(),$1,$2,'2026-12-01',$3) RETURNING id`, m.company, m.customer, m.systemUser))
	m.work()
	m.work()
	require.Equal(t, "PROBLEM made", m.state(6))
	require.Contains(t, m.problem(6), "Barang 555: 4 now, 0 before")
	require.Contains(t, m.press(m.seller, 6, "settle"), "Noted")
	require.Equal(t, "IMPORTED made", m.state(6))
}

// TestANoticeThatCannotBeReadIsSeen: its order is missing, so those who deal with orders are told, and find out which. Neither
// it nor news that nobody could handle keep who has ordered for longer than others do.
func TestANoticeThatCannotBeReadIsSeen(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	elsewhere, _, _ := m.httpSuite.company("B")
	_, stranger := m.everything("stranger", elsewhere)
	m.user("viewer", m.company, "sales.order.view")
	viewer := m.signIn("viewer")
	order := m.shop.place(1, "2026-12-02", item(11, 555, 1))
	order["note"] = "tolong cepat"
	order["line_items"].([]object)[0]["tax_lines"] = []object{{"rate": "a tenth", "price": "9909.91"}}
	require.Equal(t, http.StatusBadRequest, m.notice(m.connection, "orders/create", "a", order), "it is the first notice of this shop")
	require.Equal(t, http.StatusBadRequest, m.notice(m.connection, "orders/create", "b", object{"name": "#9", "id": 9, "email": "sari@customer.example"}))
	m.work()
	require.Len(t, *m.mail, 1, "those who take orders over are told")
	require.Contains(t, (*m.mail)[0].Subject, "Orders of a shop need somebody")
	list := m.see(m.seller, "/sales/shop-orders?state=PROBLEM")
	for _, text := range []string{"News that could not be read", "#1", "#9", "a tenth", "is no rate", "the order has no date"} {
		require.Contains(t, list, text)
	}
	require.NotContains(t, m.see(stranger, "/sales/shop-orders"), "News that could not be read")
	require.NotContains(t, m.see(m.seller, "/sales/shop-orders?state=WAITING"), "News that could not be read")
	refused := m.id(`SELECT id FROM connector_inbox_events WHERE company_id=$1 AND raw_payload->>'name'='#9'`, m.company)
	done := fmt.Sprintf("/sales/shop-orders/notices/%d/done", refused)
	require.Contains(t, list, done)
	require.NotContains(t, m.see(viewer, "/sales/shop-orders"), done)
	require.Equal(t, http.StatusForbidden, viewer.do(http.MethodPost, done, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, done, nil, nil).Code)
	m.seller.quiet()
	_, said := m.seller.tell(done, nil)
	require.Contains(t, said, "Noted")
	require.NotContains(t, said, "#9")
	_, said = m.seller.tell(done, nil)
	require.Contains(t, said, "nothing was done")
	require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='connector_notice' AND action='done' AND meta->>'order'='#9'`, m.company))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", object{"name": "#9", "id": 9, "email": "sari@customer.example"}), "somebody has dealt with it")

	// The shop sends it again, and now it can be read.
	order["line_items"].([]object)[0]["tax_lines"] = []object{}
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", order))
	m.deliver()
	require.Equal(t, "WAITING", m.state(1))
	require.NotContains(t, m.see(m.seller, "/sales/shop-orders"), "News that could not be read")

	// Of one that stays unreadable, and of news that nobody could handle, no more is kept than of others.
	require.Equal(t, http.StatusBadRequest, m.notice(m.connection, "orders/create", "c", object{"name": "#8", "id": 8, "email": "sari@customer.example"}))
	m.exec(`INSERT INTO outbox_events(company_id,correlation_id,event_type,aggregate_type,aggregate_id,payload,publish_attempts,last_error) VALUES($1,gen_random_uuid(),'ecommerce.order.created','ConnectorConnection',$2,'{"email":"sari@customer.example"}',10,'x')`, m.company, m.connection)
	who := func() string {
		return m.text(`SELECT (SELECT COUNT(*) FROM connector_inbox_events WHERE company_id=$1 AND raw_payload::text LIKE '%sari@%')||' '||(SELECT COUNT(*) FROM connector_canonical_events WHERE company_id=$1 AND payload::text LIKE '%sari@%')||' '||(SELECT COUNT(*) FROM outbox_events WHERE company_id=$1 AND payload::text LIKE '%sari@%')`, m.company)
	}
	later := func(interval string) {
		m.exec(`UPDATE connector_inbox_events SET created_at=created_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE connector_canonical_events SET created_at=created_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE outbox_events SET created_at=created_at-$2::interval,published_at=published_at-$2::interval WHERE company_id=$1`, m.company, interval)
		m.exec(`UPDATE marketplace_settings SET tidied_at=tidied_at-$2::interval WHERE company_id=$1`, m.company, interval)
		require.NoError(t, m.worker.Run(t.Context()))
	}
	require.Equal(t, "3 1 2", who())
	later("29 days")
	require.Equal(t, "3 1 2", who())
	later("2 days")
	require.Equal(t, "0 0 1", who(), "one that waits for somebody to try it again")
	later("340 days")
	require.Equal(t, "0 0 0", who())
}

// TestTheSameShopTwice: a second connection to a shop does not make sales orders of what the first one has taken over.
func TestTheSameShopTwice(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	order := m.shop.place(1, "2026-12-02", item(11, 555, 1))
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", order))
	second := m.connectTo("Toko Kaos baru", "KAOS.myshopify.example/")
	m.mapAll(second)
	require.Equal(t, http.StatusAccepted, m.notice(second, "orders/create", "b", order))
	on := []string{"import_orders", "on", "import_from", "2026-12-01"}
	_, said := m.set(second, on...)
	require.Contains(t, said, "Saved", "the first one takes nothing over")
	m.set(second)
	m.set(m.connection, on...)
	code, said := m.set(second, on...)
	require.Equal(t, http.StatusUnprocessableEntity, code)
	require.Contains(t, said, "The orders of this shop are taken over through the connection Toko Kaos already, and would come twice.")
	require.Regexp(t, `name="import_orders" checked`, said)
	m.work()
	require.EqualValues(t, 1, m.sales())

	// Also if the first one is switched off, or both were on before anything was taken over.
	m.boss.tell(m.page+"/status", url.Values{"status": {"disabled"}})
	code, _ = m.set(second, on...)
	require.Equal(t, http.StatusUnprocessableEntity, code)
	m.exec(`UPDATE marketplace_settings SET import_orders=TRUE,import_from='2026-12-01' WHERE connection_id=$1`, second)
	m.work()
	require.EqualValues(t, 1, m.sales())
	require.Contains(t, m.see(m.boss, fmt.Sprintf("/settings/integrations/%d", second)), "would come twice. Use that one, and replace its secret if necessary")

	// Another shop has nothing to do with it.
	other := m.connect("Toko Topi")
	m.mapAll(other)
	require.Equal(t, http.StatusAccepted, m.notice(other, "orders/create", "c", order))
	_, said = m.set(other, on...)
	require.Contains(t, said, "Saved")
	m.work()
	require.EqualValues(t, 2, m.sales())
}

// TestWhatElseComesFromAShop: changed and changed back, goods on an order that was empty, and what the database does not take.
func TestWhatElseComesFromAShop(t *testing.T) {
	m := newMarketSuite(t)
	m.mapAll(m.connection)
	m.set(m.connection, "import_orders", "on", "import_from", "2026-12-01")
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "a", m.shop.place(1, "2026-12-02", item(11, 555, 3))))
	empty := item(12, 555, 1)
	empty["current_quantity"] = int64(0)
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "b", m.shop.place(2, "2026-12-02", empty)))
	noted := m.shop.place(3, "2026-12-02", item(13, 555, 1))
	noted["note"], noted["name"] = "a\x00b", "#3\x00"
	require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/create", "c", noted))
	half := []byte(`{"id":4,"name":"#4","note":"\ud83d","created_at":"2026-11-02T09:00:00+07:00","currency":"IDR","total_price":"1.00","line_items":[]}`) // half of an emoji
	mac := hmac.New(sha256.New, []byte("whsec"))
	mac.Write(half)
	require.Equal(t, http.StatusAccepted, m.send(m.connection, "orders/create", "d", base64.StdEncoding.EncodeToString(mac.Sum(nil)), half))
	m.work()
	require.Equal(t, "IMPORTED made/SKIPPED/IMPORTED made/WAITING", m.state(1)+"/"+m.state(2)+"/"+m.state(3)+"/"+m.state(4))
	require.Equal(t, "#3 ab", m.text(`SELECT name||' '||(contact->>'note') FROM marketplace_orders WHERE company_id=$1 AND remote_id='3'`, m.company))

	change := func(id int64, hours int, number string, with object) {
		require.Equal(t, http.StatusAccepted, m.notice(m.connection, "orders/updated", number, m.shop.change(id, time.Duration(hours)*time.Hour, with)))
		m.work()
	}
	change(1, 1, "e", object{"line_items": []object{item(11, 555, 2)}, "current_total_price": "200000.00"})
	require.Equal(t, "PROBLEM made", m.state(1))
	change(1, 2, "f", object{"line_items": []object{item(11, 555, 3)}, "current_total_price": "300000.00"})
	require.Equal(t, "IMPORTED made", m.state(1))
	require.Empty(t, m.problem(1))
	change(2, 1, "g", object{"line_items": []object{item(12, 555, 2)}, "current_total_price": "200000.00"})
	require.Equal(t, "IMPORTED made", m.state(2))
}
