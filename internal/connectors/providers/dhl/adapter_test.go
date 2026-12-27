package dhl_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/dhl"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type object = map[string]any

// asked is a request that DHL got.
type asked struct {
	method, path, query string
	header              http.Header
	body                object
}

// open starts a DHL that answers everything in the same way, and returns the adapter, a connection to it and what it was asked.
func open(t *testing.T, status int, answer string) (*dhl.Adapter, *connectors.Connection, *[]asked) {
	t.Helper()
	got := new([]asked)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		one := asked{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, header: r.Header}
		text, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(text, &one.body)
		*got = append(*got, one)
		if status == 0 {
			panic(http.ErrAbortHandler) // the answer is lost
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	server.Config.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	t.Cleanup(server.Close)
	secret, err := json.Marshal(dhl.Credentials{APIKey: "keykey", APISecret: "secretsecret", AccountNumber: "550000001", BaseURL: server.URL + "/mydhlapi", WebhookSecret: "whsec"})
	require.NoError(t, err)
	return adapter(server.Client()), &connectors.Connection{ID: 4, CompanyID: 9, SecretRef: string(secret)}, got
}

func adapter(client *http.Client) *dhl.Adapter {
	return dhl.NewAdapter(slog.New(slog.DiscardHandler), connectors.ProviderOptions{HTTPClient: client, AllowPlaintextCredentials: true, RetryPolicy: connectors.RetryPolicy{BaseDelay: time.Millisecond}})
}

func booking() connectors.CarrierBooking {
	party := connectors.CarrierParty{Company: "PT Maju", Name: "Ayu", Phone: "0215550100", Address: "Jalan Jenderal Sudirman Kavling 52-53 Gedung Menara Maju Lantai 12", City: "Jakarta", Postal: "12190", Country: "ID"}
	to := party
	to.Email, to.Address = "budi@toko.example", "Jl. Melati 1"
	return connectors.CarrierBooking{Reference: "LD-1-7", Product: "N", Ready: time.Date(2026, 5, 4, 2, 30, 0, 0, time.UTC), Sender: party, Receiver: to, Content: "Kaos",
		Parcels: []connectors.CarrierParcel{{Count: 2, Weight: "1.5", Length: "30", Width: "20", Height: "10.5"}}}
}

func TestAShipmentIsBooked(t *testing.T) {
	a, conn, got := open(t, http.StatusCreated, `{"shipmentTrackingNumber":"1234567890","dispatchConfirmationNumber":"PRG260504001","documents":[{"imageFormat":"PDF","content":"`+base64.StdEncoding.EncodeToString([]byte("%PDF-1"))+`","typeCode":"label"}],
		"shipmentCharges":[{"currencyType":"PULCL","priceCurrency":"USD","price":9.1},{"currencyType":"BILLC","priceCurrency":"IDR","price":150000.5}]}`)
	b := booking()
	b.Pickup, b.Close, b.Place, b.Remark = true, "17:00", "Gudang", "Bel dua kali"
	answer, err := a.Book(t.Context(), conn, b)
	require.NoError(t, err)
	require.Equal(t, connectors.CarrierAnswer{Number: "1234567890", Pickup: "PRG260504001", Price: "150000.5", Currency: "IDR", Papers: []connectors.CarrierPaper{{Kind: "label", Format: "PDF", Content: []byte("%PDF-1")}}}, answer)
	require.Len(t, *got, 1)
	one := (*got)[0]
	require.Equal(t, "POST /mydhlapi/shipments", one.method+" "+one.path)
	require.Equal(t, "Basic "+base64.StdEncoding.EncodeToString([]byte("keykey:secretsecret")), one.header.Get("Authorization"))
	require.GreaterOrEqual(t, len(one.header.Get("Message-Reference")), 28)
	require.LessOrEqual(t, len(one.header.Get("Message-Reference")), 36)
	parcel := object{"weight": 1.5, "dimensions": object{"length": 30.0, "width": 20.0, "height": 10.5}}
	require.Equal(t, object{
		"plannedShippingDateAndTime": "2026-05-04T09:30:00GMT+07:00", "productCode": "N", "getRateEstimates": true,
		"pickup":             object{"isRequested": true, "closeTime": "17:00", "location": "Gudang", "specialInstructions": []any{object{"value": "Bel dua kali"}}},
		"accounts":           []any{object{"typeCode": "shipper", "number": "550000001"}},
		"customerReferences": []any{object{"value": "LD-1-7", "typeCode": "CU"}},
		"customerDetails": object{
			"shipperDetails": object{"postalAddress": object{"postalCode": "12190", "cityName": "Jakarta", "countryCode": "ID", "addressLine1": "Jalan Jenderal Sudirman Kavling 52-53 Gedung", "addressLine2": "Menara Maju Lantai 12"},
				"contactInformation": object{"companyName": "PT Maju", "fullName": "Ayu", "phone": "0215550100"}},
			"receiverDetails": object{"postalAddress": object{"postalCode": "12190", "cityName": "Jakarta", "countryCode": "ID", "addressLine1": "Jl. Melati 1"},
				"contactInformation": object{"companyName": "PT Maju", "fullName": "Ayu", "phone": "0215550100", "email": "budi@toko.example"}}},
		"outputImageProperties": object{"encodingFormat": "pdf", "imageOptions": []any{object{"typeCode": "label", "templateName": "ECOM26_84_A4_001"}}},
		"content":               object{"packages": []any{parcel, parcel}, "isCustomsDeclarable": false, "description": "Kaos", "unitOfMeasurement": "metric", "incoterm": "DAP"},
	}, one.body)
}

func TestCustomsAreToldOfWhatGoesAbroad(t *testing.T) {
	a, conn, got := open(t, http.StatusCreated, `{"shipmentTrackingNumber":"1234567890"}`)
	b := booking()
	b.Product, b.Receiver.Country, b.Terms, b.Currency, b.Origin, b.Invoice = "P", "SG", "DDP", "USD", "ID", "SJ-7"
	b.Goods = []connectors.CarrierGood{{Name: "Kaos", Code: "6109.10", Pieces: 3, Price: "4.104", Weight: "0.6"}, {Name: "Topi", Pieces: 1, Price: "2.05", Weight: "0.1"}}
	_, err := a.Book(t.Context(), conn, b)
	require.NoError(t, err)
	content := (*got)[0].body["content"].(object)
	require.Equal(t, "true 14.35 USD DDP", strings.Join([]string{map[any]string{true: "true"}[content["isCustomsDeclarable"]], jsonOf(content["declaredValue"]), content["declaredValueCurrency"].(string), content["incoterm"].(string)}, " "))
	declared := content["exportDeclaration"].(object)
	require.Equal(t, object{"number": "SJ-7", "date": "2026-05-04"}, declared["invoice"])
	require.Equal(t, object{"number": 1.0, "description": "Kaos", "price": 4.1, "quantity": object{"value": 3.0, "unitOfMeasurement": "PCS"}, "manufacturerCountry": "ID", "exportReasonType": "permanent",
		"weight": object{"netValue": 0.6, "grossValue": 0.6}, "commodityCodes": []any{object{"typeCode": "outbound", "value": "6109.10"}}}, declared["lineItems"].([]any)[0])

	b.Goods = nil
	_, err = a.Book(t.Context(), conn, b)
	require.ErrorIs(t, err, connectors.ErrRefused)
	require.Len(t, *got, 1)
}

func jsonOf(value any) string {
	text, _ := json.Marshal(value)
	return string(text)
}

// TestWhatAnErrorSays: only when DHL has certainly done nothing may it be asked again.
func TestWhatAnErrorSays(t *testing.T) {
	const nothing, refused, unclear = "nothing was done", "refused", "nobody knows"
	kind := func(err error) string {
		var busy connectors.TooBusy
		switch {
		case errors.Is(err, connectors.ErrNothingSent), errors.As(err, &busy):
			return nothing
		case errors.Is(err, connectors.ErrRefused):
			return refused
		}
		return unclear
	}
	problem := `{"title":"Bad request","detail":"Multiple problems found","message":"Bad request","additionalDetails":["#/content/packages/0/weight: too heavy"]}`
	for name, tc := range map[string]struct {
		status int
		answer string
		want   string
	}{
		"refused": {400, problem, refused}, "not valid": {422, problem, refused}, "no such path": {404, "", refused},
		"wrong secret": {401, `{"detail":"Invalid credentials"}`, nothing}, "forbidden": {403, "", nothing}, "too often": {429, "", nothing},
		"broken": {500, "", unclear}, "away": {503, "", unclear}, "too late": {504, "", unclear}, "timeout": {408, "", unclear}, "conflict": {409, "", unclear},
		"no answer": {0, "", unclear}, "moved": {302, "", unclear}, "no JSON": {201, "<html>", unclear}, "no number": {201, "{}", unclear}, "an odd number": {201, `{"shipmentTrackingNumber":"../7"}`, unclear},
	} {
		t.Run(name, func(t *testing.T) {
			a, conn, got := open(t, tc.status, tc.answer)
			_, err := a.Book(t.Context(), conn, booking())
			require.Error(t, err)
			require.Equal(t, tc.want, kind(err), err)
			require.Len(t, *got, 1, "a shipment is asked for once")
			if tc.answer == problem {
				require.Contains(t, err.Error(), "Bad request; Multiple problems found; #/content/packages/0/weight: too heavy")
			}
			_, err = a.Fetch(t.Context(), conn, "1234567890", booking())
			require.Equal(t, tc.want, kind(err), err)
			require.Len(t, *got, 2, "and so is a pickup")
		})
	}

	// DHL cannot be reached at all.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	secret := `{"api_key":"k","api_secret":"s","account_number":"1","base_url":"https://` + address + `"}`
	_, err = adapter(&http.Client{}).Book(t.Context(), &connectors.Connection{SecretRef: secret}, booking())
	require.Equal(t, nothing, kind(err), err)

	// Nor asked with a certificate of somebody else, or without a number of the account.
	_, conn, got := open(t, 201, "{}")
	_, err = adapter(&http.Client{}).Book(t.Context(), conn, booking())
	require.Equal(t, nothing, kind(err), err)
	_, err = adapter(&http.Client{}).Book(t.Context(), &connectors.Connection{SecretRef: `{"api_key":"k","api_secret":"s"}`}, booking())
	require.Equal(t, nothing, kind(err), err)
	require.Empty(t, *got)
}

func TestAPickupIsAskedForAndTakenBack(t *testing.T) {
	a, conn, got := open(t, http.StatusCreated, `{"dispatchConfirmationNumbers":["PRG1"]}`)
	b := booking()
	b.Close, b.Place = "17:00", "Gudang"
	number, err := a.Fetch(t.Context(), conn, "1234567890", b)
	require.NoError(t, err)
	require.Equal(t, "PRG1", number)
	one := (*got)[0]
	require.Equal(t, "POST /mydhlapi/pickups", one.method+" "+one.path)
	require.Equal(t, "2026-05-04T09:30:00GMT+07:00 17:00 Gudang", one.body["plannedPickupDateAndTime"].(string)+" "+one.body["closeTime"].(string)+" "+one.body["location"].(string))
	require.Equal(t, "1234567890", one.body["shipmentDetails"].([]any)[0].(object)["shipmentTrackingNumber"])

	require.NoError(t, a.DoNotFetch(t.Context(), conn, "PRG1", "Ayu", "belum siap"))
	require.Equal(t, "DELETE /mydhlapi/pickups/PRG1?reason=belum+siap&requestorName=Ayu", (*got)[1].method+" "+(*got)[1].path+"?"+(*got)[1].query)

	a, conn, _ = open(t, http.StatusNotFound, "")
	require.NoError(t, a.DoNotFetch(t.Context(), conn, "PRG1", "Ayu", "belum siap"), "nobody would come")
	a, conn, got = open(t, http.StatusServiceUnavailable, "")
	require.Error(t, a.DoNotFetch(t.Context(), conn, "PRG1", "Ayu", "belum siap"))
	require.Len(t, *got, 3, "that can be said again")
}

func TestWhatHasHappenedToAShipment(t *testing.T) {
	a, conn, got := open(t, 200, `{"shipments":[{"shipmentTrackingNumber":"1234567890","events":[
		{"date":"2026-05-05","time":"10:00:00","typeCode":"PU","description":"Shipment picked up","serviceArea":[{"code":"JKT","description":"Jakarta-ID"}]},
		{"date":"2026-05-06","time":"11:00:00","GMTOffset":"+08:00","typeCode":"ok","description":"Delivered","signedBy":"Budi"},{"date":"","time":"","typeCode":"??"}],
		"pieces":[{"events":[{"typeCode":"PU"},{"typeCode":"OK"}]},{"events":[{"typeCode":"PU"}]},{"events":[]}],"shipperReferences":[{"value":"LD-1-7","typeCode":"CU"}]}]}`)
	track, err := a.Track(t.Context(), conn, "1234567890")
	require.NoError(t, err)
	require.Equal(t, "GET /mydhlapi/shipments/1234567890/tracking?levelOfDetail=all", (*got)[0].method+" "+(*got)[0].path+"?"+(*got)[0].query)
	require.Equal(t, []int{3, 1}, []int{track.Pieces, track.Arrived}, "nothing is known of one")
	require.Equal(t, []string{"LD-1-7"}, track.References)
	require.Len(t, track.News, 2)
	require.Equal(t, "PU Shipment picked up Jakarta-ID", track.News[0].Code+" "+track.News[0].Said+" "+track.News[0].Place)
	require.True(t, track.News[0].At.Equal(time.Date(2026, 5, 5, 10, 0, 0, 0, shared.BusinessLocation)))
	require.Equal(t, "OK Budi 2026-05-06T03:00:00Z", track.News[1].Code+" "+track.News[1].SignedBy+" "+track.News[1].At.UTC().Format(time.RFC3339))

	a, conn, _ = open(t, 404, `{"detail":"No data found"}`)
	track, err = a.Track(t.Context(), conn, "1234567890")
	require.NoError(t, err, "DHL has not seen it yet")
	require.Empty(t, track.News)
	number, err := a.Find(t.Context(), conn, "LD-1-7", time.Now())
	require.NoError(t, err)
	require.Empty(t, number)
}

func TestAShipmentIsFoundByItsReference(t *testing.T) {
	since := time.Date(2026, 5, 4, 2, 0, 0, 0, time.UTC)
	of := func(number, reference string) string {
		return `{"shipmentTrackingNumber":"` + number + `","shipperReferences":[{"value":"` + reference + `","typeCode":"CU"}]}`
	}
	a, conn, got := open(t, 200, `{"shipments":[`+of("1111111111", "LD-1-70")+`,`+of("1234567890", "LD-1-7")+`]}`)
	number, err := a.Find(t.Context(), conn, "LD-1-7", since)
	require.NoError(t, err)
	require.Equal(t, "1234567890", number)
	require.Contains(t, (*got)[0].query, "dateRangeFrom=2026-05-03")
	require.Contains(t, (*got)[0].query, "shipmentReference=LD-1-7&shipmentReferenceType=CU&shipperAccountNumber=550000001")

	a, conn, _ = open(t, 200, `{"shipments":[`+of("1111111111", "LD-1-7")+`,`+of("1234567890", "LD-1-7")+`]}`)
	_, err = a.Find(t.Context(), conn, "LD-1-7", since)
	require.ErrorContains(t, err, "two shipments")
}

func TestANoticeOnlyNamesShipments(t *testing.T) {
	a, conn, _ := open(t, 200, "{}")
	payload := []byte(`{"shipment":{"id":"1234567890","status":{"statusCode":"delivered"}}}`)
	signed := func(secret string) string {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(payload)
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	require.NoError(t, a.VerifyCallbackSignature(t.Context(), conn, map[string]string{"X-Dhl-Signature": signed("whsec")}, payload))
	for _, wrong := range []string{"", "sha256=", "sha256=zz", "bad", signed("other")} {
		require.Error(t, a.VerifyCallbackSignature(t.Context(), conn, map[string]string{"X-DHL-Signature": wrong}, payload), wrong)
	}
	require.Error(t, a.VerifyCallbackSignature(t.Context(), &connectors.Connection{SecretRef: `{"api_key":"k","api_secret":"s"}`}, map[string]string{"X-DHL-Signature": signed("")}, payload), "there is no secret")

	events, err := a.TranslateWebhook(t.Context(), conn, nil, payload)
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.JSONEq(t, `{"numbers":["1234567890"]}`, string(events[0].Payload), "what else it says is not kept")
	for _, unreadable := range []string{`[]`, `{}`, `{"shipment":{"id":"../../1"}}`} {
		_, err = a.TranslateWebhook(t.Context(), conn, nil, []byte(unreadable))
		require.Error(t, err, unreadable)
	}
}

func TestTheSecretOfAConnection(t *testing.T) {
	ctx := context.Background()
	a := adapter(&http.Client{})
	for secret, good := range map[string]bool{
		`{"api_key":"k","api_secret":"s","account_number":"1","test":true}`: true, `{"api_key":"k","api_secret":"s","base_url":"http://dhl.example"}`: false, `{"api_key":"k"}`: false, `nonsense`: false,
	} {
		err := a.ValidateConnection(ctx, &connectors.Connection{SecretRef: secret})
		require.Equal(t, good, err == nil, secret)
	}
	b, conn, got := open(t, 200, "{}")
	status, err := b.CheckHealth(ctx, conn)
	require.NoError(t, err)
	require.Equal(t, connectors.StatusHealthy, status)
	require.Equal(t, "GET /mydhlapi/address-validate", (*got)[0].method+" "+(*got)[0].path)
	b, conn, _ = open(t, 401, "")
	_, err = b.CheckHealth(ctx, conn)
	require.Error(t, err)
	require.Error(t, b.ExecuteCommand(ctx, conn, &connectors.OutboxCommand{CommandType: "shipment.book"}), "a command is repeated")
	_, err = dhl.Lines(strings.Repeat("panjang ", 20))
	require.ErrorIs(t, err, connectors.ErrRefused)
}
