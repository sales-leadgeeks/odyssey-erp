package shopify_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/shopify"
)

func TestShopifyAdapter_VerifyCallbackSignature(t *testing.T) {
	secret := "shopify-app-secret"
	payload := []byte(`{"id":12345,"name":"#1001"}`)
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(payload)
	signature := base64.StdEncoding.EncodeToString(mac.Sum(nil))
	credentials := `{"shop_url":"http://shop.invalid","access_token":"token","app_secret":"shopify-app-secret"}`
	adapter := shopify.NewAdapter(slog.Default(), connectors.ProviderOptions{DevelopmentMode: true})
	conn := &connectors.Connection{SecretRef: credentials}
	if err := adapter.VerifyCallbackSignature(context.Background(), conn, map[string]string{"X-Shopify-Hmac-Sha256": signature}, payload); err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if err := adapter.VerifyCallbackSignature(context.Background(), conn, map[string]string{"X-Shopify-Hmac-Sha256": "invalid_signature"}, payload); err == nil {
		t.Fatal("invalid signature accepted")
	}
	if err := adapter.VerifyCallbackSignature(context.Background(), conn, nil, payload); err == nil {
		t.Fatal("missing signature accepted")
	}
}

// asked is a request to the stand-in for a shop.
type asked struct{ method, path, body string }

type answer struct {
	status int
	body   string
	header http.Header
	err    error
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// shop answers one after the other, the last one again and again.
func shop(t *testing.T, answers ...answer) (*shopify.Adapter, *connectors.Connection, *[]asked) {
	t.Helper()
	var requests []asked
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "token", req.Header.Get("X-Shopify-Access-Token"))
		body, _ := io.ReadAll(req.Body)
		requests = append(requests, asked{req.Method, strings.TrimPrefix(req.URL.RequestURI(), "/admin/api/2026-07"), string(body)})
		now := answers[min(len(requests), len(answers))-1]
		if now.err != nil {
			return nil, now.err
		}
		header := now.header
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: now.status, Header: header, Body: io.NopCloser(strings.NewReader(now.body)), Request: req}, nil
	})
	adapter := shopify.NewAdapter(slog.New(slog.DiscardHandler), connectors.ProviderOptions{HTTPClient: &http.Client{Transport: transport}, AllowPlaintextCredentials: true, RetryPolicy: connectors.RetryPolicy{BaseDelay: time.Millisecond}})
	return adapter, &connectors.Connection{ID: 1, CompanyID: 100, SecretRef: `{"shop_url":"https://shop.invalid/","access_token":"token","app_secret":"secret"}`}, &requests
}

func TestShopifyAdapter_ValidateConnection(t *testing.T) {
	adapter, conn, _ := shop(t, answer{status: 200, body: `{}`})
	require.NoError(t, adapter.ValidateConnection(t.Context(), conn))
	require.Error(t, adapter.ValidateConnection(t.Context(), &connectors.Connection{}))
	health, err := adapter.CheckHealth(t.Context(), conn)
	require.NoError(t, err)
	require.Equal(t, connectors.StatusHealthy, health)
	adapter, conn, _ = shop(t, answer{status: 401, body: `{"errors":"[API] Invalid API key or access token"}`})
	_, err = adapter.CheckHealth(t.Context(), conn)
	require.ErrorIs(t, err, connectors.ErrShopShut)
}

// TestARefusedCallIsNoSuccess: an answer that is not of the 200s is an error, a refusal only if the shop has definitely
// not done it, and what is not safe to repeat is asked for once.
func TestARefusedCallIsNoSuccess(t *testing.T) {
	lost := errors.New("connection reset by peer")
	parcel := connectors.ShopParcel{Items: []connectors.ShopWaiting{{Group: "7", Item: "8", Quantity: 1}}}
	for _, tc := range []struct {
		name                      string
		answers                   []answer
		stock, ship               int // how often it was asked for
		refused, lacks, shut, off bool
	}{
		{name: "done", answers: []answer{{status: 201, body: `{}`}}, stock: 1, ship: 1},
		{name: "refused", answers: []answer{{status: 422, body: `{"errors":"no"}`}}, stock: 1, ship: 1, refused: true},
		{name: "not there", answers: []answer{{status: 404, body: `{"errors":"Not Found"}`}}, stock: 1, ship: 1, refused: true, lacks: true},
		{name: "not let in", answers: []answer{{status: 401}}, stock: 1, ship: 1, refused: true, shut: true},
		{name: "shop closed", answers: []answer{{status: 402}}, stock: 1, ship: 1, refused: true, shut: true},
		{name: "broken", answers: []answer{{status: 502}}, stock: 3, ship: 1, off: true},
		{name: "silent", answers: []answer{{err: lost}}, stock: 3, ship: 1, off: true},
		{name: "a moment later it works", answers: []answer{{status: 429, header: http.Header{"Retry-After": {"0.01"}}}, {status: 200, body: `{}`}}, stock: 2, ship: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, do := range []struct {
				ask  func(a *shopify.Adapter, conn *connectors.Connection) error
				want int
			}{
				{func(a *shopify.Adapter, conn *connectors.Connection) error {
					return a.SetStock(t.Context(), conn, "5", "6", 4)
				}, tc.stock},
				{func(a *shopify.Adapter, conn *connectors.Connection) error { return a.Ship(t.Context(), conn, parcel) }, tc.ship},
			} {
				adapter, conn, requests := shop(t, tc.answers...)
				err := do.ask(adapter, conn)
				require.Len(t, *requests, do.want)
				require.Equal(t, tc.refused, errors.Is(err, connectors.ErrRefused))
				require.Equal(t, tc.lacks, errors.Is(err, connectors.ErrShopLacks))
				require.Equal(t, tc.shut, errors.Is(err, connectors.ErrShopShut))
				require.Equal(t, tc.refused || tc.off, err != nil)
			}
		})
	}
}

// TestAShopThatIsBusyIsLeftAlone: for as long as it says.
func TestAShopThatIsBusyIsLeftAlone(t *testing.T) {
	adapter, conn, requests := shop(t, answer{status: 429, header: http.Header{"Retry-After": {"45.0"}}})
	err := adapter.SetStock(t.Context(), conn, "5", "6", 4)
	var busy connectors.TooBusy
	require.ErrorAs(t, err, &busy)
	require.Equal(t, 45*time.Second, busy.For)
	require.NotErrorIs(t, err, connectors.ErrRefused)
	require.Len(t, *requests, 1)
	adapter, conn, requests = shop(t, answer{status: 429, header: http.Header{"Retry-After": {"0.001"}}})
	require.ErrorAs(t, adapter.SetStock(t.Context(), conn, "5", "6", 4), &busy)
	require.Len(t, *requests, 5, "not for ever")
}

// TestWhatTheShopIsAsked: paths and fields are those of the library of Shopify.
func TestWhatTheShopIsAsked(t *testing.T) {
	adapter, conn, requests := shop(t, answer{status: 200, body: `{"variant":{"id":555,"inventory_item_id":808950810}}`})
	item, err := adapter.StockItem(t.Context(), conn, "555")
	require.NoError(t, err)
	require.Equal(t, "808950810", item)
	require.Equal(t, asked{"GET", "/variants/555.json?fields=id%2Cinventory_item_id", ""}, (*requests)[0])
	require.NoError(t, adapter.SetStock(t.Context(), conn, "905684977", item, 7))
	require.Equal(t, "/inventory_levels/set.json", (*requests)[1].path)
	require.JSONEq(t, `{"location_id":905684977,"inventory_item_id":808950810,"available":7}`, (*requests)[1].body)
	require.NoError(t, adapter.Ship(t.Context(), conn, connectors.ShopParcel{TrackingNumber: "JNE1", TellCustomer: true, Items: []connectors.ShopWaiting{{Group: "7", Item: "8", Quantity: 2}, {Group: "7", Item: "9", Quantity: 1}, {Group: "10", Item: "11", Quantity: 3}}}))
	require.Equal(t, "/fulfillments.json", (*requests)[2].path)
	require.JSONEq(t, `{"fulfillment":{"notify_customer":true,"tracking_info":{"number":"JNE1"},"line_items_by_fulfillment_order":[
		{"fulfillment_order_id":7,"fulfillment_order_line_items":[{"id":8,"quantity":2},{"id":9,"quantity":1}]},
		{"fulfillment_order_id":10,"fulfillment_order_line_items":[{"id":11,"quantity":3}]}]}}`, (*requests)[2].body)
	// What somebody typed as a number of the shop goes nowhere else.
	_, err = adapter.StockItem(t.Context(), conn, "../orders/1")
	require.ErrorIs(t, err, connectors.ErrRefused)
	require.Len(t, *requests, 3)
}

func TestShipmentsOfAnOrder(t *testing.T) {
	adapter, conn, requests := shop(t,
		answer{status: 200, body: `{"fulfillment_orders":[
			{"id":1,"status":"closed","assigned_location_id":5,"line_items":[{"id":10,"line_item_id":100,"quantity":2,"fulfillable_quantity":2}]},
			{"id":2,"status":"open","assigned_location_id":5,"supported_actions":["create_fulfillment","hold"],"line_items":[{"id":20,"line_item_id":100,"quantity":3,"fulfillable_quantity":1},{"id":21,"line_item_id":101,"quantity":1,"fulfillable_quantity":0}]},
			{"id":3,"status":"on_hold","assigned_location_id":6,"line_items":[{"id":30,"line_item_id":102,"quantity":1,"fulfillable_quantity":1}]}]}`},
		answer{status: 200, body: `{"fulfillments":[{"status":"success","line_items":[{"id":100,"quantity":2},{"id":101,"quantity":1}]},{"status":"cancelled","line_items":[{"id":100,"quantity":5}]}]}`})
	found, err := adapter.Shipments(t.Context(), conn, "450789469")
	require.NoError(t, err)
	require.Equal(t, connectors.ShopShipments{Shipped: map[string]int64{"100": 2, "101": 1}, Held: true, Waiting: []connectors.ShopWaiting{{Group: "2", Item: "20", LocationID: "5", LineID: "100", Quantity: 1}}}, found)
	require.Equal(t, "/orders/450789469/fulfillment_orders.json", (*requests)[0].path)
	require.Equal(t, "/orders/450789469/fulfillments.json?limit=250", (*requests)[1].path)
}

// TestNoticesBecomeNews: every notice brings the whole order; that of money given back is asked for it.
func TestNoticesBecomeNews(t *testing.T) {
	const order = `{"id":820982911946154508,"name":"#9999","created_at":"2026-08-09T10:00:00Z","updated_at":"2026-08-09T11:00:00+01:00","total_price":"10.00","total_tax":null,"cancelled_at":null}`
	adapter, conn, requests := shop(t, answer{status: 200, body: `{"order":` + order + `}`})
	for topic, want := range map[string]string{"orders/create": "ecommerce.order.created", "orders/updated": "ecommerce.order.updated", "orders/cancelled": "ecommerce.order.cancelled", "refunds/create": "ecommerce.order.updated"} {
		payload := []byte(order)
		if topic == "refunds/create" {
			payload = []byte(`{"id":509562969,"order_id":820982911946154508,"transactions":[]}`)
		}
		events, err := adapter.TranslateWebhook(t.Context(), conn, map[string]string{"X-Shopify-Topic": topic, "X-Shopify-Webhook-Id": "webhook-123"}, payload)
		require.NoError(t, err, topic)
		require.Len(t, events, 1, topic)
		require.Equal(t, want, events[0].EventType)
		require.Equal(t, "shopify_order_820982911946154508", events[0].CorrelationID)
		require.Equal(t, "webhook-123", events[0].CausationID)
		require.EqualValues(t, 100, events[0].CompanyID)
		require.Equal(t, "2026-08-09T10:00:00Z", events[0].EventTime.Format(time.RFC3339))
		require.JSONEq(t, order, string(events[0].Payload))
	}
	require.Equal(t, []asked{{"GET", "/orders/820982911946154508.json", ""}}, *requests)
	translate := func(adapter *shopify.Adapter, topic, id, payload string) ([]*connectors.CanonicalEvent, error) {
		return adapter.TranslateWebhook(t.Context(), conn, map[string]string{"X-Shopify-Topic": topic, "X-Shopify-Webhook-Id": id}, []byte(payload))
	}
	events, err := translate(adapter, "products/update", "1", `{}`)
	require.NoError(t, err)
	require.Empty(t, events)
	for _, bad := range [][3]string{{"", "1", order}, {"orders/create", "", order}, {"orders/create", "1", `{"name":"x"}`}, {"orders/create", "1", `[]`}, {"orders/create", "1", strings.Replace(order, `"10.00"`, `"1/3"`, 1)}, {"refunds/create", "1", `{}`}} {
		_, err := translate(adapter, bad[0], bad[1], bad[2])
		require.Error(t, err, bad)
		require.NotErrorIs(t, err, connectors.ErrProviderFailed)
	}
	// The shop is asked to send it again if it does not answer, and an order that is gone is no news.
	adapter, _, _ = shop(t, answer{status: 503})
	_, err = translate(adapter, "refunds/create", "1", `{"order_id":1}`)
	require.ErrorIs(t, err, connectors.ErrProviderFailed)
	adapter, _, _ = shop(t, answer{status: 404})
	events, err = translate(adapter, "refunds/create", "1", `{"order_id":1}`)
	require.NoError(t, err)
	require.Empty(t, events)
}

// TestReadingAnOrder: with the field names of the library, and null where Shopify writes null.
func TestReadingAnOrder(t *testing.T) {
	adapter := shopify.NewAdapter(slog.New(slog.DiscardHandler))
	order, err := adapter.ReadOrder([]byte(`{"id":1,"name":"#1","email":"a@b.example","created_at":"2026-08-09T10:00:00+07:00","updated_at":"2026-08-10T10:00:00+07:00","cancelled_at":"2026-08-11T10:00:00+07:00","test":true,
		"currency":"idr","total_price":"300.00","current_total_price":"180.50","total_tax":0.5,"current_total_tax":null,"taxes_included":true,"fulfillment_status":"partial","financial_status":"partially_paid","customer":{"id":9,"first_name":"Sari","last_name":"Dewi"},
		"shipping_address":{"first_name":"Budi","last_name":null,"address1":"Jl. Mawar 1","city":"Bandung","province":"Jawa Barat","zip":"40111","country":"Indonesia","phone":"0812"},"note":"tolong cepat",
		"line_items":[{"id":11,"variant_id":21,"title":"Kaos","name":"Kaos - Merah","quantity":3,"current_quantity":2,"fulfillable_quantity":1,"price":"100.00","discount_allocations":[{"amount":"5.00"},{"amount":"2.50"}],"tax_lines":[{"rate":0.11,"price":"1.10"},{"rate":0.01,"price":"0.00"}]},{"id":12,"variant_id":null,"title":"Bungkus","quantity":1,"price":"0"}],
		"shipping_lines":[{"id":31,"title":"JNE","price":"10.00","discounted_price":"4.00","tax_lines":[]}],
		"refunds":[{"transactions":[{"kind":"refund","status":"success","amount":"50.00"},{"kind":"refund","status":"failure","amount":"9.00"},{"kind":"void","status":"success","amount":"1.00"}]},{"transactions":[{"kind":"refund","status":"success","amount":"0.5"}]}]}`))
	require.NoError(t, err)
	require.Equal(t, &connectors.ShopContact{Name: "Budi", Email: "a@b.example", Phone: "0812", Note: "tolong cepat", Address: "Jl. Mawar 1, Bandung, Jawa Barat 40111, Indonesia"}, order.Contact)
	require.NotNil(t, order.CancelledAt)
	text, err := json.Marshal(order)
	require.NoError(t, err)
	for _, personal := range []string{"Budi", "Sari", "a@b.example", "0812", "Mawar", "cepat"} {
		require.NotContains(t, string(text), personal, "who has ordered is kept apart")
	}
	require.JSONEq(t, `{"id":"1","name":"#1","ordered_at":"2026-08-09T03:00:00Z","updated_at":"2026-08-10T03:00:00Z","cancelled_at":"2026-08-11T10:00:00+07:00","test":true,"currency":"IDR","total":"180.50","tax":"0.50","taxes_included":true,"customer_id":"9","given_back":"50.50","partly_shipped":true,"unpaid":true,
		"lines":[{"id":"11","variant_id":"21","title":"Kaos - Merah","ordered":3,"quantity":2,"open":1,"price":"100.00","discount":"7.50","taxes":[{"rate":"0.11","amount":"1.10"}]},{"id":"12","title":"Bungkus","ordered":1,"quantity":1,"open":1,"price":"0.00","discount":"0.00"}],
		"shipping":[{"id":"31","title":"JNE","ordered":1,"quantity":1,"open":0,"price":"10.00","discount":"6.00"}]}`, string(text))
}

func TestShopifyAdapter_HasNoCommands(t *testing.T) {
	adapter, conn, requests := shop(t, answer{status: 200})
	err := adapter.ExecuteCommand(t.Context(), conn, &connectors.OutboxCommand{CommandType: "ecommerce.order.sync", Payload: []byte(`{}`)})
	require.ErrorIs(t, err, connectors.ErrUnsupportedOperation)
	require.ErrorIs(t, err, connectors.ErrRefused)
	require.Empty(t, *requests)
}

// TestRatesAreRounded: a shop that divides writes as many digits as it has.
func TestRatesAreRounded(t *testing.T) {
	adapter := shopify.NewAdapter(slog.New(slog.DiscardHandler))
	for written, want := range map[string]string{"0.11": "0.11", `"0.0833333333333333"`: "0.0833333333", "0.10999999999999999": "0.11", "8.25e-2": "0.0825", "0": "0", "null": "0", "1": "1", "10": "10"} {
		order, err := adapter.ReadOrder([]byte(`{"id":1,"created_at":"2026-08-09T10:00:00+07:00","line_items":[{"id":1,"quantity":1,"price":"1","tax_lines":[{"rate":` + written + `,"price":"1.00"}]}]}`))
		require.NoError(t, err, written)
		require.Equal(t, []connectors.ShopTax{{Rate: want, Amount: "1.00"}}, order.Lines[0].Taxes, written)
	}
	for _, bad := range []string{`"a tenth"`, "1e999", "1e-100", `"1/3"`} {
		_, err := adapter.ReadOrder([]byte(`{"id":1,"created_at":"2026-08-09T10:00:00+07:00","line_items":[{"id":1,"quantity":1,"price":"1","tax_lines":[{"rate":` + bad + `,"price":"1.00"}]}]}`))
		require.ErrorContains(t, err, "is no rate", bad)
	}
}

// TestAllPlacesOfAShop: it gives them in parts. Where the next part is, only the known address is asked.
func TestAllPlacesOfAShop(t *testing.T) {
	adapter, conn, requests := shop(t,
		answer{status: 200, body: `{"locations":[{"id":1,"name":"A"},{"id":2,"name":"B","active":false}]}`, header: http.Header{"Link": {`<https://elsewhere.invalid/x?page_info=first&limit=250>; rel="previous", <https://elsewhere.invalid/x?limit=250&page_info=abc>; rel="next"`}}},
		answer{status: 200, body: `{"locations":[{"id":3,"name":"C","active":true}]}`, header: http.Header{"Link": {`<https://elsewhere.invalid/x?page_info=first>; rel="previous"`}}})
	places, err := adapter.Locations(t.Context(), conn)
	require.NoError(t, err)
	require.Equal(t, []connectors.ShopLocation{{ID: "1", Name: "A"}, {ID: "3", Name: "C"}}, places)
	require.Len(t, *requests, 2)
	for _, request := range *requests {
		require.Equal(t, "/locations.json", strings.SplitN(request.path, "?", 2)[0])
	}
}

func TestOneAddressForAShop(t *testing.T) {
	adapter := shopify.NewAdapter(slog.New(slog.DiscardHandler), connectors.ProviderOptions{AllowPlaintextCredentials: true})
	for _, url := range []string{"https://kaos.myshopify.com", "https://KAOS.myshopify.com/", "https://kaos.myshopify.com:443/admin"} {
		at, err := adapter.Address(&connectors.Connection{SecretRef: `{"shop_url":"` + url + `","access_token":"x"}`})
		require.NoError(t, err)
		require.Equal(t, "kaos.myshopify.com", at, url)
	}
}
