package whatsapp_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/whatsapp"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

var conn = &connectors.Connection{ID: 7, CompanyID: 3, SecretRef: `{"access_token":"EAAtoken","phone_number_id":"1001","business_account_id":"2002","app_secret":"appsecret"}`}

func sign(text string) string {
	mac := hmac.New(sha256.New, []byte("appsecret"))
	_, _ = mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// graph answers every request in the same way, and remembers them.
func graph(status int, header http.Header, body string, failure error) (*whatsapp.Adapter, *[]string) {
	var asked []string
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		text := ""
		if req.Body != nil {
			all, _ := io.ReadAll(req.Body)
			text = string(all)
		}
		asked = append(asked, req.Method+" "+req.URL.String()+" "+req.Header.Get("Authorization")+" "+text)
		if failure != nil {
			return nil, failure
		}
		if header == nil {
			header = http.Header{}
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return whatsapp.NewAdapter(slog.New(slog.DiscardHandler), nil, connectors.ProviderOptions{HTTPClient: &http.Client{Transport: transport}, AllowPlaintextCredentials: true, RetryPolicy: connectors.RetryPolicy{BaseDelay: time.Millisecond}}), &asked
}

func command() *connectors.OutboxCommand {
	return &connectors.OutboxCommand{ID: 5, CommandType: connectors.SendMessage, Payload: []byte(`{"message":41,"to":"6281234567890","template":"kabar","language":"id","values":[{"text":"Judul"},{"name":"text","text":"Isi"}],"button":{"index":1,"text":"notices"}}`)}
}

// TestAMessageAsTheCloudAPIWantsIt: every field, and the number of the message is what is kept of the answer.
func TestAMessageAsTheCloudAPIWantsIt(t *testing.T) {
	adapter, asked := graph(200, nil, `{"messaging_product":"whatsapp","contacts":[{"input":"6281234567890","wa_id":"6281234567890"}],"messages":[{"id":"wamid.1"}]}`, nil)
	cmd := command()
	require.NoError(t, adapter.ExecuteCommand(t.Context(), conn, cmd))
	require.JSONEq(t, `{"id":"`+connectors.NumberHash("wamid.1")+`"}`, string(cmd.Payload))
	require.Len(t, *asked, 1)
	address, body, _ := strings.Cut((*asked)[0], " Bearer EAAtoken ")
	require.Equal(t, "POST https://graph.facebook.com/v25.0/1001/messages?appsecret_proof="+sign("EAAtoken"), address)
	require.JSONEq(t, `{"messaging_product":"whatsapp","recipient_type":"individual","to":"6281234567890","type":"template","biz_opaque_callback_data":"41","template":{"name":"kabar","language":{"code":"id"},"components":[
		{"type":"body","parameters":[{"type":"text","text":"Judul"},{"type":"text","parameter_name":"text","text":"Isi"}]},
		{"type":"button","sub_type":"url","index":"1","parameters":[{"type":"text","text":"notices"}]}]}}`, body)

	cmd = command()
	cmd.Uncertain = true
	var failure *connectors.MessageFailure
	require.ErrorAs(t, adapter.ExecuteCommand(t.Context(), conn, cmd), &failure)
	require.Equal(t, connectors.ReasonUnclear, failure.Reason)
	require.Len(t, *asked, 1, "what may have been sent is not sent again")
}

// TestWhatAFailureMeans: whether it can be sent again, and that nothing of it names a number or a secret. A message is asked for
// once in any case.
func TestWhatAFailureMeans(t *testing.T) {
	for name, c := range map[string]struct {
		status  int
		header  http.Header
		body    string
		failure error
		reason  string
		again   time.Duration
		refused bool // it is certain that nothing was sent
	}{
		"expired token":     {401, nil, `{"error":{"message":"Error validating access token","code":190}}`, nil, connectors.ReasonToken, 0, true},
		"no payment":        {400, nil, `{"error":{"message":"x","code":131042}}`, nil, connectors.ReasonPayment, 0, true},
		"rate":              {429, http.Header{"Retry-After": {"120"}}, `{"error":{"message":"x","code":130429}}`, nil, connectors.ReasonLimit, 2 * time.Minute, true},
		"same person":       {400, nil, `{"error":{"message":"x","code":131056}}`, nil, connectors.ReasonPair, time.Minute, true},
		"template":          {404, nil, `{"error":{"message":"x","code":132001}}`, nil, connectors.ReasonTemplate, 0, true},
		"not on WhatsApp":   {400, nil, `{"error":{"message":"x","code":131026,"error_data":{"details":"6281234567890 cannot"}}}`, nil, connectors.ReasonRecipient, 0, true},
		"down, says Meta":   {500, nil, `{"error":{"message":"x","code":131000}}`, nil, connectors.ReasonServer, 2 * time.Minute, true},
		"unknown":           {400, nil, `{"error":{"message":"x","code":999999}}`, nil, connectors.ReasonOther, 0, true},
		"a gateway":         {502, nil, `<html>`, nil, connectors.ReasonUnclear, 0, false},
		"no answer":         {0, nil, "", errors.New("read: timeout"), connectors.ReasonUnclear, 0, false},
		"no connection":     {0, nil, "", &net.OpError{Op: "dial", Err: errors.New("refused")}, connectors.ReasonServer, 2 * time.Minute, true},
		"no sense":          {200, nil, `{"messages":[]}`, nil, connectors.ReasonUnclear, 0, false},
		"no sense, no JSON": {200, nil, `ok`, nil, connectors.ReasonUnclear, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			adapter, asked := graph(c.status, c.header, c.body, c.failure)
			err := adapter.ExecuteCommand(t.Context(), conn, command())
			var failure *connectors.MessageFailure
			require.ErrorAs(t, err, &failure)
			require.Equal(t, c.reason, failure.Reason)
			require.Equal(t, c.again, failure.Again)
			require.Equal(t, c.refused, errors.Is(err, connectors.ErrRefused))
			require.Len(t, *asked, 1)
			for _, secret := range []string{"6281234567890", "EAAtoken", sign("EAAtoken")} {
				require.NotContains(t, err.Error(), secret)
			}
		})
	}
}

func TestTheAddressIsChecked(t *testing.T) {
	adapter, _ := graph(200, nil, `{}`, nil)
	word, err := adapter.CallbackWord(conn)
	require.NoError(t, err)
	other := *conn
	other.ID = 8
	another, err := adapter.CallbackWord(&other)
	require.NoError(t, err)
	require.NotEqual(t, word, another)
	ask := func(mode, token, challenge string) (string, error) {
		return adapter.CheckAddress(conn, url.Values{"hub.mode": {mode}, "hub.verify_token": {token}, "hub.challenge": {challenge}})
	}
	answer, err := ask("subscribe", word, "42")
	require.NoError(t, err)
	require.Equal(t, "42", answer)
	for _, wrong := range [][3]string{{"unsubscribe", word, "42"}, {"subscribe", another, "42"}, {"subscribe", "", "42"}, {"subscribe", word, ""}, {"subscribe", word, strings.Repeat("4", 201)}} {
		_, err := ask(wrong[0], wrong[1], wrong[2])
		require.ErrorIs(t, err, connectors.ErrInvalidSignature)
	}
	_, err = adapter.CallbackWord(&connectors.Connection{SecretRef: `{"access_token":"x","phone_number_id":"1"}`})
	require.ErrorContains(t, err, "app_secret")
}

func TestSignature(t *testing.T) {
	adapter, _ := graph(200, nil, `{}`, nil)
	payload := `{"object":"whatsapp_business_account"}`
	require.NoError(t, adapter.VerifyCallbackSignature(t.Context(), conn, map[string]string{"X-Hub-Signature-256": "sha256=" + sign(payload)}, []byte(payload)))
	for _, bad := range []string{"", "sha256=", "sha256=bad", sign(payload), "sha1=" + sign(payload), "sha256=" + sign(payload+" ")} {
		require.Error(t, adapter.VerifyCallbackSignature(t.Context(), conn, map[string]string{"X-Hub-Signature-256": bad}, []byte(payload)), bad)
	}
}

// TestNoticesBecomeNews: several in one, with times as texts or as numbers, and what is stored has nobody in it.
func TestNoticesBecomeNews(t *testing.T) {
	adapter, _ := graph(200, nil, `{}`, nil)
	payload := []byte(`{"object":"whatsapp_business_account","entry":[{"id":"2002","changes":[
		{"field":"messages","value":{"metadata":{"phone_number_id":"1001"},"contacts":[{"profile":{"name":"Ayu"},"wa_id":"6281234567890"}],
			"statuses":[{"id":"wamid.a","status":"sent","timestamp":"1700000000","recipient_id":"6281234567890","biz_opaque_callback_data":"41","pricing":{"billable":false,"category":"UTILITY","type":"regular"}},
				{"id":"wamid.b","status":"failed","timestamp":1700000001,"errors":[{"code":131026,"title":"Undeliverable","error_data":{"details":"to 6281234567890"}}]},{"id":"wamid.c","status":"deleted","timestamp":"1"}],
			"messages":[{"from":"6281234567890","id":"wamid.d","timestamp":"1700000002","type":"button","button":{"text":"Berhenti"}},{"from":"6281234567890","id":"wamid.e","timestamp":"1700000002","type":"text","text":{"body":"halo"}}]}},
		{"field":"messages","value":{"metadata":{"phone_number_id":"1002"},"statuses":[{"id":"wamid.x","status":"read","timestamp":"1"}]}},
		{"field":"message_template_status_update","value":{"event":"REINSTATED","message_template_name":"kabar","message_template_language":"id","reason":"NONE"}}]}]}`)
	events, err := adapter.TranslateWebhook(t.Context(), conn, nil, payload)
	require.NoError(t, err)
	var got []string
	for _, event := range events {
		require.Equal(t, []int64{3, 7}, []int64{event.CompanyID, event.ConnectionID})
		got = append(got, event.EventType+" "+string(event.Payload))
		require.NotContains(t, string(event.Payload), "6281234567890")
	}
	require.Len(t, got, 4)
	require.Equal(t, `messaging.sent {"message":41,"provider_id":"`+connectors.NumberHash("wamid.a")+`","at":"2023-11-14T22:13:20Z","category":"utility","billed":true}`, got[0])
	require.Equal(t, `messaging.failed {"provider_id":"`+connectors.NumberHash("wamid.b")+`","at":"2023-11-14T22:13:21Z","reason":"RECIPIENT","code":131026,"said":"131026: Undeliverable – to •••"}`, got[1])
	require.Equal(t, `messaging.stopped {"number_hash":"`+connectors.NumberHash("6281234567890")+`","at":"2023-11-14T22:13:22Z"}`, got[2])
	require.Equal(t, `messaging.template {"name":"kabar","language":"id","status":"APPROVED"}`, got[3])

	kept := string(adapter.WithoutPeople(payload))
	require.True(t, json.Valid([]byte(kept)))
	for _, personal := range []string{"6281234567890", "Ayu", "halo", "wamid"} {
		require.NotContains(t, kept, personal)
	}
	require.Contains(t, kept, "131026")
	_, err = adapter.TranslateWebhook(t.Context(), conn, nil, []byte(`{"object":"page"}`))
	require.Error(t, err)
}

func TestTemplatesNeedTheAccount(t *testing.T) {
	adapter, asked := graph(200, nil, `{"data":[]}`, nil)
	_, err := adapter.Templates(t.Context(), &connectors.Connection{SecretRef: `{"access_token":"x","phone_number_id":"1"}`})
	require.ErrorContains(t, err, "business_account_id")
	require.Empty(t, *asked)
	require.Error(t, adapter.ExecuteCommand(t.Context(), conn, &connectors.OutboxCommand{CommandType: "payment.refund"}))
	require.Error(t, adapter.ExecuteCommand(t.Context(), conn, &connectors.OutboxCommand{CommandType: connectors.SendMessage, Payload: []byte(`{"to":"62","content":"an earlier release"}`)}))
	require.Empty(t, *asked)
}
