//go:build integration

package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/whatsapp"
	"github.com/odyssey-erp/odyssey-erp/internal/messaging"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func keyed(secret, text string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

// cloudAPI stands in for the Graph API of Meta, as far as WhatsApp needs it, and refuses what that would refuse.
type cloudAPI struct {
	mu        sync.Mutex
	token     string
	templates []object
	sent      []object // as they were asked for, with the id that they got
	asked     int      // for messages
	// fault answers in its place. A status below 0 is no answer; after says that it was done nevertheless.
	fault func() (status int, body object, after bool)
}

func graphError(code int, message string) object {
	return object{"error": object{"message": fmt.Sprintf("(#%d) %s", code, message), "type": "OAuthException", "code": code, "error_data": object{"messaging_product": "whatsapp", "details": message + " for 6281234567890"}, "fbtrace_id": "x"}}
}

func (c *cloudAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	status, body := c.answer(req)
	if status < 0 {
		return nil, errors.New("read tcp: i/o timeout")
	}
	text, err := json.Marshal(body)
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(text)), Request: req}, err
}

func (c *cloudAPI) answer(req *http.Request) (int, object) {
	if req.URL.Host != "graph.facebook.com" || !strings.HasPrefix(req.URL.Path, "/v25.0/") {
		return 404, graphError(2500, "Unknown path components")
	}
	if req.Header.Get("Authorization") != "Bearer "+c.token {
		return 401, graphError(190, "Error validating access token "+req.Header.Get("Authorization"))
	}
	if req.URL.Query().Get("appsecret_proof") != keyed("appsecret", c.token) {
		return 400, graphError(100, "Invalid appsecret_proof provided in the API argument")
	}
	switch path := strings.TrimPrefix(req.URL.Path, "/v25.0"); req.Method + " " + path {
	case "GET /1001":
		return 200, object{"id": "1001", "display_phone_number": "+62 21 5550 100", "verified_name": "PT Contoh", "quality_rating": "GREEN"}
	case "GET /2002/message_templates": // two at a time
		from := 0
		if req.URL.Query().Get("after") != "" {
			_, _ = fmt.Sscan(req.URL.Query().Get("after"), &from)
		}
		to := min(from+2, len(c.templates))
		paging := object{"cursors": object{"after": fmt.Sprint(to)}}
		if to < len(c.templates) {
			paging["next"] = "https://graph.facebook.com/next"
		}
		return 200, object{"data": c.templates[from:to], "paging": paging}
	case "POST /1001/messages":
		c.asked++
		var sent object
		_ = json.NewDecoder(req.Body).Decode(&sent)
		if c.fault != nil {
			status, body, after := c.fault()
			if after {
				c.take(sent)
			}
			if status != 0 {
				return status, body
			}
		}
		return c.take(sent)
	}
	return 404, graphError(100, "Unsupported request")
}

var hole = regexp.MustCompile(`\{\{\w+\}\}`)

func (c *cloudAPI) take(m object) (int, object) {
	t, _ := m["template"].(object)
	language, _ := t["language"].(object)
	if m["messaging_product"] != "whatsapp" || m["type"] != "template" || m["to"] == "" || t == nil {
		return 400, graphError(100, "Invalid parameter")
	}
	at := slices.IndexFunc(c.templates, func(one object) bool { return one["name"] == t["name"] && one["language"] == language["code"] })
	if at < 0 {
		return 404, graphError(132001, "Template name does not exist in the translation")
	}
	for _, part := range c.templates[at]["components"].([]object) {
		text, _ := part["text"].(string)
		if part["type"] != "BODY" {
			continue
		}
		given := 0
		for _, one := range t["components"].([]any) {
			if one := one.(object); one["type"] == "body" {
				for _, value := range one["parameters"].([]any) {
					given++
					if text := value.(object)["text"].(string); text == "" || strings.ContainsAny(text, "\n\t") || strings.Contains(text, "    ") {
						return 400, graphError(132018, "Param text cannot have new-line/tab characters or more than 4 consecutive spaces")
					}
				}
			}
		}
		if given != len(hole.FindAllString(text, -1)) {
			return 400, graphError(132000, "Number of parameters does not match the expected number of params")
		}
	}
	id := fmt.Sprintf("wamid.%d", len(c.sent)+1)
	m["id"] = id
	c.sent = append(c.sent, m)
	return 200, object{"messaging_product": "whatsapp", "contacts": []object{{"input": m["to"], "wa_id": m["to"]}}, "messages": []object{{"id": id, "message_status": "accepted"}}}
}

// said is what was filled in, in order.
func said(m object) (values []string) {
	for _, one := range m["template"].(object)["components"].([]any) {
		for _, value := range one.(object)["parameters"].([]any) {
			values = append(values, value.(object)["text"].(string))
		}
	}
	return values
}

func templateOf(name, language, category, status, body string, more ...object) object {
	return object{"name": name, "language": language, "category": category, "status": status, "rejected_reason": "NONE", "parameter_format": "POSITIONAL", "components": append([]object{{"type": "BODY", "text": body}}, more...)}
}

// phoneSuite is a company that sends its notices by WhatsApp.
type phoneSuite struct {
	*httpSuite
	api        *cloudAPI
	company    int64
	connection int64
	page, hook string
	boss, ayu  *sweepClient
	ayuID      int64
	mails      *noticeMail
	news       *outbox.Dispatcher
	sweep      *connectors.OutboxWorker
	worker     *messaging.Worker
	dispatcher *notifications.Dispatcher
	number     string // of Ayu; suites share a database, and each number gets few codes
	typed      string // as she writes it
}

// aNumber returns one that no other suite has, and how somebody may write it.
func aNumber() (number, typed string) {
	digits := fmt.Sprintf("%08d", mathrand.IntN(100_000_000))
	return "62812" + digits, "0812-" + digits[:4] + "-" + digits[4:]
}

func shown(number string) string { return number[:2] + "•••" + number[len(number)-3:] }

const (
	phoneSecret = `{"access_token":"EAAgood","phone_number_id":"1001","business_account_id":"2002","app_secret":"appsecret"}`
	ourAddress  = "https://erp.example.test"
)

func newPhoneSuite(t *testing.T) *phoneSuite {
	copyCode := object{"type": "BUTTONS", "buttons": []object{{"type": "URL", "text": "Salin kode", "url": "https://www.whatsapp.com/otp/code/?otp_type=COPY_CODE&code=otp{{1}}"}}}
	open := object{"type": "BUTTONS", "buttons": []object{{"type": "URL", "text": "Buka", "url": ourAddress + "/{{1}}"}}}
	p := &phoneSuite{mails: &noticeMail{}, api: &cloudAPI{token: "EAAgood", templates: []object{
		templateOf("odyssey_code", "id", "AUTHENTICATION", "APPROVED", "*{{1}}* adalah kode verifikasi Anda.", copyCode),
		templateOf("odyssey_notice", "id", "UTILITY", "APPROVED", "Kabar untuk Anda: *{{1}}*. {{2}}. Balas STOP untuk berhenti.", open),
		templateOf("odyssey_notice", "en", "UTILITY", "APPROVED", "News for you: *{{1}}*. {{2}}. Reply STOP to end."),
		templateOf("still_waiting", "id", "UTILITY", "PENDING", "Kabar: {{1}}."),
		templateOf("too_many", "id", "UTILITY", "APPROVED", "Kabar: {{1}} {{2}} {{3}} {{4}}."),
		templateOf("elsewhere", "id", "UTILITY", "APPROVED", "Kabar: {{1}}.", object{"type": "BUTTONS", "buttons": []object{{"type": "URL", "text": "Buka", "url": "https://elsewhere.test/{{1}}"}}}),
	}}}
	p.number, p.typed = aNumber()
	client := providerClient
	providerClient = func(bool) *http.Client { return &http.Client{Transport: p.api} }
	t.Cleanup(func() { providerClient = client })
	t.Setenv("APP_BASE_URL", ourAddress)
	p.httpSuite = newHTTPSuiteFor(t, "full")
	p.company, _, _ = p.httpSuite.company("A")
	p.user("boss", p.company, shared.PermOrgEdit, shared.PermOrgView)
	p.ayuID = p.user("ayu", p.company, "sales.order.view")
	p.boss, p.ayu = p.signIn("boss"), p.signIn("ayu")
	p.boss.tell("/settings/integrations", url.Values{"provider": {"whatsapp"}, "name": {"Kabar"}, "secret": {phoneSecret}})
	p.connection = p.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, p.company)
	p.page, p.hook = fmt.Sprintf("/settings/integrations/%d", p.connection), fmt.Sprintf("/webhooks/connectors/%d/%d", p.company, p.connection)
	p.boss.tell(p.page+"/status", url.Values{"status": {"healthy"}})

	vault, err := shared.NewVault()
	require.NoError(t, err)
	registry := connectors.NewRegistry()
	registry.Register("whatsapp", whatsapp.NewAdapter(nowhere, vault, connectors.ProviderOptions{Vault: vault, HTTPClient: providerClient(false), RetryPolicy: connectors.RetryPolicy{BaseDelay: time.Millisecond}}))
	repo := connectors.NewRepository(p.pool)
	p.sweep = connectors.NewOutboxWorker(repo, registry, connectors.WithOutboxWorkerLogger(nowhere), connectors.WithOutboxWorkerVault(vault), connectors.WithMessageCheck(messaging.NewSender(p.pool, ourAddress).StillWanted))
	told := notifications.NewRepository(p.pool)
	p.worker = messaging.NewWorker(p.pool, connectors.NewService(repo, vault, registry), p.mails, nowhere)
	p.news = outbox.NewDispatcher(p.pool, outbox.NewRepository(p.pool), slog.New(slog.DiscardHandler))
	p.worker.Register(p.news)
	p.dispatcher = notifications.NewDispatcher(notifications.NewService(told), told, p.mails, messaging.NewSender(p.pool, ourAddress)).LinkTo(ourAddress)
	return p
}

func (p *phoneSuite) see(c *sweepClient, path string) string {
	p.t.Helper()
	w := c.do(http.MethodGet, path, nil, nil)
	require.Equal(p.t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

func (p *phoneSuite) say(c *sweepClient, path string, fields ...string) string {
	form := url.Values{}
	for i := 0; i < len(fields); i += 2 {
		form.Add(fields[i], fields[i+1])
	}
	c.quiet()
	_, answer := c.tell(path, form)
	return answer
}

// run is what the worker does in a minute.
func (p *phoneSuite) run() {
	p.t.Helper()
	require.NoError(p.t, p.sweep.ProcessPending(p.t.Context(), 100))
	require.NoError(p.t, p.news.ProcessPending(p.t.Context(), 1000))
	require.NoError(p.t, p.worker.Run(p.t.Context()))
}

func (p *phoneSuite) ask(method, target, signature string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, bytes.NewReader(body))
	p.peer++
	r.RemoteAddr = fmt.Sprintf("10.8.%d.%d:4000", p.peer>>8&255, p.peer&255)
	r.Header.Set("Content-Type", "application/json")
	if signature != "" {
		r.Header.Set("X-Hub-Signature-256", signature)
	}
	w := httptest.NewRecorder()
	p.router.ServeHTTP(w, r)
	return w
}

// hear has Meta send a notice about one of its fields.
func (p *phoneSuite) hear(field string, value object) int {
	body, err := json.Marshal(object{"object": "whatsapp_business_account", "entry": []object{{"id": "2002", "changes": []object{{"field": field, "value": value}}}}})
	require.NoError(p.t, err)
	return p.ask(http.MethodPost, p.hook, "sha256="+keyed("appsecret", string(body)), body).Code
}

func (p *phoneSuite) status(message int, state string, more object) object {
	sent := p.api.sent[message]
	one := object{"id": sent["id"], "status": state, "timestamp": fmt.Sprint(time.Now().Unix()), "recipient_id": sent["to"], "biz_opaque_callback_data": sent["biz_opaque_callback_data"]}
	for name, value := range more {
		one[name] = value
	}
	return object{"messaging_product": "whatsapp", "metadata": object{"phone_number_id": "1001"}, "statuses": []object{one}}
}

func (p *phoneSuite) switchOn(fields ...string) string {
	return p.say(p.boss, p.page+"/messages", append([]string{"on", "on", "month_limit", "1000", "template:code", "odyssey_code|id", "template:", "odyssey_notice|id"}, fields...)...)
}

// ready has a company that sends, and Ayu with a number that is hers.
func (p *phoneSuite) ready() {
	p.t.Helper()
	require.Contains(p.t, p.say(p.boss, p.page+"/messages/templates"), "The list of templates was fetched")
	require.Equal(p.t, http.StatusOK, p.check(p.word()).Code)
	require.Contains(p.t, p.switchOn(), "Saved")
	p.prove(p.ayu, p.typed)
}

func (p *phoneSuite) word() string {
	found := regexp.MustCompile(`Verify token</th><td><code data-verbatim>([0-9a-f]{32})<`).FindStringSubmatch(p.see(p.boss, p.page))
	require.NotNil(p.t, found)
	return found[1]
}

func (p *phoneSuite) check(word string) *httptest.ResponseRecorder {
	return p.ask(http.MethodGet, p.hook+"?"+url.Values{"hub.mode": {"subscribe"}, "hub.challenge": {"1158201444"}, "hub.verify_token": {word}}.Encode(), "", nil)
}

func (p *phoneSuite) prove(c *sweepClient, number string) {
	p.t.Helper()
	require.Contains(p.t, p.say(c, "/settings/notices/number", "number", number, "agree", "on"), "A code is on its way")
	p.run()
	require.Contains(p.t, p.say(c, "/settings/notices/number/prove", "code", said(p.api.sent[len(p.api.sent)-1])[0]), "Your number is confirmed")
}

// wants chooses for a kind how Ayu gets it, on the page.
func (p *phoneSuite) wants(kind string, ways ...string) {
	p.t.Helper()
	fields := []string{"kind", kind, "phone", kind}
	for _, way := range ways {
		fields = append(fields, way, kind)
	}
	require.Contains(p.t, p.say(p.ayu, "/settings/notices", fields...), "Your choices were saved")
}

func (p *phoneSuite) tell(kind, key string) {
	p.t.Helper()
	require.NoError(p.t, p.dispatcher.Dispatch(p.t.Context(), notifications.Message{RecipientID: p.ayuID, CompanyID: p.company, Type: kind, DedupeKey: key, Title: "Perintah kerja " + key + " / Work order " + key, Body: "WO-1\nPompa\tbocor / WO-1", URL: "/cmms/work-orders/1"}))
}

// state is what is known of the messages of the connection that are no codes.
func (p *phoneSuite) state() string {
	return p.text(`SELECT COALESCE(STRING_AGG(state||CASE WHEN reason='' THEN '' ELSE ' '||reason END||CASE WHEN mailed_at IS NULL THEN '' ELSE ' mailed' END,', ' ORDER BY id),'none') FROM phone_messages WHERE connection_id=$1 AND kind<>'code'`, p.connection)
}

// TestACompanySwitchesMessagesOn: with an address that Meta has checked and templates that it has approved and that fit.
func TestACompanySwitchesMessagesOn(t *testing.T) {
	p := newPhoneSuite(t)
	elsewhere, _, _ := p.httpSuite.company("B")
	p.user("reader", p.company, shared.PermOrgView)
	p.user("stranger", elsewhere, shared.PermOrgEdit, shared.PermOrgView)
	reader, stranger := p.signIn("reader"), p.signIn("stranger")
	require.NotContains(t, p.see(p.ayu, "/settings/notices"), "WhatsApp", "nobody is offered what their company does not do")
	require.Contains(t, p.say(p.boss, p.page+"/messages/templates"), "The list of templates was fetched")
	page := p.see(p.boss, p.page)
	for _, text := range []string{"62 21 5550 100 PT Contoh (GREEN)", "Not yet", "still_waiting", "PENDING", "Its placeholders are not known", "Its button does not lead to the address of this program", ourAddress + p.hook} {
		require.Contains(t, page, text)
	}

	// The address.
	require.Contains(t, p.switchOn(), "Meta has not checked the notification address yet")
	word := p.word()
	require.NotContains(t, p.see(reader, p.page), word)
	for _, wrong := range []*httptest.ResponseRecorder{p.check("x"), p.check(""), p.ask(http.MethodGet, p.hook, "", nil), p.ask(http.MethodGet, p.hook+"?hub.mode=subscribe&hub.verify_token="+word, "", nil)} {
		require.Equal(t, http.StatusForbidden, wrong.Code)
	}
	require.Equal(t, http.StatusNotFound, p.ask(http.MethodGet, fmt.Sprintf("/webhooks/connectors/%d/%d?hub.verify_token=%s", elsewhere, p.connection, word), "", nil).Code)
	require.Contains(t, p.see(p.boss, p.page), "Not yet")
	right := p.check(word)
	require.Equal(t, http.StatusOK, right.Code)
	require.Equal(t, "1158201444", right.Body.String())
	require.Contains(t, right.Header().Get("Content-Type"), "text/plain")

	// The templates.
	for template, want := range map[string]string{"still_waiting|id": "Meta has not approved it", "too_many|id": "Its placeholders are not known", "elsewhere|id": "Its button does not lead", "odyssey_code|id": "for codes only", "nothing|id": "not there any more"} {
		require.Contains(t, p.switchOn("template:approval_assigned", template), want, template)
	}
	require.Contains(t, p.say(p.boss, p.page+"/messages", "on", "on", "month_limit", "10", "template:", "odyssey_notice|id"), "Choose a template for the code")
	require.Contains(t, p.say(p.boss, p.page+"/messages", "on", "on", "month_limit", "10", "template:code", "odyssey_code|id"), "Choose a template for the notices")
	require.Contains(t, p.say(p.boss, p.page+"/messages", "month_limit", "-1"), "Limit for a month")
	require.Equal(t, "false", p.text(`SELECT switched_on::text FROM messaging_settings WHERE connection_id=$1`, p.connection))
	for _, path := range []string{p.page + "/messages", p.page + "/messages/templates"} {
		require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, path, nil, nil).Code)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, path, nil, nil).Code)
	}
	require.Contains(t, p.switchOn(), "Saved")
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM audit_logs WHERE company_id=$1 AND action='messaging' AND entity_id=$2::text AND (meta->>'on')::boolean AND NOT (meta->>'on_before')::boolean`, p.company, fmt.Sprint(p.connection)))
	require.Contains(t, p.see(p.ayu, "/settings/notices"), "Send a code")

	// Meta stops one, and later does not have it any more. Only that something is wrong with it is said until then.
	require.Equal(t, http.StatusAccepted, p.hear("message_template_status_update", object{"event": "PAUSED", "message_template_id": 1, "message_template_name": "odyssey_notice", "message_template_language": "id", "reason": "NONE"}))
	p.api.templates = slices.Delete(p.api.templates, 1, 2)
	require.NoError(t, p.news.ProcessPending(t.Context(), 1000))
	require.Contains(t, p.see(p.boss, p.page), "Meta has not approved it, or does not any more (odyssey_notice, id)")
	p.run()
	require.Contains(t, p.see(p.boss, p.page), "GONE")
	require.Contains(t, p.say(p.boss, p.page+"/messages", "month_limit", "10", "template:code", "odyssey_code|id", "template:", "odyssey_notice|id"), "Saved", "it can be switched off nevertheless")

	// The token is not good any more: the page says what to do, and does not repeat it.
	p.api.token = "EAAother"
	answer := p.say(p.boss, p.page+"/messages/templates")
	require.Contains(t, answer, "Make a new one at Meta, and replace the secret.")
	require.NotContains(t, answer, "EAAgood")
}

// TestSomebodyProvesTheirNumber: with a code that reaches it, not by trying, and nobody else sees the number.
func TestSomebodyProvesTheirNumber(t *testing.T) {
	p := newPhoneSuite(t)
	const page = "/settings/notices/number"
	other, otherTyped := aNumber()
	require.Contains(t, p.say(p.ayu, page, "number", p.typed, "agree", "on"), "Your company does not send by WhatsApp")
	require.Contains(t, p.say(p.boss, p.page+"/messages/templates"), "fetched")
	p.check(p.word())
	p.switchOn()
	require.Contains(t, p.say(p.ayu, page, "number", "12", "agree", "on"), "Write the number with the code of its country")
	require.Contains(t, p.say(p.ayu, page, "number", p.typed), "Agree first")
	require.Empty(t, p.api.sent)
	require.Contains(t, p.say(p.ayu, page, "number", p.typed, "agree", "on"), "A code is on its way")
	require.Contains(t, p.say(p.ayu, page, "number", p.typed, "agree", "on"), "Too many codes were asked for")
	p.run()
	require.Len(t, p.api.sent, 1)
	require.Equal(t, p.number, p.api.sent[0]["to"])
	code := said(p.api.sent[0])
	require.Len(t, code, 2, "in the text, and for the button that copies it")
	require.Regexp(t, `^\d{6}$`, code[0])
	require.Equal(t, code[0], code[1])
	list := p.see(p.ayu, "/settings/notices")
	require.Contains(t, list, shown(p.number))
	require.NotContains(t, list, `name="whatsapp"`, "it is not proved yet")

	// Five wrong ones, and the right one does not count any more.
	wrong := map[bool]string{true: "000001", false: "000000"}[code[0] == "000000"]
	for range 5 {
		require.Contains(t, p.say(p.ayu, page+"/prove", "code", wrong), "This code is wrong")
	}
	require.Contains(t, p.say(p.ayu, page+"/prove", "code", code[0]), "This code is wrong")
	p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 minutes' WHERE user_id=$1`, p.ayuID)
	p.say(p.ayu, page, "number", "+"+p.number[:5]+" "+p.number[5:], "agree", "on")
	p.run()
	require.Len(t, p.api.sent, 2)
	p.exec(`UPDATE user_numbers SET code_until=NOW() WHERE user_id=$1`, p.ayuID)
	require.Contains(t, p.say(p.ayu, page+"/prove", "code", said(p.api.sent[1])[0]), "not valid any more")
	p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 minutes' WHERE user_id=$1`, p.ayuID)
	p.prove(p.ayu, "00"+p.number[:9]+"-"+p.number[9:])
	require.Contains(t, p.see(p.ayu, "/settings/notices"), `name="whatsapp"`)
	require.Equal(t, "true +"+shown(p.number)+" code entered on /settings/notices", p.text(`SELECT given||' '||number_shown||' '||how FROM number_consents WHERE user_id=$1`, p.ayuID))
	p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 minutes' WHERE user_id=$1`, p.ayuID)
	require.Contains(t, p.say(p.ayu, page, "number", "0812-1", "agree", "on"), "Write the number")
	require.Contains(t, p.say(p.ayu, page, "number", otherTyped, "agree", "on"), "Too many codes", "three in an hour")
	p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 hours' WHERE user_id=$1`, p.ayuID)

	// Another one does not take the place of the first before it is confirmed.
	p.wants(notifications.TypeWorkOrderAssigned, "whatsapp")
	require.Contains(t, p.say(p.ayu, page, "number", otherTyped, "agree", "on"), "A code is on its way")
	list = p.see(p.ayu, "/settings/notices")
	require.Contains(t, list, shown(p.number))
	require.Contains(t, list, shown(other))
	p.tell(notifications.TypeWorkOrderAssigned, "meanwhile")
	p.run()
	last := p.api.sent[len(p.api.sent)-2:]
	require.Equal(t, []any{other, p.number}, []any{last[0]["to"], last[1]["to"]})
	require.Contains(t, p.say(p.ayu, page+"/prove", "code", said(last[0])[0]), "Your number is confirmed")
	p.tell(notifications.TypeWorkOrderAssigned, "after")
	p.run()
	require.Equal(t, other, p.api.sent[len(p.api.sent)-1]["to"])
	require.Empty(t, *p.mails)

	// Nobody else sees it, and it is not left lying about.
	require.NotContains(t, p.see(p.boss, "/settings/notices"), "•••"+p.number[10:])
	require.Contains(t, p.see(p.boss, p.page), shown(other))
	require.NotContains(t, p.see(p.boss, p.page), p.number[5:11])
	require.Zero(t, p.id(`SELECT COUNT(*) FROM connector_outbox_commands WHERE connection_id=$1 AND (payload::text LIKE '%'||$2||'%' OR payload::text LIKE '%template%' OR answer::text LIKE '%'||$2||'%' OR last_error LIKE '%'||$2||'%')`, p.connection, p.number))
	require.Contains(t, p.say(p.ayu, page+"/remove"), "The number was removed")
	p.tell(notifications.TypeWorkOrderAssigned, "gone")
	require.Empty(t, *p.mails, "they get what the page shows: neither in the app nor by email")
	require.NotContains(t, p.see(p.ayu, "/settings/notices"), `name="whatsapp"`)
	require.Zero(t, p.id(`SELECT COUNT(*) FROM user_numbers WHERE user_id=$1`, p.ayuID))
	require.Equal(t, "false removed on /settings/notices", p.text(`SELECT given||' '||how FROM number_consents WHERE user_id=$1 ORDER BY id DESC LIMIT 1`, p.ayuID))
}

// TestANoticeReachesAPhone: once, in the language of the template, and what becomes of it is seen however the news come.
func TestANoticeReachesAPhone(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	const kind = notifications.TypeWorkOrderAssigned
	p.tell(kind, "zero")
	require.Equal(t, "none", p.state(), "nobody gets there what they have not chosen")
	require.Len(t, *p.mails, 1)
	p.wants(kind, "whatsapp")
	*p.mails = nil
	p.tell(kind, "one")
	p.tell(kind, "one")
	p.run()
	p.run()
	require.Equal(t, 2, p.api.asked, "the code, and the notice once")
	require.Equal(t, []string{"Perintah kerja one", "WO-1; Pompa bocor", "cmms/work-orders/1"}, said(p.api.sent[1]))
	require.Equal(t, "ACCEPTED", p.state())
	require.Empty(t, *p.mails)

	// Read, delivered and sent, in this order, and each twice.
	for range 2 {
		for _, state := range []string{"read", "delivered", "sent"} {
			require.Equal(t, http.StatusAccepted, p.hear("messages", p.status(1, state, object{"pricing": object{"billable": true, "pricing_model": "PMP", "type": "regular", "category": "utility"}})))
			p.run()
			require.Equal(t, "READ", p.state())
		}
	}
	require.Equal(t, http.StatusAccepted, p.hear("messages", p.status(1, "failed", object{"errors": []object{{"code": 131026, "title": "Message undeliverable"}}})), "what was read has not failed")
	p.run()
	require.Equal(t, "READ", p.state())
	require.Equal(t, "3", p.text(`SELECT num_nonnulls(sent_at,delivered_at,read_at)::text FROM phone_messages WHERE connection_id=$1 AND kind<>'code'`, p.connection))
	require.Contains(t, p.see(p.boss, p.page), "2 messages, 1 billed by Meta")

	// It fails after it was sent, which Meta says before it says that it was sent: it goes by email, once.
	p.tell(kind, "two")
	require.NoError(t, p.sweep.ProcessPending(t.Context(), 100))
	failed := p.status(2, "failed", object{"errors": []object{{"code": 131026, "title": "Message undeliverable", "message": "Message undeliverable", "error_data": object{"details": "Unable to deliver to 6281234567890"}}}})
	require.Equal(t, http.StatusAccepted, p.hear("messages", failed))
	p.run()
	require.Equal(t, http.StatusAccepted, p.hear("messages", failed))
	require.Equal(t, http.StatusAccepted, p.hear("messages", p.status(2, "sent", nil)))
	p.run()
	require.Equal(t, "READ, FAILED RECIPIENT mailed", p.state())
	require.Len(t, *p.mails, 1)
	mail := (*p.mails)[0]
	require.Equal(t, p.email("ayu"), mail.To)
	require.Equal(t, "Perintah kerja two / Work order two", mail.Subject)
	require.Contains(t, mail.Body, ourAddress+"/cmms/work-orders/1")
	for _, page := range []string{p.see(p.boss, p.page), p.see(p.ayu, "/settings/notices")} {
		require.Contains(t, page, "The number does not use WhatsApp, or cannot get this message.")
		require.NotContains(t, page, p.number)
	}

	// Whoever gets it by email anyway does not get it by email again.
	p.wants(kind, "whatsapp", "email", "in_app")
	p.tell(kind, "three")
	require.Len(t, *p.mails, 2)
	p.run()
	require.Equal(t, http.StatusAccepted, p.hear("messages", p.status(3, "failed", object{"errors": []object{{"code": 131049, "title": "x"}}})))
	p.run()
	require.Len(t, *p.mails, 2)
	require.Contains(t, p.state(), "FAILED HELD")
	require.NotContains(t, p.state(), "HELD mailed")

	// Not signed by the app, of somebody else's number, or about a message that is not known: nothing happens.
	body := []byte(`{"object":"whatsapp_business_account","entry":[]}`)
	before := p.id(`SELECT COUNT(*) FROM connector_inbox_events WHERE connection_id=$1`, p.connection)
	for _, signature := range []string{"", "sha256=00", "sha1=" + keyed("appsecret", string(body)), "sha256=" + keyed("other", string(body))} {
		require.Equal(t, http.StatusUnauthorized, p.ask(http.MethodPost, p.hook, signature, body).Code, signature)
	}
	require.Equal(t, before, p.id(`SELECT COUNT(*) FROM connector_inbox_events WHERE connection_id=$1`, p.connection))
	other := p.status(3, "delivered", nil)
	other["metadata"] = object{"phone_number_id": "1002"}
	require.Equal(t, http.StatusAccepted, p.hear("messages", other))
	unknown := p.status(3, "delivered", object{"id": "wamid.unknown"})
	require.Equal(t, http.StatusAccepted, p.hear("messages", unknown))
	p.run()
	require.NotContains(t, p.state(), "DELIVERED")

	// Neither the number nor what somebody writes is kept with what came.
	require.Equal(t, http.StatusAccepted, p.hear("messages", object{"metadata": object{"phone_number_id": "1001"}, "contacts": []object{{"profile": object{"name": "Ayu Lestari"}, "wa_id": p.number}}, "messages": []object{{"from": p.number, "id": "wamid.in", "timestamp": fmt.Sprint(time.Now().Unix()), "type": "text", "text": object{"body": "rahasia saya"}}}}))
	for _, table := range []string{"connector_inbox_events e WHERE connection_id=$1 AND raw_payload", "connector_canonical_events e WHERE connection_id=$1 AND payload", "outbox_events e WHERE aggregate_id=$1 AND aggregate_type='ConnectorConnection' AND payload"} {
		require.Zero(t, p.id(`SELECT COUNT(*) FROM `+table+`::text ~ '`+p.number+`|6281234567890|Lestari|rahasia'`, p.connection), table)
	}
}

// TestSomebodyWritesSTOP: nothing goes to their phone from then on, and they get it by email, until they say otherwise.
func TestSomebodyWritesSTOP(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	const kind = notifications.TypeWorkOrderAssigned
	p.wants(kind, "whatsapp")
	stop := func(text string, at time.Time) {
		t.Helper()
		require.Equal(t, http.StatusAccepted, p.hear("messages", object{"metadata": object{"phone_number_id": "1001"}, "messages": []object{{"from": p.number, "id": "wamid.s" + text, "timestamp": fmt.Sprint(at.Unix()), "type": "text", "text": object{"body": text}}}}))
		p.run()
	}
	first := time.Now()
	stop("Please do not stop", first)
	require.NotContains(t, p.see(p.ayu, "/settings/notices"), "You have written STOP")
	stop(" stop. ", first)
	require.Contains(t, p.see(p.ayu, "/settings/notices"), "You have written STOP")
	p.tell(kind, "one")
	p.run()
	require.Equal(t, "none", p.state())
	require.Len(t, *p.mails, 1)
	require.Equal(t, "false STOP", p.text(`SELECT given||' '||how FROM number_consents WHERE user_id=$1 ORDER BY id DESC LIMIT 1`, p.ayuID))

	p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 minutes' WHERE user_id=$1`, p.ayuID)
	require.Contains(t, p.say(p.ayu, "/settings/notices/number/restart"), "A code is on its way")
	p.run()
	p.tell(kind, "still")
	require.Len(t, *p.mails, 2, "the code is not entered yet")
	require.Contains(t, p.say(p.ayu, "/settings/notices/number/prove", "code", said(p.api.sent[len(p.api.sent)-1])[0]), "Your number is confirmed")
	require.NotContains(t, p.see(p.ayu, "/settings/notices"), "You have written STOP")
	require.Contains(t, p.say(p.ayu, "/settings/notices/number/restart"), "nothing was done")
	stop("STOP", first.Add(-time.Minute)) // the old one, sent again by Meta
	p.tell(kind, "two")
	p.run()
	require.Equal(t, "ACCEPTED", p.state())
	require.Equal(t, "true false true", p.text(`SELECT STRING_AGG(given::text,' ' ORDER BY id) FROM number_consents WHERE user_id=$1`, p.ayuID))
}

// TestWhatsAppDoesNotWork: the notice arrives as it does otherwise, once, and nothing is sent twice.
func TestWhatsAppDoesNotWork(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	const kind = notifications.TypeWorkOrderAssigned
	p.wants(kind, "whatsapp")
	last := func() string {
		states := strings.Split(p.state(), ", ")
		return states[len(states)-1]
	}
	due := func() {
		p.exec(`UPDATE connector_outbox_commands SET next_attempt=NOW()-INTERVAL '1 second' WHERE connection_id=$1`, p.connection)
	}
	fails := func(status int, body object, after bool) {
		p.api.fault = func() (int, object, bool) { return status, body, after }
	}

	// No answer, whether or not Meta has sent it: it is asked once, and Meta may still say so.
	for i, taken := range []bool{true, false} {
		*p.mails = nil
		fails(-1, nil, taken)
		asked := p.api.asked
		p.tell(kind, fmt.Sprint("lost", i))
		for range 3 {
			p.run()
			due()
		}
		require.Equal(t, asked+1, p.api.asked, "not sent again")
		require.Equal(t, "FAILED UNCLEAR", last())
		require.Empty(t, *p.mails, "Meta has half an hour")
		if taken {
			require.Equal(t, http.StatusAccepted, p.hear("messages", p.status(len(p.api.sent)-1, "delivered", nil)))
			p.run()
		}
		p.exec(`UPDATE phone_messages SET failed_at=failed_at-INTERVAL '31 minutes' WHERE connection_id=$1`, p.connection)
		p.run()
		p.run()
		if taken {
			require.Equal(t, "DELIVERED", last())
			require.Empty(t, *p.mails)
		} else {
			require.Equal(t, "FAILED UNCLEAR mailed", last())
			require.Len(t, *p.mails, 1)
		}
	}
	// The worker stopped while it sent.
	*p.mails, p.api.fault = nil, nil
	p.tell(kind, "stopped")
	p.exec(`UPDATE connector_outbox_commands SET state='processing',attempts=1,next_attempt=NOW()-INTERVAL '1 second' WHERE connection_id=$1 AND state='pending'`, p.connection)
	asked := p.api.asked
	p.run()
	require.Equal(t, asked, p.api.asked)
	require.Equal(t, "FAILED UNCLEAR", last())

	// Too much at once: again after a while, and by email when that does not help.
	fails(400, graphError(130429, "Rate limit hit"), false)
	p.tell(kind, "busy")
	p.run()
	require.Equal(t, "WAITING", last())
	require.Equal(t, asked+1, p.api.asked)
	p.run()
	require.Equal(t, asked+1, p.api.asked, "it is left alone")
	p.api.fault = nil
	due()
	p.run()
	require.Equal(t, "ACCEPTED", last())
	fails(503, graphError(131016, "Service unavailable"), false)
	p.tell(kind, "down")
	for range 5 {
		due()
		p.run()
	}
	require.Equal(t, "FAILED SERVER mailed", last())
	require.Len(t, *p.mails, 1)
	require.Zero(t, p.id(`SELECT COUNT(*) FROM connector_dead_letter_events WHERE connection_id=$1`, p.connection), "nobody has to look after it")
	require.NotContains(t, p.see(p.boss, p.page), "/repeat")

	// Refused: by email at once, and the page says what to do.
	for code, want := range map[int]string{131042: "PAYMENT", 131031: "ACCOUNT", 132015: "TEMPLATE", 131026: "RECIPIENT", 190: "TOKEN", 131056: "PAIR"} {
		*p.mails = nil
		fails(400, graphError(code, "suite"), false)
		p.tell(kind, fmt.Sprint("code", code))
		if code == 131056 { // which can be tried again; but not for longer than an hour
			p.run()
			require.Equal(t, "WAITING", last())
			p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '61 minutes' WHERE connection_id=$1 AND state='WAITING'`, p.connection)
			want = "LATE"
		}
		p.run()
		require.Equal(t, "FAILED "+want+" mailed", last(), code)
		require.Len(t, *p.mails, 1, code)
		p.exec(`UPDATE connector_connections SET status='healthy',failing_since=NULL WHERE id=$1`, p.connection)
	}
	p.api.fault = nil
	page := p.see(p.boss, p.page)
	for _, text := range []string{"Check its payment method at Meta", "The template is gone, was stopped by Meta", "It is not sent again"} {
		require.Contains(t, page, text)
	}
	require.NotContains(t, page, "EAAgood")
	require.NotContains(t, page, p.number)

	// No way at all: off, not healthy, a withdrawn template, or the limit of the month. By email at once, together with nothing else.
	for name, change := range map[string][2]string{
		"disabled": {`UPDATE connector_connections SET status='disabled' WHERE id=$1`, `UPDATE connector_connections SET status='healthy' WHERE id=$1`},
		"broken":   {`UPDATE connector_connections SET status='action_required' WHERE id=$1`, `UPDATE connector_connections SET status='healthy' WHERE id=$1`},
		"off":      {`UPDATE messaging_settings SET switched_on=FALSE WHERE connection_id=$1`, `UPDATE messaging_settings SET switched_on=TRUE WHERE connection_id=$1`},
		"paused":   {`UPDATE message_templates SET status='PAUSED' WHERE connection_id=$1`, `UPDATE message_templates SET status='APPROVED' WHERE connection_id=$1 AND name LIKE 'odyssey%'`},
		"limit":    {`UPDATE messaging_settings SET month_limit=1 WHERE connection_id=$1`, `UPDATE messaging_settings SET month_limit=1000 WHERE connection_id=$1`},
	} {
		*p.mails = nil
		was := p.state()
		p.exec(change[0], p.connection)
		p.tell(kind, name)
		p.tell(kind, name)
		require.Len(t, *p.mails, 1, name)
		require.Equal(t, was, p.state(), name)
		p.exec(change[1], p.connection)
	}
	p.tell(kind, "again")
	p.run()
	require.Equal(t, "ACCEPTED", last())

	// That messages do not get through is not said by message, whatever is stored about it past the page.
	p.exec(`INSERT INTO notification_preferences(user_id,notification_type,in_app_enabled,email_enabled,whatsapp_enabled) VALUES($1,$2,FALSE,FALSE,TRUE)`, p.ayuID, notifications.TypeConnectionFails)
	*p.mails = nil
	was := p.state()
	p.tell(notifications.TypeConnectionFails, "fails")
	require.Equal(t, was, p.state())
	require.Len(t, *p.mails, 1)
}

// TestAMorningOnThePhone: everything of a morning is one message from each company, and what cannot go there is in the one
// email of the morning.
func TestAMorningOnThePhone(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	other, _, _ := p.httpSuite.company("B")
	kinds := []string{notifications.TypeWorkOrdersDue, notifications.TypeInspectionsDue, notifications.TypeMaintenanceDue}
	p.wants(kinds[0], "whatsapp")
	p.wants(kinds[1], "whatsapp", "in_app")
	morning := func(day string, company int64) {
		t.Helper()
		var msgs []notifications.Message
		for i, kind := range kinds {
			msgs = append(msgs, notifications.Message{RecipientID: p.ayuID, CompanyID: company, Type: kind, DedupeKey: day, Title: fmt.Sprintf("Jenis %d / Kind %d", i, i), Body: "A (besok) / A (tomorrow)\nB", URL: "/"})
		}
		for range 2 {
			require.NoError(t, p.dispatcher.DispatchTogether(t.Context(), "Hari ini / Today", day, msgs))
		}
		p.run()
	}
	morning("2026-01-05", p.company)
	require.Len(t, p.api.sent, 2)
	require.Equal(t, []string{"Hari ini", "Jenis 0: A (besok), B; Jenis 1: A (besok), B", "notices"}, said(p.api.sent[1]))
	require.Len(t, *p.mails, 1)
	require.Equal(t, "Jenis 2 / Kind 2", (*p.mails)[0].Subject)

	// It does not arrive: what was in it goes by email.
	require.Equal(t, http.StatusAccepted, p.hear("messages", p.status(1, "failed", object{"errors": []object{{"code": 131026, "title": "x"}}})))
	p.run()
	require.Len(t, *p.mails, 2)
	require.Contains(t, (*p.mails)[1].Body, "<h3>Jenis 1 / Kind 1</h3>")
	require.NotContains(t, (*p.mails)[1].Body, "Jenis 2")

	// Of another company, which sends nothing: this one does not get to know it.
	morning("2026-01-06", other)
	require.Len(t, p.api.sent, 2)
	require.Len(t, *p.mails, 3, "one email")
	require.Contains(t, (*p.mails)[2].Body, "Jenis 0")
	require.NotContains(t, (*p.mails)[2].Body, "Jenis 1", "it is in the app")
	require.Contains(t, (*p.mails)[2].Body, "Jenis 2")

	// What the company does not send there is not in the message of the morning either.
	require.Contains(t, p.switchOn("template:"+kinds[0], "-"), "Saved")
	morning("2026-01-07", p.company)
	require.Len(t, p.api.sent, 3)
	require.Equal(t, "Jenis 1", said(p.api.sent[2])[0])
	require.Contains(t, (*p.mails)[3].Body, "Jenis 0")
}

// TestAMessageThatIsNotWantedAnyMore: between the notice and the moment in which it goes much can happen. It does not go then,
// and an email does only if the person would get nothing at all and still works there.
func TestAMessageThatIsNotWantedAnyMore(t *testing.T) {
	const kind = notifications.TypeWorkOrderAssigned
	for name, c := range map[string]struct {
		change func(p *phoneSuite)
		want   string
		mails  int
	}{
		"nothing": {func(*phoneSuite) {}, "ACCEPTED", 0},
		"stop": {func(p *phoneSuite) {
			p.hear("messages", object{"metadata": object{"phone_number_id": "1001"}, "messages": []object{{"from": p.number, "id": "s", "timestamp": fmt.Sprint(time.Now().Unix()), "type": "text", "text": object{"body": "STOP"}}}})
			require.NoError(p.t, p.news.ProcessPending(p.t.Context(), 1000))
		}, "FAILED STOPPED mailed", 1},
		"removed": {func(p *phoneSuite) { p.say(p.ayu, "/settings/notices/number/remove") }, "FAILED WITHDRAWN mailed", 1},
		"replaced": {func(p *phoneSuite) {
			p.exec(`UPDATE user_numbers SET number='6281234567899' WHERE user_id=$1`, p.ayuID)
		}, "FAILED WITHDRAWN mailed", 1},
		"account closed": {func(p *phoneSuite) { p.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, p.ayuID) }, "FAILED WITHDRAWN", 0},
		"role ended": {func(p *phoneSuite) {
			p.exec(`UPDATE rbac_user_role_assignments SET valid_from=NOW()-INTERVAL '2 days',valid_to=NOW()-INTERVAL '1 day' WHERE user_id=$1`, p.ayuID)
		}, "FAILED WITHDRAWN", 0},
		"switched off": {func(p *phoneSuite) {
			require.Contains(p.t, p.say(p.boss, p.page+"/messages", "month_limit", "1000", "template:code", "odyssey_code|id", "template:", "odyssey_notice|id"), "Saved")
		}, "FAILED OFF mailed", 1},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPhoneSuite(t)
			p.ready()
			p.wants(kind, "whatsapp")
			p.api.fault = func() (int, object, bool) { return 429, graphError(130429, "Rate limit hit"), false }
			p.tell(kind, "one")
			p.run()
			require.Equal(t, "WAITING", p.state())
			p.api.fault = nil
			asked := p.api.asked
			c.change(p)
			for range 2 {
				p.exec(`UPDATE connector_outbox_commands SET next_attempt=NOW()-INTERVAL '1 second' WHERE connection_id=$1`, p.connection)
				p.run()
			}
			require.Equal(t, c.want, p.state())
			require.Len(t, *p.mails, c.mails)
			require.Equal(t, c.want == "ACCEPTED", p.api.asked > asked)
			require.Zero(t, p.id(`SELECT COUNT(*) FROM phone_messages WHERE connection_id=$1 AND instead IS NOT NULL AND state='FAILED'`, p.connection))
		})
	}
	// In the app as well: that is enough.
	p := newPhoneSuite(t)
	p.ready()
	p.wants(kind, "whatsapp", "in_app")
	p.tell(kind, "one")
	p.say(p.ayu, "/settings/notices/number/remove")
	p.run()
	require.Equal(t, "FAILED WITHDRAWN", p.state())
	require.Empty(t, *p.mails)
}

// write has somebody write one word to the number of a company, whose app has a secret.
func (p *phoneSuite) write(company, connection int64, secret, number, word string, at time.Time) {
	p.t.Helper()
	body, err := json.Marshal(object{"object": "whatsapp_business_account", "entry": []object{{"id": "2002", "changes": []object{{"field": "messages", "value": object{"metadata": object{"phone_number_id": "1001"},
		"messages": []object{{"from": number, "id": rand.Text(), "timestamp": fmt.Sprint(at.Unix()), "type": "text", "text": object{"body": word}}}}}}}}})
	require.NoError(p.t, err)
	require.Equal(p.t, http.StatusAccepted, p.ask(http.MethodPost, fmt.Sprintf("/webhooks/connectors/%d/%d", company, connection), "sha256="+keyed(secret, string(body)), body).Code)
	require.NoError(p.t, p.news.ProcessPending(p.t.Context(), 1000))
}

// TestNobodyElseTakesBackASTOP: neither another company, whatever times it writes, nor somebody who has the phone later. Only a
// new code does, for whoever enters it.
func TestNobodyElseTakesBackASTOP(t *testing.T) {
	const kind, page = notifications.TypeWorkOrderAssigned, "/settings/notices/number"
	p := newPhoneSuite(t)
	p.ready()
	p.wants(kind, "whatsapp")
	far := time.Date(2101, 1, 1, 0, 0, 0, 0, time.UTC)
	elsewhere, _, _ := p.httpSuite.company("B")
	p.user("chief", elsewhere, shared.PermOrgEdit, shared.PermOrgView)
	chief := p.signIn("chief")
	chief.tell("/settings/integrations", url.Values{"provider": {"whatsapp"}, "name": {"B"}, "secret": {strings.Replace(phoneSecret, `"appsecret"`, `"theirs"`, 1)}})
	theirs := p.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, elsewhere)
	p.exec(`UPDATE connector_connections SET status='healthy' WHERE id=$1`, theirs)
	budi := p.user("budi", p.company, "sales.order.view")
	budiPage := p.signIn("budi")
	silent := func(why string) {
		t.Helper()
		sent := len(p.api.sent)
		p.tell(kind, why)
		p.run()
		require.Len(t, p.api.sent, sent, why)
		require.Contains(t, p.see(p.ayu, "/settings/notices"), "You have written STOP", why)
	}
	older := func() {
		p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 hours' WHERE connection_id=$1`, p.connection)
	}

	// A START of another company, dated far ahead: neither this STOP nor the next one is undone, and no code goes there.
	p.write(elsewhere, theirs, "theirs", p.number, "START", far)
	p.write(p.company, p.connection, "appsecret", p.number, "STOP", time.Now())
	p.write(elsewhere, theirs, "theirs", p.number, "START", far)
	silent("lifted by another company")
	require.Contains(t, p.say(budiPage, page, "number", p.typed, "agree", "on"), "STOP was written from this number")

	// START to the company that got the STOP allows codes, and brings no old proof to life.
	p.write(p.company, p.connection, "appsecret", p.number, "START", far)
	silent("START from the phone")
	older()
	p.prove(budiPage, p.typed)
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM user_numbers WHERE user_id=$1 AND number=$2`, budi, p.number))
	silent("somebody else has the number now")

	// A new code of her own does, also after a STOP that another company dates far ahead: it counts as of now.
	p.write(elsewhere, theirs, "theirs", p.number, "STOP", far)
	silent("STOP in another company")
	older()
	require.Contains(t, p.say(p.ayu, page+"/restart"), "A code is on its way")
	p.run()
	require.Contains(t, p.say(p.ayu, page+"/prove", "code", said(p.api.sent[len(p.api.sent)-1])[0]), "Your number is confirmed")
	sent := len(p.api.sent)
	p.tell(kind, "again")
	p.run()
	require.Len(t, p.api.sent, sent+1)
	p.write(p.company, p.connection, "appsecret", p.number, "STOP", time.Now().Add(2*time.Second))
	silent("a real STOP after all of that")
}

// TestNothingIsLeftOfSomebodyWhoIsRemoved: the command that waited with their number and a text goes with their messages.
func TestNothingIsLeftOfSomebodyWhoIsRemoved(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	p.wants(notifications.TypeWorkOrderAssigned, "whatsapp")
	p.tell(notifications.TypeWorkOrderAssigned, "one")
	left := func() int64 {
		return p.id(`SELECT COUNT(*) FROM connector_outbox_commands WHERE connection_id=$1 AND payload::text LIKE '%'||$2||'%'`, p.connection, p.number)
	}
	require.EqualValues(t, 1, left())
	p.exec(`DELETE FROM phone_messages WHERE user_id=$1`, p.ayuID)
	asked := p.api.asked
	require.NoError(t, p.worker.Run(t.Context()))
	require.Zero(t, left())
	p.run()
	require.Equal(t, asked, p.api.asked)
	require.Zero(t, p.id(`SELECT COUNT(*) FROM connector_outbox_commands WHERE connection_id=$1 AND state='pending'`, p.connection))
}

// TestCodesToAStranger: whoever has written STOP gets none, also if nobody has ever confirmed the number, and nobody gets many
// because several ask, in whichever company.
func TestCodesToAStranger(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	const page = "/settings/notices/number"
	number, stranger := aNumber()
	var others []*sweepClient
	for i := range 5 {
		name := fmt.Sprint("colleague", i)
		p.user(name, p.company, "sales.order.view")
		others = append(others, p.signIn(name))
	}
	older := func() {
		p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 minutes' WHERE connection_id=$1`, p.connection)
	}
	before := len(p.api.sent)
	for i, c := range others {
		answer := p.say(c, page, "number", stranger, "agree", "on")
		if i < 3 {
			require.Contains(t, answer, "A code is on its way", i)
			require.Contains(t, p.say(others[4], page, "number", stranger, "agree", "on"), "Too many codes", "within a minute")
		} else {
			require.Contains(t, answer, "Too many codes", "three in an hour, whoever asks")
		}
		p.run()
		older()
	}
	require.Len(t, p.api.sent, before+3)

	p.exec(`UPDATE phone_messages SET created_at=created_at-INTERVAL '2 hours' WHERE connection_id=$1`, p.connection)
	write := func(word string, at time.Time) {
		require.Equal(t, http.StatusAccepted, p.hear("messages", object{"metadata": object{"phone_number_id": "1001"}, "messages": []object{{"from": number, "id": word, "timestamp": fmt.Sprint(at.Unix()), "type": "text", "text": object{"body": word}}}}))
		p.run()
	}
	now := time.Now()
	write("Stop", now)
	for _, c := range others {
		require.Contains(t, p.say(c, page, "number", stranger, "agree", "on"), "STOP was written from this number")
	}
	p.run()
	require.Len(t, p.api.sent, before+3)
	require.EqualValues(t, 1, p.id(`SELECT COUNT(*) FROM stopped_numbers WHERE number_hash=$1`, connectors.NumberHash(number)))
	write("start", now.Add(2*time.Second))
	require.Contains(t, p.say(others[0], page, "number", stranger, "agree", "on"), "A code is on its way", "its owner says so")
}

// TestTheLimitOfTheMonth: several at once do not get past it, and codes and messages without an answer count.
func TestTheLimitOfTheMonth(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	const kind = notifications.TypeWorkOrderAssigned
	p.wants(kind, "whatsapp")
	p.api.fault = func() (int, object, bool) { return -1, nil, false }
	p.tell(kind, "unclear")
	p.run()
	require.Equal(t, "FAILED UNCLEAR", p.state())
	p.api.fault = nil
	p.exec(`UPDATE messaging_settings SET month_limit=4 WHERE connection_id=$1`, p.connection) // two are used: that one, and the code
	sender := messaging.NewSender(p.pool, ourAddress)
	var running sync.WaitGroup
	var full, sent atomic.Int64
	for i := range 12 {
		running.Go(func() {
			switch err := sender.EnqueueMessage(t.Context(), notifications.OutboundMessage{RecipientID: p.ayuID, CompanyID: p.company, Kind: kind, Title: "x", DedupeKey: fmt.Sprint("at once", i)}); {
			case err == nil:
				sent.Add(1)
			case errors.Is(err, notifications.ErrNoWay):
				full.Add(1)
			default:
				t.Error(err)
			}
		})
	}
	running.Wait()
	require.Equal(t, []int64{2, 10}, []int64{sent.Load(), full.Load()})
	require.Contains(t, p.see(p.boss, p.page), "The limit of this month is reached")
}

// TestWhatIsNotForALockedPhone: cash, personnel, security and access come by email until the company chooses a template for them.
func TestWhatIsNotForALockedPhone(t *testing.T) {
	p := newPhoneSuite(t)
	p.ready()
	const kind = notifications.TypeCashForecastLow
	require.NotContains(t, p.see(p.ayu, "/settings/notices"), `name="whatsapp" value="`+kind)
	require.Contains(t, p.see(p.ayu, "/settings/notices"), "can be read on a locked screen")
	p.exec(`INSERT INTO notification_preferences(user_id,notification_type,in_app_enabled,email_enabled,whatsapp_enabled) VALUES($1,$2,FALSE,FALSE,TRUE)`, p.ayuID, kind)
	p.tell(kind, "one")
	require.Equal(t, "none", p.state())
	require.Len(t, *p.mails, 1)
	require.Contains(t, p.switchOn("template:"+kind, "odyssey_notice|id"), "Saved")
	require.Contains(t, p.see(p.ayu, "/settings/notices"), `name="whatsapp" value="`+kind)
	p.tell(kind, "two")
	p.run()
	require.Equal(t, "ACCEPTED", p.state())
}

// TestMessagesAreServedByFullOnly: no provider can reach the other profiles.
func TestMessagesAreServedByFullOnly(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "v0.11-finance"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			company, _, _ := f.company("A")
			f.user("boss", company, shared.PermOrgEdit, shared.PermOrgView)
			boss := f.signIn("boss")
			for _, path := range []string{"/settings/notices/number", "/settings/notices/number/prove", "/settings/integrations/1/messages"} {
				require.Equal(t, http.StatusNotFound, boss.do(http.MethodPost, path, nil, nil).Code, path)
			}
			require.Equal(t, http.StatusNotFound, boss.do(http.MethodGet, "/webhooks/connectors/1/1", nil, nil).Code)
			require.NotContains(t, boss.do(http.MethodGet, "/settings/notices", nil, nil).Body.String(), "WhatsApp")
		})
	}
}
