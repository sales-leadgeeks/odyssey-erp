//go:build integration

package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/app"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/dhl"
	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/distribution"
	"github.com/odyssey-erp/odyssey-erp/internal/logistics"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/parcels"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// carrierStandIn is a DHL Express with the paths and fields of the MyDHL API, on this machine.
type carrierStandIn struct {
	mu        sync.Mutex
	shipments map[string]object // by number, as they were asked for
	events    map[string][]object
	pieces    map[string][]object // that are listed one by one
	pickups   map[string]string   // their state
	asked     []string
	known     bool // whether tracking finds a shipment by its reference
	// fault answers in the place of DHL; 0 loses the answer. after says that DHL has done it nevertheless.
	fault func(what string) (status int, after, happens bool)
	next  int
	price any
	while func(what string) // it is asked, before it answers
}

func (c *carrierStandIn) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if c.while != nil {
		c.while(r.Method + " " + strings.TrimPrefix(r.URL.Path, "/mydhlapi"))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/mydhlapi")
	what := r.Method + " " + path
	c.asked = append(c.asked, what)
	answer := func(status int, body any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}
	if user, secret, _ := r.BasicAuth(); user != "keykey" || secret != "goodsecret" {
		answer(401, object{"title": "Unauthorized", "detail": "Invalid credentials " + r.Header.Get("Authorization")})
		return
	}
	status, after, happens := 0, true, false
	if c.fault != nil {
		status, after, happens = c.fault(what)
	}
	done, body := http.StatusNotFound, object{"title": "Not found", "detail": "No data found"}
	if !happens || after {
		done, body = c.answer(r, path)
	}
	switch {
	case happens && status == 0:
		panic(http.ErrAbortHandler)
	case happens:
		answer(status, object{"title": "Bad request", "detail": "we do not want that"})
	default:
		answer(done, body)
	}
}

func (c *carrierStandIn) answer(r *http.Request, path string) (int, object) {
	sent := object{}
	text, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(text, &sent)
	parts := strings.Split(strings.Trim(path, "/"), "/")
	tracked := func(number string) object {
		found := object{"shipmentTrackingNumber": number, "status": "Success", "shipperReferences": c.shipments[number]["customerReferences"], "events": c.events[number], "pieces": c.pieces[number]}
		return found
	}
	missing := object{"title": "Not found", "detail": "No data found"}
	switch {
	case path == "/address-validate":
		return 200, object{}
	case path == "/shipments" && r.Method == http.MethodPost:
		c.next++
		number := fmt.Sprintf("%d%06d", 1000+c.next, c.next)
		c.shipments[number] = sent
		made := object{"shipmentTrackingNumber": number, "documents": []object{{"imageFormat": "PDF", "typeCode": "label", "content": base64.StdEncoding.EncodeToString([]byte("%PDF label " + number))}},
			"shipmentCharges": []object{{"currencyType": "BILLC", "priceCurrency": "IDR", "price": c.price}}}
		if sent["pickup"].(object)["isRequested"] == true {
			c.pickups["PRG"+number] = "waits"
			made["dispatchConfirmationNumber"] = "PRG" + number
		}
		return 201, made
	case path == "/pickups" && r.Method == http.MethodPost:
		c.next++
		number := fmt.Sprint("PRG-LATER-", c.next)
		c.pickups[number] = "waits"
		return 201, object{"dispatchConfirmationNumbers": []string{number}}
	case parts[0] == "pickups" && r.Method == http.MethodDelete:
		if c.pickups[parts[1]] == "" {
			return 404, missing
		}
		c.pickups[parts[1]] = "cancelled by " + r.URL.Query().Get("requestorName") + ": " + r.URL.Query().Get("reason")
		return 200, object{}
	case path == "/tracking":
		for number, one := range c.shipments {
			if c.known && one["customerReferences"].([]any)[0].(object)["value"] == r.URL.Query().Get("shipmentReference") {
				return 200, object{"shipments": []object{tracked(number)}}
			}
		}
	case parts[0] == "shipments" && len(parts) == 3 && c.events[parts[1]] != nil:
		return 200, object{"shipments": []object{tracked(parts[1])}}
	}
	return 404, missing
}

func (c *carrierStandIn) count(what string) (n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, asked := range c.asked {
		if asked == what {
			n++
		}
	}
	return n
}

// happens has something happen to a parcel, some time after noon of yesterday. DHL tells of it from the newest on.
func (c *carrierStandIn) happens(number string, after time.Duration, code, said string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at := shared.BusinessToday().AddDate(0, 0, -1).Add(12 * time.Hour).Add(after)
	c.events[number] = append([]object{{"date": at.Format(time.DateOnly), "time": at.Format(time.TimeOnly), "typeCode": code, "description": said, "serviceArea": []object{{"code": "BOO", "description": "Bogor-ID"}}}}, c.events[number]...)
}

// parcelSuite is a company whose loads DHL takes.
type parcelSuite struct {
	*loadSuite
	dhl        *carrierStandIn
	server     *httptest.Server
	boss       *sweepClient
	connection int64
	page       string
	news       *outbox.Dispatcher
	worker     *parcels.Worker
	systemUser int64
}

func newParcelSuite(t *testing.T) *parcelSuite {
	there := &carrierStandIn{shipments: map[string]object{}, events: map[string][]object{}, pieces: map[string][]object{}, pickups: map[string]string{}, price: 125000.5}
	server := httptest.NewUnstartedServer(there)
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	server.StartTLS()
	t.Cleanup(server.Close)
	client := providerClient
	providerClient = func(bool) *http.Client { return server.Client() }
	t.Cleanup(func() { providerClient = client })
	p := &parcelSuite{loadSuite: newLoadSuite(t), dhl: there, server: server}
	p.exec(`UPDATE customers SET phone='0251555010' WHERE id=$1`, p.shop)
	p.user("boss", p.company, shared.PermOrgEdit, shared.PermOrgView)
	p.boss = p.signIn("boss")
	p.boss.tell("/settings/integrations", url.Values{"provider": {"dhl"}, "name": {"DHL"}, "secret": {p.secret("goodsecret")}})
	p.connection = p.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, p.company)
	p.page = fmt.Sprintf("/settings/integrations/%d", p.connection)
	p.boss.tell(p.page+"/status", url.Values{"status": {"healthy"}})
	t.Cleanup(func() { p.exec(`UPDATE carrier_settings SET book=FALSE,follow=FALSE WHERE company_id=$1`, p.company) })
	p.systemUser = p.id(`INSERT INTO users(email,password_hash,name) VALUES($1,'!','Worker') RETURNING id`, p.email("worker"))

	vault, err := shared.NewVault()
	require.NoError(t, err)
	logger := slog.New(slog.DiscardHandler)
	registry := connectors.NewRegistry()
	registry.Register("dhl", dhl.NewAdapter(logger, connectors.ProviderOptions{Vault: vault, HTTPClient: server.Client(), RetryPolicy: connectors.RetryPolicy{BaseDelay: time.Millisecond}}))
	p.news = outbox.NewDispatcher(p.pool, outbox.NewRepository(p.pool), logger)
	loads := distribution.NewLoads(p.pool, distribution.NewTransfers(p.pool, nil, nil), app.LoadDeliveries{Orders: deliveryorders.NewService(deliveryorders.NewRepository(p.pool))}, app.LoadTrips{Transport: logistics.NewTransport(p.pool)})
	p.worker = parcels.NewWorker(p.pool, connectors.NewService(connectors.NewRepository(p.pool), vault, registry), loads, p.systemUser, logger)
	p.worker.Register(p.news)
	return p
}

func (p *parcelSuite) secret(secret string) string {
	return `{"api_key":"keykey","api_secret":"` + secret + `","account_number":"550000001","base_url":"` + p.server.URL + `/mydhlapi","webhook_secret":"whsec"}`
}

// lets sets the switches.
func (p *parcelSuite) lets(on ...string) string {
	p.t.Helper()
	form := url.Values{"carrier_id": {fmt.Sprint(p.carrier)}, "product_domestic": {"N"}, "product_abroad": {"P"}}
	for _, one := range on {
		form.Set(one, "on")
	}
	p.boss.quiet()
	_, said := p.boss.tell(p.page+"/carrier", form)
	return messages(said)
}

// given is a load that the carrier takes.
func (p *parcelSuite) given(documents ...string) int64 {
	p.t.Helper()
	load := p.load(documents...)
	require.Contains(p.t, p.does("loader", load, "carrier", "carrier_id", fmt.Sprint(p.carrier)), "The carrier was saved")
	return load
}

// book fills in the form for the first place of a load that is left, and returns what the next page says.
func (p *parcelSuite) book(load int64, change ...string) string {
	p.t.Helper()
	page := p.fetch("loader", loadAt(load))
	at := strings.Index(page, loadAt(load)+"/parcels/new?stop=")
	require.Positive(p.t, at, "there is nothing to book")
	to, _, _ := strings.Cut(page[at:], `"`)
	form, found := formTo(p.t, p.fetch("loader", strings.ReplaceAll(to, "&amp;", "&")), loadAt(load)+"/parcels")
	require.True(p.t, found)
	for _, fields := range [][]string{{"from_phone", "0215550100", "from_city", "Jakarta", "from_postal", "12190", "from_address", "Jl. Gudang 1", "ready", tomorrow("09:00"), "content", "Susu", "weight_0", "2.5", "length_0", "30", "width_0", "20", "height_0", "10"}, change} {
		for i := 0; i < len(fields); i += 2 {
			if fields[i] != "pickup" { // which is not ticked
				require.Contains(p.t, form, fields[i])
			}
			form.Set(fields[i], fields[i+1])
		}
	}
	_, said := p.people["loader"].tell(loadAt(load)+"/parcels", form)
	return messages(said)
}

func (p *parcelSuite) see(c *sweepClient, path string) string {
	p.t.Helper()
	c.quiet()
	w := c.do(http.MethodGet, path, nil, nil)
	require.Equal(p.t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

func tomorrow(at string) string {
	return shared.BusinessToday().AddDate(0, 0, 1).Format(time.DateOnly) + "T" + at
}

// run is a run of the worker, when everything that waits is due.
func (p *parcelSuite) run() {
	p.t.Helper()
	p.exec(`UPDATE carrier_bookings SET next_look_at=NOW()-INTERVAL '1 second',record_after=NOW()-INTERVAL '1 second' WHERE company_id=$1`, p.company)
	p.exec(`UPDATE carrier_settings SET paused_until=NULL WHERE company_id=$1`, p.company)
	require.NoError(p.t, p.worker.Run(p.t.Context()))
}

// last is the newest booking of the company, and its state is that with the state of the pickup and how it goes.
func (p *parcelSuite) last() int64 {
	return p.id(`SELECT MAX(id) FROM carrier_bookings WHERE company_id=$1`, p.company)
}

func (p *parcelSuite) state(booking int64) string {
	return p.text(`SELECT TRIM(CONCAT_WS(' ',state,NULLIF(pickup,''),NULLIF(standing,''))) FROM carrier_bookings WHERE id=$1`, booking)
}

func (p *parcelSuite) number(booking int64) string {
	return p.text(`SELECT tracking_number FROM carrier_bookings WHERE id=$1`, booking)
}

// press presses a button for a booking on the page of its load.
func (p *parcelSuite) press(load, booking int64, step string, change ...string) string {
	p.t.Helper()
	return messages(p.trips.fill("loader", loadAt(load), fmt.Sprintf("%s/parcels/%d/%s", loadAt(load), booking, step), change...))
}

func (p *parcelSuite) order(label string) string {
	_, number, _ := strings.Cut(label, " ")
	return p.text(`SELECT status::text||' '||COALESCE(tracking_number,'') FROM delivery_orders WHERE company_id=$1 AND doc_number=$2`, p.company, number)
}

// TestParcelsOfALoadToTheCustomer: from the switch to the arrival, with the numbers where people look for them.
func TestParcelsOfALoadToTheCustomer(t *testing.T) {
	p := newParcelSuite(t)
	first, second := p.sold(p.shop, 2, p.milk), p.sold(p.stall, 1, p.milk)
	load := p.given(first, second)

	require.NotContains(t, p.fetch("loader", loadAt(load)), "/parcels/new", "both switches are off")
	_, said := p.people["loader"].tell(loadAt(load)+"/parcels", url.Values{"stop": {"1"}})
	require.Contains(t, messages(said), "cannot be booked now")
	require.Contains(t, p.lets("book", "follow"), "Saved")
	require.NotContains(t, p.fetch("watcher", loadAt(load)), "/parcels/new")
	require.Equal(t, http.StatusForbidden, p.people["watcher"].do(http.MethodGet, loadAt(load)+"/parcels/new?stop=1", nil, nil).Code)

	// The form knows the receiver, and says what is missing.
	form := p.fetch("loader", loadAt(load)+"/parcels/new?stop=1")
	for _, known := range []string{"Toko Satu", "0251555010", "Jl. Melati 1", "16111", `name="weight_0" inputmode="decimal" maxlength="9" aria-label="Berat (kg) / Weight (kg)" value="4"`} {
		require.Contains(t, form, known)
	}
	require.Contains(t, p.book(load, "weight_0", "0"), "Parcels of row 1")
	require.Contains(t, p.book(load, "to_phone", ""), "Receiver: fill in")
	require.Contains(t, p.book(load, "from_postal", "121"), "five digits")
	require.Contains(t, p.book(load, "to_country", "Indonesia"), "two letters", "which are not those of India")
	require.Contains(t, p.book(load, "ready", "2020-01-01T09:00"), "between now and ten days")
	require.Contains(t, p.book(load, "pickup", "on", "close", "08:00"), "until what time")
	require.Zero(t, p.id(`SELECT COUNT(*) FROM carrier_bookings WHERE company_id=$1`, p.company))

	require.Contains(t, p.book(load, "count_1", "2", "weight_1", "1", "length_1", "10", "width_1", "10", "height_1", "10", "pickup", "on"), "asked within a minute")
	one := p.last()
	require.Equal(t, "WAITING WAITING", p.state(one))
	require.Zero(t, p.dhl.count("POST /shipments"), "people ask nobody")
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "has not answered this booking yet")
	p.run()
	require.Equal(t, "BOOKED BOOKED", p.state(one))
	p.run()
	require.Equal(t, 1, p.dhl.count("POST /shipments"))
	sent := p.dhl.shipments[p.number(one)]
	require.Len(t, sent["content"].(object)["packages"], 3)
	require.Equal(t, "Toko Satu", sent["customerDetails"].(object)["receiverDetails"].(object)["contactInformation"].(object)["companyName"])
	require.Equal(t, p.text(`SELECT reference FROM carrier_bookings WHERE id=$1`, one), sent["customerReferences"].([]any)[0].(object)["value"])

	// The label, also for who only looks, and the price for who may see freight.
	label := fmt.Sprintf("%s/parcels/%d/papers/label", loadAt(load), one)
	require.Contains(t, p.fetch("watcher", loadAt(load)), label)
	paper := p.people["watcher"].do(http.MethodGet, label, nil, nil)
	require.Equal(t, "application/pdf %PDF label "+p.number(one), paper.Header().Get("Content-Type")+" "+paper.Body.String())
	require.Equal(t, http.StatusNotFound, p.people["watcher"].do(http.MethodGet, strings.Replace(label, "/label", "/invoice", 1), nil, nil).Code)
	require.Equal(t, http.StatusNotFound, p.people["watcher"].do(http.MethodGet, strings.Replace(label, fmt.Sprint("/loads/", load), "/loads/"+fmt.Sprint(p.given(p.sold(p.shop, 1, p.milk))), 1), nil, nil).Code, "of another load")
	require.NotContains(t, p.fetch("watcher", loadAt(load)), "125.000,50")
	require.Contains(t, p.fetch("payer", loadAt(load)), "125.000,50")

	// The other place has a booking of its own, and remembers who sends.
	require.Contains(t, p.fetch("loader", loadAt(load)+"/parcels/new?stop=2"), "Jl. Gudang 1")
	require.Contains(t, p.book(load, "to_address", "Jl. Raya 2", "to_postal", "17111", "to_phone", "0215550102"), "asked within a minute")
	two := p.last()
	p.run()
	require.NotEqual(t, p.number(one), p.number(two))
	require.NotContains(t, p.fetch("loader", loadAt(load)), "/parcels/new")

	// What is booked stays on the load.
	require.Contains(t, p.does("loader", load, p.part(load, first, "remove")), "cancel this booking")
	require.Contains(t, p.does("loader", load, "carrier", "carrier_id", ""), "cancel this booking")
	require.Contains(t, p.does("loader", load, "cancel", "reason", "x"), "cancel this booking")

	// Each delivery leaves with its number.
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "The load has left")
	require.Equal(t, "IN_TRANSIT "+p.number(one), p.order(first))
	require.Equal(t, "IN_TRANSIT "+p.number(two), p.order(second))

	// It is recorded once, for its own delivery, when all has got there.
	p.exec(`UPDATE loads SET actual_dispatch_at=NOW()-INTERVAL '3 days' WHERE id=$1`, load)
	p.exec(`UPDATE delivery_orders SET created_at=NOW()-INTERVAL '4 days',confirmed_at=NOW()-INTERVAL '3 days' WHERE company_id=$1`, p.company)
	p.dhl.happens(p.number(one), 0, "PU", "Shipment picked up")
	p.run()
	require.Equal(t, "BOOKED BOOKED MOVING", p.state(one))
	require.Contains(t, p.fetch("watcher", loadAt(load)), "Shipment picked up")
	p.dhl.happens(p.number(one), 2*time.Hour, "OK", "Delivered")
	there := object{"events": []object{{"typeCode": "OK"}}}
	for _, listed := range [][]object{nil, {there}, {there, {"events": []object{{"typeCode": "PU"}}}, {"events": []object{}}}} {
		p.dhl.pieces[p.number(one)] = listed
		p.run()
		require.Equal(t, "BOOKED BOOKED MOVING", p.state(one), "one of three: %v", listed)
		require.Equal(t, "IN_TRANSIT "+p.number(one), p.order(first))
	}
	require.Contains(t, p.fetch("watcher", loadAt(load)), "1/3")
	p.dhl.pieces[p.number(one)] = []object{there, there, there}
	p.run()
	p.run()
	require.Equal(t, "DELIVERED "+p.number(one), p.order(first))
	require.Equal(t, "IN_TRANSIT "+p.number(two), p.order(second))
	require.Equal(t, shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)+" 14:00", p.text(`SELECT TO_CHAR(o.delivered_at AT TIME ZONE 'Asia/Jakarta','YYYY-MM-DD HH24:MI') FROM delivery_orders o WHERE o.company_id=$1 AND o.tracking_number=$2`, p.company, p.number(one)))
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='load' AND entity_id=$2::bigint::text AND action='distribution.load_arrived' AND actor_id=$3`, p.company, load, p.systemUser))
	before := p.dhl.count("GET /shipments/" + p.number(one) + "/tracking")
	p.run()
	require.Equal(t, before, p.dhl.count("GET /shipments/"+p.number(one)+"/tracking"), "nothing more happens to it")

	// With the switch off nobody asks.
	require.Contains(t, p.lets("book"), "Saved")
	asked := len(p.dhl.asked)
	p.run()
	require.Len(t, p.dhl.asked, asked)
}

// TestABookingWithoutAnAnswerIsNotMadeTwice, whatever the answer was that did not come and whoever presses what.
func TestABookingWithoutAnAnswerIsNotMadeTwice(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book", "follow")
	lose := func(status int, after bool) func(string) (int, bool, bool) {
		return func(what string) (int, bool, bool) { return status, after, what == "POST /shipments" }
	}
	for name, fault := range map[string]func(string) (int, bool, bool){"lost": lose(0, true), "broken": lose(500, true), "away": lose(503, false)} {
		p.dhl.fault, p.dhl.known = fault, false
		load := p.given(p.sold(p.shop, 1, p.milk))
		p.book(load)
		booking, before := p.last(), p.dhl.count("POST /shipments")
		for range 3 {
			p.run()
		}
		require.Equal(t, "UNCLEAR", p.state(booking), name)
		require.Equal(t, before+1, p.dhl.count("POST /shipments"), name)
		page := p.fetch("loader", loadAt(load))
		require.Contains(t, page, "is not known whether it has taken this booking", name)
		require.NotContains(t, page, "/parcels/new", "%s: nobody books it again", name)
		require.Contains(t, p.does("dispatcher", load, "dispatch"), "has not answered this booking yet", name)
		require.Contains(t, p.see(p.boss, p.page), p.text(`SELECT reference FROM carrier_bookings WHERE id=$1`, booking), name)
		p.dhl.fault = nil
		if name == "away" { // DHL has never got it, and only somebody who looks there can say so
			p.dhl.known = true
			p.run()
			require.Equal(t, "UNCLEAR", p.state(booking))
			require.Contains(t, p.press(load, booking, "found", "number", "123"), "ten digits")
			require.Contains(t, p.press(load, booking, "missing"), "can be booked again")
			require.Equal(t, "REFUSED", p.state(booking))
			require.Contains(t, p.fetch("loader", fmt.Sprintf("%s/parcels/new?stop=1&again=%d", loadAt(load), booking)), "Jl. Gudang 1")
			p.book(load)
			p.run()
			require.Equal(t, "BOOKED", p.state(p.last()))
			require.Equal(t, before+2, p.dhl.count("POST /shipments"))
			continue
		}
		p.dhl.known = true // it takes DHL some time
		p.run()
		require.Equal(t, "BOOKED", p.state(booking), name)
		require.Equal(t, p.number(booking), p.text(`SELECT tracking_number FROM load_documents WHERE load_id=$1`, load), name)
		require.Contains(t, p.fetch("loader", loadAt(load)), "Its label is on the site of the carrier", name)
	}

	// It has taken it, for a price that nobody can store.
	load := p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	p.dhl.price = 1e30
	p.run()
	require.Equal(t, "BOOKED", p.state(p.last()))

	// The program stops while it asks: that is the same. So is a second worker at the same moment.
	load = p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	booking, before := p.last(), p.dhl.count("POST /shipments")
	p.exec(`UPDATE carrier_bookings SET state='ASKING',asked_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, booking)
	p.dhl.known = false
	p.run()
	require.Equal(t, "ASKING", p.state(booking), "it may still be asking")
	p.exec(`UPDATE carrier_bookings SET asked_at=NOW()-INTERVAL '5 minutes' WHERE id=$1`, booking)
	p.run()
	require.Equal(t, "UNCLEAR", p.state(booking))
	require.Equal(t, before, p.dhl.count("POST /shipments"))
	require.Contains(t, p.press(load, booking, "found", "number", "1234567890"), "Noted")
	require.Equal(t, "BOOKED 1234567890", p.state(booking)+" "+p.number(booking))

	load = p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	booking = p.last()
	work := func() { _ = p.worker.Run(t.Context()) }
	p.queue(`SELECT 1 FROM carrier_bookings WHERE id=$1 FOR UPDATE`, booking, work, work) // both have it on their list
	require.Equal(t, "BOOKED", p.state(booking))
	require.Equal(t, before+1, p.dhl.count("POST /shipments"))

	// Two people send the form for the same place.
	load = p.given(p.sold(p.shop, 1, p.milk))
	form, found := formTo(t, p.fetch("loader", loadAt(load)+"/parcels/new?stop=1"), loadAt(load)+"/parcels")
	require.True(t, found)
	for name, value := range map[string]string{"from_phone": "1", "from_city": "Jakarta", "from_postal": "12190", "from_address": "Jl. Gudang 1", "ready": tomorrow("09:00"), "content": "Susu", "length_0": "1", "width_0": "1", "height_0": "1"} {
		form.Set(name, value)
	}
	again := url.Values{}
	for name, values := range form {
		again[name] = values
	}
	again.Set("once", "another page")
	p.trips.together("loader", `SELECT 1 FROM loads WHERE id=$1 FOR UPDATE`, load, map[string]url.Values{loadAt(load) + "/parcels": form, loadAt(load) + "/parcels?": again})
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM carrier_bookings WHERE load_id=$1`, load))
}

// TestTheNumberOfOtherParcels: whoever enters a wrong number does not complete a delivery with the parcels of somebody else.
func TestTheNumberOfOtherParcels(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book", "follow")
	first := p.given(p.sold(p.shop, 1, p.milk))
	p.book(first)
	p.run()
	other := p.last()
	p.dhl.fault = func(what string) (int, bool, bool) { return 503, false, what == "POST /shipments" }
	label := p.sold(p.shop, 1, p.milk)
	load := p.given(label)
	p.book(load)
	p.run()
	booking := p.last()
	p.dhl.fault = nil
	require.Equal(t, "UNCLEAR", p.state(booking))
	require.Contains(t, p.press(load, booking, "found", "number", p.number(other)), "that of another booking")
	require.Equal(t, "UNCLEAR", p.state(booking))

	// One that somebody has made on the site of DHL.
	const theirs, silent, ours = "5555555555", "6666666666", "7777777777"
	reference := p.text(`SELECT reference FROM carrier_bookings WHERE id=$1`, booking)
	refer := func(number string, references ...object) {
		p.dhl.shipments[number] = object{"customerReferences": references}
		p.dhl.happens(number, time.Hour, "OK", "Delivered")
	}
	refer(theirs, object{"value": "SALES-7", "typeCode": "CU"})
	refer(silent)
	refer(ours, object{"value": "SALES-7"}, object{"value": reference, "typeCode": "CU"})
	require.Contains(t, p.press(load, booking, "found", "number", theirs), "Noted")
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "The load has left")
	require.Equal(t, "IN_TRANSIT "+theirs, p.order(label))
	p.run()
	p.run()
	require.Equal(t, "IN_TRANSIT "+theirs, p.order(label))
	require.Equal(t, "BOOKED", p.state(booking))
	page := p.fetch("loader", loadAt(load))
	require.Contains(t, page, "is that of other parcels")
	require.NotContains(t, page, "Bogor-ID", "what happens to them is nobody's business here")
	require.Contains(t, p.see(p.boss, p.page), reference)

	// DHL names no reference: that is shown, and people record it.
	require.Contains(t, p.press(load, booking, "found", "number", silent), "Noted")
	require.Equal(t, "IN_TRANSIT "+silent, p.order(label), "the customer looks for this one")
	p.run()
	require.Equal(t, "BOOKED DELIVERED", p.state(booking))
	require.Equal(t, "IN_TRANSIT "+silent, p.order(label))
	page = p.fetch("loader", loadAt(load))
	require.Contains(t, page, "names no reference")
	require.Contains(t, page, "Bogor-ID")

	require.Contains(t, p.press(load, booking, "found", "number", ours), "Noted")
	p.run()
	require.Equal(t, "DELIVERED "+ours, p.order(label))
	require.NotContains(t, p.fetch("loader", loadAt(load)), "Correct the tracking number")

	// A number that DHL itself has given is not called wrong.
	label = p.sold(p.shop, 1, p.milk)
	load = p.given(label)
	p.book(load)
	p.run()
	number := p.number(p.last())
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "The load has left")
	was := p.dhl.shipments[number]["customerReferences"]
	refer(number, object{"value": "SALES-7"})
	p.run()
	page = p.fetch("loader", loadAt(load))
	require.Contains(t, page, "The carrier itself gave the number "+number)
	require.NotContains(t, page, "is that of other parcels")
	require.NotContains(t, page, "Correct the tracking number")
	require.Equal(t, "IN_TRANSIT "+number, p.order(label))
	p.dhl.shipments[number]["customerReferences"] = was
	p.run()
	require.Equal(t, "DELIVERED "+number, p.order(label))
}

// TestGoodsThatAreCancelledAreNotBooked: between the form and the worker.
func TestGoodsThatAreCancelledAreNotBooked(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book")
	stop := func(label string) {
		t.Helper()
		_, number, _ := strings.Cut(label, " ")
		order := p.id(`SELECT id FROM delivery_orders WHERE company_id=$1 AND doc_number=$2`, p.company, number)
		p.seller.tell(fmt.Sprintf("/delivery/orders/%d/cancel", order), url.Values{"cancellation_reason": {"pelanggan mundur"}})
		require.Contains(t, p.order(label), "CANCELLED")
	}
	gone, stays := p.sold(p.shop, 1, p.milk), p.sold(p.shop, 1, p.milk)
	load := p.given(gone, stays)
	p.book(load, "pickup", "on")
	booking := p.last()
	stop(gone)
	p.run()
	require.Equal(t, "CANCELLED CANCELLED", p.state(booking))
	require.Zero(t, p.dhl.count("POST /shipments"))
	_, number, _ := strings.Cut(gone, " ")
	page := p.fetch("loader", loadAt(load))
	require.Contains(t, page, number+" does not wait to be sent any more")
	require.Contains(t, page, "Booking cancelled")
	require.Contains(t, page, "/parcels/new?stop=1", "the other one can still go")
	p.book(load)
	p.run()
	booking = p.last()
	require.Equal(t, "BOOKED", p.state(booking))

	// Nor does a courier come for them.
	p.press(load, booking, "pickup", "ready", tomorrow("10:00"), "close", "15:00")
	stop(stays)
	p.run()
	require.Equal(t, "BOOKED CANCELLED", p.state(booking))
	require.Zero(t, p.dhl.count("POST /pickups"))
}

// TestWhatTheCarrierDidNotHaveTurnsUp: somebody has looked too early. Then there are two shipments, and somebody has to know.
func TestWhatTheCarrierDidNotHaveTurnsUp(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book")
	lost := func() (load, booking int64) {
		t.Helper()
		p.dhl.known = false
		p.dhl.fault = func(what string) (int, bool, bool) { return 0, true, what == "POST /shipments" }
		load = p.given(p.sold(p.shop, 1, p.milk))
		p.book(load, "pickup", "on")
		booking = p.last()
		p.run()
		p.dhl.fault = nil
		require.Contains(t, p.press(load, booking, "missing"), "can be booked again")
		p.run()
		require.Equal(t, "REFUSED", p.state(booking))
		return load, booking
	}
	load, booking := lost()
	p.book(load)
	p.run()
	again := p.last()
	require.Equal(t, "BOOKED", p.state(again))
	p.dhl.known = true
	p.run()
	require.Equal(t, "REFUSED", p.state(booking))
	page := p.fetch("loader", loadAt(load))
	require.Contains(t, page, "there are two shipments and maybe two couriers")
	require.Contains(t, page, p.number(booking))
	require.Contains(t, p.see(p.boss, p.page), p.text(`SELECT reference FROM carrier_bookings WHERE id=$1`, booking))
	asked := p.dhl.count("GET /tracking")
	p.run()
	require.Equal(t, asked, p.dhl.count("GET /tracking"), "it is found")

	// Use the first, once the second is out of the way, and as long as DHL carries the load.
	require.Contains(t, p.press(load, booking, "take-up"), "were booked again")
	p.press(load, again, "cancel", "reason", "dua kiriman")
	tiki := p.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) VALUES($1,'TIKI','TIKI',$2,$2) RETURNING id`, p.company, p.systemUser)
	require.Contains(t, p.does("loader", load, "carrier", "carrier_id", fmt.Sprint(tiki)), "The carrier was saved")
	require.Contains(t, p.press(load, booking, "take-up"), "Somebody else carries this load now")
	require.Equal(t, "REFUSED", p.state(booking))
	require.Contains(t, p.does("loader", load, "carrier", "carrier_id", fmt.Sprint(p.carrier)), "The carrier was saved")
	require.Contains(t, p.press(load, booking, "take-up"), "It is used")
	require.Equal(t, "BOOKED UNCLEAR", p.state(booking), "and its courier has to be looked up")
	require.Equal(t, p.number(booking), p.text(`SELECT tracking_number FROM load_documents WHERE load_id=$1`, load))

	// Or keep the second, and settle the first there.
	load, booking = lost()
	p.dhl.known = true
	p.lets() // it is looked for also with the switches off
	p.run()
	require.Contains(t, p.press(load, booking, "settled"), "Noted")
	require.NotContains(t, p.fetch("loader", loadAt(load)), "two shipments")
	require.NotContains(t, p.see(p.boss, p.page), p.text(`SELECT reference FROM carrier_bookings WHERE id=$1`, booking))

	// After a week nobody looks any more.
	p.lets("book")
	_, booking = lost()
	p.exec(`UPDATE carrier_bookings SET asked_at=NOW()-INTERVAL '8 days',missing_at=NOW()-INTERVAL '8 days' WHERE id=$1`, booking)
	asked = p.dhl.count("GET /tracking")
	p.run()
	require.Equal(t, asked, p.dhl.count("GET /tracking"))
}

// TestSomebodyIsFasterThanTheAnswer: while DHL is asked for a booking that is not clear, somebody says that it does not have it,
// and books again. The answer is about what the booking is by then.
func TestSomebodyIsFasterThanTheAnswer(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book")
	p.dhl.fault = func(what string) (int, bool, bool) { return 0, true, what == "POST /shipments" }
	load := p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	booking := p.last()
	p.run()
	require.Equal(t, "UNCLEAR", p.state(booking))
	p.dhl.fault, p.dhl.known = nil, true

	asked, answer, done := make(chan struct{}), make(chan struct{}), make(chan error)
	p.dhl.while = func(what string) {
		if what == "GET /tracking" {
			asked <- struct{}{}
			<-answer
		}
	}
	p.exec(`UPDATE carrier_bookings SET next_look_at=NOW()-INTERVAL '1 second' WHERE id=$1`, booking)
	p.exec(`UPDATE carrier_settings SET paused_until=NULL WHERE company_id=$1`, p.company)
	go func() { done <- p.worker.Run(t.Context()) }()
	<-asked
	require.Contains(t, p.press(load, booking, "missing"), "can be booked again")
	require.Contains(t, p.book(load), "asked within a minute")
	close(answer)
	require.NoError(t, <-done)
	p.dhl.while = nil
	require.Equal(t, "REFUSED", p.state(booking))
	require.Contains(t, p.fetch("loader", loadAt(load)), "there are two shipments")
	p.run()
	require.Equal(t, "BOOKED", p.state(p.last()))
	require.Equal(t, p.number(p.last()), p.text(`SELECT tracking_number FROM load_documents WHERE load_id=$1`, load), "that of the second")
	require.Equal(t, http.StatusOK, p.boss.do(http.MethodGet, p.page, nil, nil).Code)
	require.Contains(t, p.press(load, booking, "take-up"), "were booked again")
}

// TestWhatTheCarrierRefusesOrDoesNotHear: a refusal frees the goods, and an outage only delays.
func TestWhatTheCarrierRefusesOrDoesNotHear(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book")
	load := p.given(p.sold(p.shop, 1, p.milk))
	p.dhl.fault = func(string) (int, bool, bool) { return 422, false, true }
	p.book(load, "pickup", "on")
	p.run()
	require.Equal(t, "REFUSED", p.state(p.last()))
	page := p.fetch("loader", loadAt(load))
	require.Contains(t, page, "DHL answered 422: Bad request; we do not want that")
	require.Zero(t, p.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND meta::text LIKE '%do not want%'`, p.company), "the history stays, and DHL may quote the receiver")
	require.Contains(t, page, fmt.Sprintf("/parcels/new?stop=1&amp;again=%d", p.last()))
	p.dhl.fault = nil

	// The secret is wrong: DHL has done nothing, and the booking goes when it is right.
	p.exec(`UPDATE carrier_settings SET paused_until=NULL WHERE connection_id=$1`, p.connection)
	good := p.text(`SELECT secret_ref FROM connector_connections WHERE id=$1`, p.connection)
	p.boss.tell(p.page+"/secret", url.Values{"secret": {p.secret("wrongsecret")}, "anyway": {"on"}})
	p.book(load)
	booking := p.last()
	p.run()
	p.run()
	require.Equal(t, "WAITING", p.state(booking))
	shown := p.see(p.boss, p.page)
	require.Contains(t, shown, "DHL does not let us in")
	require.NotContains(t, shown, base64.StdEncoding.EncodeToString([]byte("keykey:wrongsecret")))
	require.NotContains(t, shown, "wrongsecret")
	require.NoError(t, p.worker.Run(t.Context()))
	asked := len(p.dhl.asked)
	require.NoError(t, p.worker.Run(t.Context()))
	require.Len(t, p.dhl.asked, asked, "it is left alone for a while")
	p.exec(`UPDATE connector_connections SET secret_ref=$2 WHERE id=$1`, p.connection, good)
	p.run()
	require.Equal(t, "BOOKED", p.state(booking))
	require.Contains(t, p.text(`SELECT 'trouble:'||trouble FROM carrier_settings WHERE connection_id=$1`, p.connection), "trouble:")

	// DHL is away altogether.
	load = p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	booking = p.last()
	p.server.Close()
	p.run()
	require.Equal(t, "WAITING", p.state(booking), "it was never sent")
	require.Contains(t, p.fetch("loader", loadAt(load)), "was not reached yet")
	require.Contains(t, p.press(load, booking, "cancel", "reason", "diantar sendiri"), "is cancelled")
	require.Equal(t, "CANCELLED", p.state(booking))
	require.Contains(t, p.does("loader", load, "carrier", "carrier_id", ""), "The carrier was saved")
}

// TestPickupsAndCancelling: a courier is asked for and sent away, with the booking or by itself.
func TestPickupsAndCancelling(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book", "follow")
	load := p.given(p.sold(p.shop, 1, p.milk))
	p.book(load, "pickup", "on")
	p.run()
	booking := p.last()
	pickup := "PRG" + p.number(booking)
	require.Equal(t, "waits", p.dhl.pickups[pickup])
	require.Contains(t, p.press(load, booking, "pickup/cancel", "reason", "belum siap"), "cancelled within a minute")
	p.dhl.fault = func(what string) (int, bool, bool) { return 503, false, strings.HasPrefix(what, "DELETE") }
	p.run()
	require.Equal(t, "BOOKED CANCELLING", p.state(booking), "it is said until DHL has heard it")
	p.dhl.fault = nil
	p.run()
	require.Equal(t, "BOOKED CANCELLED", p.state(booking))
	require.Contains(t, p.dhl.pickups[pickup], "belum siap")

	// Another one later. Its answer is lost, so it is asked for once.
	p.dhl.fault = func(what string) (int, bool, bool) { return 0, true, what == "POST /pickups" }
	require.Contains(t, p.press(load, booking, "pickup", "ready", tomorrow("18:00"), "close", "17:00"), "until what time")
	require.Contains(t, p.press(load, booking, "pickup", "ready", tomorrow("10:00"), "close", "15:00", "place", "Gudang belakang"), "asked for within a minute")
	p.run()
	p.run()
	require.Equal(t, "BOOKED UNCLEAR", p.state(booking))
	require.Equal(t, 1, p.dhl.count("POST /pickups"))
	require.NotContains(t, p.fetch("loader", loadAt(load)), fmt.Sprintf("/parcels/%d/cancel", booking), "first it has to be clear")
	require.Contains(t, p.press(load, booking, "pickup/missing"), "can be asked for again")
	p.dhl.fault = nil
	p.press(load, booking, "pickup", "ready", tomorrow("10:00"), "close", "15:00")
	p.run()
	require.Equal(t, "BOOKED BOOKED", p.state(booking))
	pickup = p.text(`SELECT pickup_number FROM carrier_bookings WHERE id=$1`, booking)

	// Cancelling the booking sends the courier away, too, and frees the goods. DHL refuses once: he may still come.
	require.Contains(t, p.press(load, booking, "cancel", "reason", "pelanggan mundur"), "do not use its label")
	page := p.fetch("loader", loadAt(load))
	require.NotContains(t, page, "/papers/label")
	require.Contains(t, page, "/parcels/new?stop=1")
	p.dhl.fault = func(what string) (int, bool, bool) { return 400, false, strings.HasPrefix(what, "DELETE") }
	p.run()
	require.Equal(t, "CANCELLED BOOKED", p.state(booking))
	require.Contains(t, p.see(p.boss, p.page), p.text(`SELECT reference FROM carrier_bookings WHERE id=$1`, booking))
	p.dhl.fault = nil
	p.press(load, booking, "pickup/cancel", "reason", "pelanggan mundur")
	p.run()
	require.Equal(t, "CANCELLED CANCELLED", p.state(booking))
	require.Contains(t, p.dhl.pickups[pickup], "pelanggan mundur")
	require.Empty(t, p.text(`SELECT tracking_number FROM load_documents WHERE load_id=$1`, load))

	// He has taken them nevertheless, which is seen.
	p.dhl.happens(p.number(booking), 0, "PU", "Shipment picked up")
	p.run()
	require.Contains(t, p.fetch("watcher", loadAt(load)), "although they were cancelled here")
}

// TestNewsOfParcelsInAnyOrder: whatever comes first, twice or late, the load says in the end what DHL says.
func TestNewsOfParcelsInAnyOrder(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book", "follow")
	label := p.sold(p.shop, 1, p.milk)
	load := p.given(label)
	p.book(load)
	p.run()
	booking := p.last()
	number := p.number(booking)
	state := func() string { return p.how(load) }

	// It got there before anybody has sent the load off here.
	p.dhl.happens(number, 5*time.Hour, "OK", "Delivered")
	p.run()
	require.Equal(t, "PLANNED: DELIVERY WAITING", state())
	require.Contains(t, p.fetch("watcher", loadAt(load)), "was not sent off here yet")
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "The load has left")
	p.run()
	require.Equal(t, "DELIVERED: DELIVERY ARRIVED", state())
	require.Empty(t, p.text(`SELECT trouble FROM carrier_bookings WHERE id=$1`, booking))

	// Nobody was there, it is tried again, and older news come late.
	label = p.sold(p.shop, 1, p.milk)
	load = p.given(label)
	p.book(load)
	p.run()
	booking = p.last()
	number = p.number(booking)
	p.does("dispatcher", load, "dispatch")
	p.exec(`UPDATE loads SET actual_dispatch_at=NOW()-INTERVAL '3 days' WHERE id=$1`, load)
	p.exec(`UPDATE delivery_orders SET created_at=NOW()-INTERVAL '4 days',confirmed_at=NOW()-INTERVAL '3 days' WHERE company_id=$1`, p.company)
	reason := func() string { return p.text(`SELECT reason FROM load_documents WHERE load_id=$1`, load) }
	p.dhl.happens(number, 3*time.Hour, "NH", "Recipient not home")
	p.run()
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT", state())
	require.Equal(t, "DHL "+number+": Recipient not home", reason())
	require.Contains(t, p.fetch("watcher", "/distribution/loads?status=FAILED"), p.text(`SELECT load_number FROM loads WHERE id=$1`, load))
	p.dhl.happens(number, time.Hour, "PU", "Shipment picked up")
	p.run()
	require.Equal(t, "BOOKED FAILED", p.state(booking), "that was before")
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND entity='load' AND entity_id=$2::bigint::text AND action='distribution.load_failed'`, p.company, load))
	p.dhl.happens(number, 4*time.Hour, "WC", "With delivery courier")
	p.run()
	require.Equal(t, "BOOKED MOVING", p.state(booking))
	p.dhl.happens(number, 6*time.Hour, "OK", "Delivered")
	p.dhl.happens(number, 5*time.Hour, "AR", "Arrived")
	p.run()
	require.Equal(t, "DELIVERED: DELIVERY ARRIVED", state())
	require.Empty(t, reason())
	require.Regexp(t, `(?s)Delivered.*Arrived.*With delivery courier.*Recipient not home.*picked up`, p.fetch("watcher", loadAt(load)), "the newest first")

	// It comes back, which people have to receive. A transfer that got there, too.
	load = p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	p.run()
	number = p.number(p.last())
	p.does("dispatcher", load, "dispatch")
	p.dhl.happens(number, time.Hour, "RT", "Returned to shipper")
	p.run()
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT", state())
	require.Contains(t, reason(), "Returned to shipper")

	load = p.given(p.moved("MILK", "1"))
	require.Contains(t, p.book(load, "to_address", "Jl. Cabang 1", "to_city", "Bandung", "to_postal", "40111", "to_phone", "022555010"), "asked within a minute")
	p.run()
	number = p.number(p.last())
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "The load has left")
	p.dhl.happens(number, time.Hour, "OK", "Delivered")
	p.run()
	require.Equal(t, "IN_TRANSIT: TRANSFER IN_TRANSIT", state())
	require.Empty(t, p.text(`SELECT trouble FROM carrier_bookings WHERE id=$1`, p.last()), "that is as it should be")
}

// TestNoticesOfACarrierOnlyMakeUsAsk: nothing in them is believed, and one with a wrong signature is not even that.
func TestNoticesOfACarrierOnlyMakeUsAsk(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book", "follow")
	load := p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	p.run()
	booking := p.last()
	number := p.number(booking)
	p.does("dispatcher", load, "dispatch")
	notice := func(connection int64, secret, about string) int {
		body := `{"shipment":{"id":"` + about + `","status":{"statusCode":"delivered"}},"at":"` + fmt.Sprint(time.Now().UnixNano()) + `"}`
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		r := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/webhooks/connectors/%d/%d", p.company, connection), strings.NewReader(body))
		p.peer++
		r.RemoteAddr = fmt.Sprintf("10.8.0.%d:4000", p.peer&255)
		r.Header.Set("X-DHL-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		w := httptest.NewRecorder()
		p.router.ServeHTTP(w, r)
		require.NoError(t, p.news.ProcessPending(t.Context(), 1000))
		return w.Code
	}
	due := func() bool {
		return p.id(`SELECT COUNT(*) FROM carrier_bookings WHERE id=$1 AND next_look_at<=NOW()`, booking) == 1
	}
	require.False(t, due())
	require.Equal(t, http.StatusUnauthorized, notice(p.connection, "wrong", number))
	require.False(t, due())
	require.Equal(t, http.StatusAccepted, notice(p.connection, "whsec", "9999999999"))
	require.False(t, due(), "about other parcels")
	require.Equal(t, http.StatusAccepted, notice(p.connection, "whsec", number))
	require.True(t, due())
	require.NoError(t, p.worker.Run(t.Context()))
	require.Equal(t, "BOOKED", p.state(booking), "DHL itself knows nothing of a delivery")
	require.Equal(t, "IN_TRANSIT: DELIVERY IN_TRANSIT", p.how(load))
	require.Equal(t, http.StatusBadRequest, notice(p.connection, "whsec", "x"))
}

// TestParcelsAbroadAndTheirPrice: customs are told of the goods, and the price is proposed for a freight charge, which only
// somebody makes.
func TestParcelsAbroadAndTheirPrice(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book")
	p.exec(`UPDATE customers SET country='SG',postal_code='049213',city='Singapore' WHERE id=$1`, p.shop)
	load := p.given(p.sold(p.shop, 2, p.milk))
	p.exec(`UPDATE sales_order_lines SET quantity=3,unit_price=10,discount_percent=33.33,discount_amount=10 WHERE sales_order_id=(SELECT MAX(sales_order_id) FROM delivery_orders WHERE company_id=$1)`, p.company)
	require.Contains(t, p.book(load, "net_0", ""), "fill in the net weight")
	require.Contains(t, p.book(load, "origin", "Indonesia"), "country where the goods were made")
	require.Contains(t, p.book(load, "hs_0", "0401.20"), "asked within a minute")
	p.run()
	sent := p.dhl.shipments[p.number(p.last())]
	require.Equal(t, "P", sent["productCode"])
	content := sent["content"].(object)
	require.Equal(t, true, content["isCustomsDeclarable"])
	line := content["exportDeclaration"].(object)["lineItems"].([]any)[0].(object)
	require.Equal(t, "MILK"+p.suffix+" 2 4 0401.20", strings.Join([]string{line["description"].(string), fmt.Sprint(line["quantity"].(object)["value"]), fmt.Sprint(line["weight"].(object)["netValue"]), line["commodityCodes"].([]any)[0].(object)["value"].(string)}, " "))

	require.NotContains(t, p.fetch("payer", loadAt(load)), "Write down as a freight charge", "a charge is for a load that has left")
	require.Contains(t, p.does("dispatcher", load, "dispatch"), "The load has left")
	require.Equal(t, "6.67 13.34", fmt.Sprint(line["price"], " ", content["declaredValue"]), "what the customer pays, and the lines come to what is declared")
	require.Zero(t, p.id(`SELECT COUNT(*) FROM freight_charges WHERE company_id=$1`, p.company))
	page := p.fetch("payer", loadAt(load))
	at := strings.Index(page, "/logistics/freight/new?") // the first one is that with the price
	require.Positive(t, at)
	to, _, _ := strings.Cut(page[at:], `"`)
	form, found := formTo(t, p.fetch("payer", strings.ReplaceAll(to, "&amp;", "&")), "/logistics/freight/new")
	require.True(t, found)
	require.Equal(t, "BILL EXPENSE 125000.50 IDR DHL "+p.number(p.last()), strings.Join([]string{form.Get("source"), form.Get("purpose"), form.Get("amount"), form.Get("currency"), form.Get("notes")}, " "))
	p.people["payer"].tell("/logistics/freight/new", form)
	require.Equal(t, "CALCULATED 125000.50 "+fmt.Sprint(load), p.text(`SELECT status||' '||ROUND(freight_total,2)||' '||load_id FROM freight_charges WHERE company_id=$1`, p.company))

	require.NotContains(t, p.fetch("payer", loadAt(load)), "Write down as a freight charge", "it is written down")
	p.exec(`UPDATE freight_charges SET status='CANCELLED' WHERE company_id=$1`, p.company)
	require.Contains(t, p.fetch("payer", loadAt(load)), "Write down as a freight charge")

	require.Contains(t, p.lets("book"), "Saved")
	load = p.given(p.moved("MILK", "1"))
	require.Contains(t, p.book(load, "to_country", "SG", "to_address", "1 Raffles", "to_city", "Singapore", "to_phone", "65"), "Only deliveries of sales")
}

// TestBookingsOfACompanyAreItsOwn, those of the release profiles that have no page for them included.
func TestBookingsOfACompanyAreItsOwn(t *testing.T) {
	p := newParcelSuite(t)
	p.lets("book", "follow")
	load := p.given(p.sold(p.shop, 1, p.milk))
	p.book(load)
	p.run()
	booking := p.last()
	elsewhere, _, _ := p.httpSuite.company("B")
	_, stranger := p.everything("stranger", elsewhere)
	theirs := p.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'dhl','shipping','DHL','x','healthy') RETURNING id`, elsewhere)
	for _, path := range []string{"/new?stop=1", fmt.Sprintf("/%d/papers/label", booking)} {
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, stranger.do(http.MethodGet, loadAt(load)+"/parcels"+path, nil, nil).Code, path)
	}
	for _, path := range []string{"", fmt.Sprintf("/%d/cancel", booking), fmt.Sprintf("/%d/pickup", booking), fmt.Sprintf("/%d/missing", booking)} {
		require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, stranger.do(http.MethodPost, loadAt(load)+"/parcels"+path, url.Values{"reason": {"x"}, "stop": {"1"}}, nil).Code, path)
	}
	require.Equal(t, "BOOKED", p.state(booking))
	// Nor can they have a carrier of somebody else, and we no second connection for ours.
	_, said := stranger.tell(fmt.Sprintf("/settings/integrations/%d/carrier", theirs), url.Values{"carrier_id": {fmt.Sprint(p.carrier)}, "book": {"on"}, "product_domestic": {"N"}, "product_abroad": {"P"}})
	require.NotContains(t, messages(said), "Saved")
	require.Zero(t, p.id(`SELECT COUNT(*) FROM carrier_settings WHERE connection_id=$1`, theirs))
	free := p.id(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) VALUES($1,'TIKI','TIKI',$2,$2) RETURNING id`, p.company, p.systemUser)
	require.Error(t, parcels.NewSettings(p.pool).Save(t.Context(), elsewhere, p.systemUser, theirs, url.Values{"carrier_id": {fmt.Sprint(free)}, "book": {"on"}, "product_domestic": {"N"}, "product_abroad": {"P"}}), "also behind the check of the address")
	second := p.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'dhl','shipping','DHL 2','x','healthy') RETURNING id`, p.company)
	_, said = p.boss.tell(fmt.Sprintf("/settings/integrations/%d/carrier", second), url.Values{"carrier_id": {fmt.Sprint(p.carrier)}, "book": {"on"}, "product_domestic": {"N"}, "product_abroad": {"P"}})
	require.Contains(t, messages(said), "through another connection already")

	// While the carrier comes for parcels, the company cannot put its loads away.
	_, said = p.boss.tell("/settings/modules", url.Values{"module": {"logistics"}, "on": {"false"}})
	require.Contains(t, messages(said), "booked with a carrier")

	// Who gets it is forgotten some time after it is over, with the label.
	p.press(load, booking, "cancel", "reason", "x")
	p.run()
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM carrier_bookings WHERE id=$1 AND asked ? 'receiver'`, booking))
	p.exec(`UPDATE carrier_bookings SET updated_at=NOW()-INTERVAL '91 days',booked_at=NOW()-INTERVAL '91 days' WHERE id=$1`, booking)
	require.NoError(t, p.worker.Run(t.Context()))
	require.Zero(t, p.id(`SELECT COUNT(*) FROM carrier_bookings WHERE id=$1 AND asked ? 'receiver'`, booking))
	require.Zero(t, p.id(`SELECT COUNT(*) FROM carrier_papers WHERE booking_id=$1`, booking))
	for _, state := range []string{"REFUSED", "UNCLEAR"} { // DHL may have quoted them
		load = p.given(p.sold(p.shop, 1, p.milk))
		p.book(load)
		p.exec(`UPDATE carrier_bookings SET state=$2,asked_at=NOW()-INTERVAL '91 days',updated_at=NOW()-INTERVAL '91 days',trouble='Toko Satu',pickup_trouble='Toko Satu' WHERE id=$1`, p.last(), state)
		require.NoError(t, p.worker.Run(t.Context()))
		require.NotContains(t, p.text(`SELECT b::text FROM carrier_bookings b WHERE id=$1`, p.last()), "Toko Satu", state)
	}
}

// TestCarriersAreAskedByFullOnly: the other profiles have no page for it.
func TestCarriersAreAskedByFullOnly(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, _, _ := f.company("A")
			_, everybody := f.everything("everybody", company)
			connection := f.id(`INSERT INTO connector_connections(company_id,provider,type,name,secret_ref,status) VALUES($1,'dhl','shipping','DHL','x','healthy') RETURNING id`, company)
			for _, path := range []string{"/distribution/loads/1/parcels", "/distribution/loads/1/parcels/1/cancel", fmt.Sprintf("/settings/integrations/%d/carrier", connection), fmt.Sprintf("/webhooks/connectors/%d/%d", company, connection)} {
				require.Equal(t, http.StatusNotFound, everybody.do(http.MethodPost, path, nil, nil).Code, path)
			}
			require.NotContains(t, everybody.do(http.MethodGet, fmt.Sprintf("/settings/integrations/%d", connection), nil, nil).Body.String(), "Loads can be booked")
		})
	}
}
