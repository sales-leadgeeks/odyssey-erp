// Package whatsapp sends messages through the WhatsApp Cloud API of Meta.
package whatsapp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Adapter is the connection to WhatsApp.
type Adapter struct {
	logger  *slog.Logger
	options connectors.ProviderOptions
}

var (
	_ connectors.ProviderAdapter = (*Adapter)(nil)
	_ connectors.Messenger       = (*Adapter)(nil)
	_ connectors.AddressChecker  = (*Adapter)(nil)
	_ connectors.Discreet        = (*Adapter)(nil)
)

// NewAdapter returns an adapter.
func NewAdapter(logger *slog.Logger, vault *shared.Vault, options ...connectors.ProviderOptions) *Adapter {
	var opts connectors.ProviderOptions
	if len(options) > 0 {
		opts = options[0]
	}
	if opts.Vault == nil {
		opts.Vault = vault
	}
	return &Adapter{logger: logger, options: opts}
}

// Credentials is the secret of a connection.
type Credentials struct {
	AccessToken       string `json:"access_token"`
	PhoneNumberID     string `json:"phone_number_id"`
	BusinessAccountID string `json:"business_account_id"` // that has the templates
	AppSecret         string `json:"app_secret"`          // with which Meta signs its notices
}

func (a *Adapter) credentials(conn *connectors.Connection) (Credentials, error) {
	secret, err := a.options.ResolveSecret(conn)
	if err != nil {
		return Credentials{}, err
	}
	var creds Credentials
	if err := json.Unmarshal([]byte(secret), &creds); err != nil {
		return Credentials{}, errors.New("whatsapp: the secret is not of the form that is shown")
	}
	creds.AccessToken, creds.PhoneNumberID = strings.TrimSpace(creds.AccessToken), strings.TrimSpace(creds.PhoneNumberID)
	creds.BusinessAccountID, creds.AppSecret = strings.TrimSpace(creds.BusinessAccountID), strings.TrimSpace(creds.AppSecret)
	if creds.AccessToken == "" || creds.PhoneNumberID == "" {
		return Credentials{}, errors.New("whatsapp: access_token and phone_number_id are required")
	}
	return creds, nil
}

func (a *Adapter) client(conn *connectors.Connection) (*client, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return nil, err
	}
	return newClient(creds, a.options), nil
}

// account is a client for what belongs to the whole account and not to one of its numbers.
func (a *Adapter) account(conn *connectors.Connection) (*client, error) {
	c, err := a.client(conn)
	if err == nil && c.BusinessAccountID == "" {
		err = shared.NewValidationError("", "Tambahkan business_account_id ke rahasia koneksi ini / Add business_account_id to the secret of this connection")
	}
	return c, err
}

// ValidateConnection implements connectors.ProviderAdapter.
func (a *Adapter) ValidateConnection(_ context.Context, conn *connectors.Connection) error {
	_, err := a.credentials(conn)
	return err
}

// CheckHealth implements connectors.ProviderAdapter.
func (a *Adapter) CheckHealth(ctx context.Context, conn *connectors.Connection) (connectors.ConnectionStatus, error) {
	c, err := a.client(conn)
	if err != nil {
		return connectors.StatusActionRequired, err
	}
	if a.options.DevelopmentMode {
		return connectors.StatusHealthy, nil
	}
	if err := c.get(ctx, "/"+c.PhoneNumberID, url.Values{"fields": {"id"}}, &struct{}{}); err != nil {
		return connectors.StatusActionRequired, err
	}
	return connectors.StatusHealthy, nil
}

// RefreshToken implements connectors.ProviderAdapter. Tokens of a system user do not end.
func (a *Adapter) RefreshToken(context.Context, *connectors.Connection) error {
	return connectors.ErrUnsupportedOperation
}

// Number implements connectors.Messenger.
func (a *Adapter) Number(ctx context.Context, conn *connectors.Connection) (connectors.SenderNumber, error) {
	c, err := a.client(conn)
	if err != nil {
		return connectors.SenderNumber{}, err
	}
	var answer struct {
		Shown   string `json:"display_phone_number"`
		Name    string `json:"verified_name"`
		Quality string `json:"quality_rating"`
	}
	err = c.get(ctx, "/"+c.PhoneNumberID, url.Values{"fields": {"display_phone_number,verified_name,quality_rating"}}, &answer)
	return connectors.SenderNumber{Shown: answer.Shown, Name: answer.Name, Quality: answer.Quality}, err
}

// template is a template as Meta writes it.
type template struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	Category   string `json:"category"`
	Status     string `json:"status"`
	Reason     string `json:"rejected_reason"`
	Gaps       string `json:"parameter_format"`
	Components []struct {
		Type    string `json:"type"`
		Format  string `json:"format"`
		Text    string `json:"text"`
		Buttons []struct {
			Type string `json:"type"`
			Text string `json:"text"`
			URL  string `json:"url"`
		} `json:"buttons"`
	} `json:"components"`
}

// mostTemplates is more than Meta lets an account have in 2026.
const mostTemplates = 10_000

// Templates implements connectors.Messenger.
func (a *Adapter) Templates(ctx context.Context, conn *connectors.Connection) ([]connectors.MessageTemplate, error) {
	c, err := a.account(conn)
	if err != nil {
		return nil, err
	}
	var found []connectors.MessageTemplate
	query := url.Values{"fields": {"name,language,category,status,rejected_reason,parameter_format,components"}, "limit": {"100"}}
	for len(found) < mostTemplates {
		var page struct {
			Data   []template `json:"data"`
			Paging struct {
				Next    string `json:"next"`
				Cursors struct {
					After string `json:"after"`
				} `json:"cursors"`
			} `json:"paging"`
		}
		if err := c.get(ctx, "/"+c.BusinessAccountID+"/message_templates", query, &page); err != nil {
			return nil, err
		}
		for _, one := range page.Data {
			found = append(found, one.neutral())
		}
		if page.Paging.Next == "" || page.Paging.Cursors.After == "" {
			break
		}
		query.Set("after", page.Paging.Cursors.After)
	}
	return found, nil
}

func (t template) neutral() connectors.MessageTemplate {
	out := connectors.MessageTemplate{Name: t.Name, Language: t.Language, Category: strings.ToUpper(t.Category), Status: strings.ToUpper(t.Status), Named: strings.EqualFold(t.Gaps, "NAMED")}
	if t.Reason != "NONE" {
		out.Reason = t.Reason
	}
	for _, part := range t.Components {
		switch strings.ToUpper(part.Type) {
		case "HEADER":
			if format := strings.ToUpper(part.Format); format == "" || format == "TEXT" {
				out.Header = part.Text
			} else {
				out.Media = format
			}
		case "BODY":
			out.Body = part.Text
		case "FOOTER":
			out.Footer = part.Text
		case "BUTTONS":
			for _, button := range part.Buttons {
				out.Buttons = append(out.Buttons, connectors.TemplateButton{Kind: strings.ToUpper(button.Type), Text: button.Text, URL: button.URL})
			}
		default: // a carousel or an offer that ends
			out.Other = true
		}
	}
	return out
}

// CallbackWord implements connectors.Messenger. It follows from the secret with which Meta signs, so that nobody has to
// think of one, and is another one for each connection.
func (a *Adapter) CallbackWord(conn *connectors.Connection) (string, error) {
	creds, err := a.credentials(conn)
	if err != nil {
		return "", err
	}
	if creds.AppSecret == "" {
		return "", shared.NewValidationError("", "Tambahkan app_secret ke rahasia koneksi ini / Add app_secret to the secret of this connection")
	}
	return sign(creds.AppSecret, fmt.Appendf(nil, "odyssey callback %d/%d", conn.CompanyID, conn.ID))[:32], nil
}

// CheckAddress implements connectors.AddressChecker.
func (a *Adapter) CheckAddress(conn *connectors.Connection, query url.Values) (string, error) {
	word, err := a.CallbackWord(conn)
	if err != nil {
		return "", err
	}
	challenge := query.Get("hub.challenge")
	if query.Get("hub.mode") != "subscribe" || !hmac.Equal([]byte(query.Get("hub.verify_token")), []byte(word)) || challenge == "" || len(challenge) > 200 {
		return "", connectors.ErrInvalidSignature
	}
	return challenge, nil
}

// VerifyCallbackSignature verifies the X-Hub-Signature-256 of a notice with the secret of the app.
func (a *Adapter) VerifyCallbackSignature(_ context.Context, conn *connectors.Connection, headers map[string]string, payload []byte) error {
	creds, err := a.credentials(conn)
	if err != nil {
		return err
	}
	if creds.AppSecret == "" {
		return errors.New("whatsapp: app_secret is required for callbacks")
	}
	prefix, encoded, _ := strings.Cut(connectors.Header(headers, "X-Hub-Signature-256"), "=")
	provided, err := hex.DecodeString(encoded)
	if prefix != "sha256" || err != nil || len(provided) != sha256.Size {
		return errors.New("whatsapp: missing or unreadable callback signature")
	}
	mac := hmac.New(sha256.New, []byte(creds.AppSecret))
	_, _ = mac.Write(payload)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return errors.New("whatsapp: callback signature mismatch")
	}
	return nil
}

// ExecuteCommand sends a message. The Cloud API has no key by which it knows one that it has had: what may have been sent
// is not sent again.
func (a *Adapter) ExecuteCommand(ctx context.Context, conn *connectors.Connection, cmd *connectors.OutboxCommand) error {
	if cmd == nil {
		return errors.New("whatsapp: command is required")
	}
	if cmd.CommandType != connectors.SendMessage {
		return errors.New("unsupported command type for whatsapp")
	}
	if cmd.Uncertain {
		return &connectors.MessageFailure{Reason: connectors.ReasonUnclear, Said: "whatsapp: it is not known whether an earlier attempt has worked"}
	}
	if a.options.DevelopmentMode && strings.TrimSpace(conn.SecretRef) == "" {
		a.logger.Info("WhatsApp message simulated in explicit development mode", slog.Int64("company_id", conn.CompanyID))
		return nil
	}
	var message connectors.PhoneMessage
	if err := json.Unmarshal(cmd.Payload, &message); err != nil || message.Message <= 0 || message.To == "" || message.Template == "" || message.Language == "" {
		return &connectors.MessageFailure{Reason: connectors.ReasonOther, Said: "whatsapp: the message is not complete"}
	}
	c, err := a.client(conn)
	if err != nil {
		return &connectors.MessageFailure{Reason: connectors.ReasonToken, Said: err.Error()}
	}
	var answer struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := c.post(ctx, "/"+c.PhoneNumberID+"/messages", written(message), &answer); err != nil {
		return err
	}
	if len(answer.Messages) == 0 || strings.TrimSpace(answer.Messages[0].ID) == "" {
		return &connectors.MessageFailure{Reason: connectors.ReasonUnclear, Said: "whatsapp: the answer has no number of a message"}
	}
	cmd.Payload, err = json.Marshal(connectors.MessageAnswer{ID: known(answer.Messages[0].ID)})
	return err
}

// known is how the number that Meta gives a message is kept: that of the person who gets it is written in it.
func known(id string) string { return connectors.NumberHash(id) }

type object = map[string]any

// written is a message as the Cloud API wants it.
func written(m connectors.PhoneMessage) object {
	parts := []object{}
	if len(m.Values) > 0 {
		var values []object
		for _, value := range m.Values {
			one := object{"type": "text", "text": value.Text}
			if value.Name != "" {
				one["parameter_name"] = value.Name
			}
			values = append(values, one)
		}
		parts = append(parts, object{"type": "body", "parameters": values})
	}
	if m.Button != nil {
		parts = append(parts, object{"type": "button", "sub_type": "url", "index": strconv.Itoa(m.Button.Index), "parameters": []object{{"type": "text", "text": m.Button.Text}}})
	}
	return object{
		"messaging_product": "whatsapp", "recipient_type": "individual", "to": m.To, "type": "template",
		"biz_opaque_callback_data": strconv.FormatInt(m.Message, 10),
		"template":                 object{"name": m.Template, "language": object{"code": m.Language}, "components": parts},
	}
}

// notice is what Meta sends to our address, as far as it is needed. Stored is what this has.
type notice struct {
	Object string  `json:"object"`
	Entry  []entry `json:"entry"`
}

type entry struct {
	ID      string   `json:"id"`
	Changes []change `json:"changes"`
}

type change struct {
	Field string `json:"field"`
	Value struct {
		Metadata struct {
			PhoneNumberID string `json:"phone_number_id"`
		} `json:"metadata"`
		Statuses []status   `json:"statuses,omitempty"`
		Messages []incoming `json:"messages,omitempty"`
		// Of a template.
		Event    string `json:"event,omitempty"`
		Name     string `json:"message_template_name,omitempty"`
		Language string `json:"message_template_language,omitempty"`
		Reason   string `json:"reason,omitempty"`
	} `json:"value"`
}

// moment is a time in seconds, which Meta writes as a text, and its published types as a number.
type moment string

func (m *moment) UnmarshalJSON(text []byte) error {
	*m = moment(strings.Trim(string(text), `"`))
	return nil
}

func (m moment) time() time.Time {
	if seconds, err := strconv.ParseInt(string(m), 10, 64); err == nil && seconds > 0 {
		return time.Unix(seconds, 0).UTC()
	}
	return time.Now().UTC()
}

type status struct {
	ID        string       `json:"id"`
	Status    string       `json:"status"`
	Timestamp moment       `json:"timestamp"`
	Opaque    string       `json:"biz_opaque_callback_data,omitempty"`
	Errors    []graphError `json:"errors,omitempty"`
	Pricing   *struct {
		Billable *bool  `json:"billable,omitempty"`
		Type     string `json:"type,omitempty"`
		Category string `json:"category"`
	} `json:"pricing,omitempty"`
}

type incoming struct {
	ID        string `json:"id"`
	Type      string `json:"type"`
	Timestamp moment `json:"timestamp"`
	From      string `json:"from,omitempty"`
	Text      *struct {
		Body string `json:"body"`
	} `json:"text,omitempty"`
	Button *struct {
		Text string `json:"text"`
	} `json:"button,omitempty"`
	Interactive *struct {
		Reply struct {
			Title string `json:"title"`
		} `json:"button_reply"`
	} `json:"interactive,omitempty"`
}

// wants reports what somebody asks for with one word: no more messages, or messages again.
func (m incoming) wants() string {
	text := ""
	switch {
	case m.Text != nil:
		text = m.Text.Body
	case m.Button != nil:
		text = m.Button.Text
	case m.Interactive != nil:
		text = m.Interactive.Reply.Title
	}
	switch strings.ToUpper(strings.Trim(text, " \t\r\n.,!?*\"'")) {
	case "STOP", "BERHENTI", "UNSUBSCRIBE":
		return connectors.MessagesStopped
	case "START", "MULAI":
		return connectors.MessagesResumed
	}
	return ""
}

// WithoutPeople implements connectors.Discreet: neither what somebody has written nor their number and name are kept.
func (a *Adapter) WithoutPeople(payload []byte) []byte {
	var seen notice
	if json.Unmarshal(payload, &seen) != nil {
		return []byte(`{}`)
	}
	for _, entry := range seen.Entry {
		for _, change := range entry.Changes {
			for i, message := range change.Value.Messages {
				change.Value.Messages[i] = incoming{Type: message.Type, Timestamp: message.Timestamp}
			}
			for i := range change.Value.Statuses {
				one := &change.Value.Statuses[i]
				one.ID = "" // which has the number of the person in it
				for j := range one.Errors {
					one.Errors[j].Message, one.Errors[j].Data.Details = withoutNumbers(one.Errors[j].Message), withoutNumbers(one.Errors[j].Data.Details)
				}
			}
		}
	}
	kept, err := json.Marshal(seen)
	if err != nil {
		return []byte(`{}`)
	}
	return kept
}

var statuses = map[string]string{"sent": connectors.MessageSent, "delivered": connectors.MessageDelivered, "read": connectors.MessageRead, "failed": connectors.MessageFailed}

// TranslateWebhook implements connectors.ProviderAdapter. What people write is not for this program, unless they want no
// more messages.
func (a *Adapter) TranslateWebhook(_ context.Context, conn *connectors.Connection, _ map[string]string, payload []byte) ([]*connectors.CanonicalEvent, error) {
	var seen notice
	if err := json.Unmarshal(payload, &seen); err != nil {
		return nil, fmt.Errorf("whatsapp: invalid webhook payload: %w", err)
	}
	if seen.Object != "whatsapp_business_account" {
		return nil, errors.New("whatsapp: unexpected webhook object")
	}
	creds, err := a.credentials(conn)
	if err != nil {
		return nil, err
	}
	var events []*connectors.CanonicalEvent
	tell := func(kind string, at time.Time, news any) error {
		body, err := json.Marshal(news)
		events = append(events, &connectors.CanonicalEvent{CompanyID: conn.CompanyID, ConnectionID: conn.ID, EventType: kind, EventTime: at, Payload: body})
		return err
	}
	for _, entry := range seen.Entry {
		for _, change := range entry.Changes {
			value := change.Value
			if change.Field == "message_template_status_update" {
				state := strings.ToUpper(value.Event)
				if state == "REINSTATED" {
					state = connectors.TemplateApproved
				}
				err = errors.Join(err, tell(connectors.TemplateChanged, time.Now(), connectors.TemplateNews{Name: value.Name, Language: value.Language, Status: state, Reason: strings.TrimPrefix(value.Reason, "NONE")}))
				continue
			}
			// An account can have several numbers, each with a connection or none.
			if change.Field != "messages" || value.Metadata.PhoneNumberID != creds.PhoneNumberID {
				continue
			}
			for _, one := range value.Statuses {
				if kind := statuses[one.Status]; kind != "" {
					err = errors.Join(err, tell(kind, one.Timestamp.time(), one.news()))
				}
			}
			for _, message := range value.Messages {
				if kind := message.wants(); message.From != "" && kind != "" {
					err = errors.Join(err, tell(kind, message.Timestamp.time(), connectors.StopNews{Number: connectors.NumberHash(message.From), At: message.Timestamp.time()}))
				}
			}
		}
	}
	return events, err
}

func (s status) news() connectors.MessageNews {
	news := connectors.MessageNews{Provider: known(s.ID), At: s.Timestamp.time()}
	news.Message, _ = strconv.ParseInt(s.Opaque, 10, 64)
	if s.Pricing != nil {
		news.Category, news.Billed = strings.ToLower(s.Pricing.Category), s.Pricing.Billable
		if s.Pricing.Type != "" { // which replaces the older one
			billed := s.Pricing.Type == "regular"
			news.Billed = &billed
		}
	}
	if s.Status == "failed" {
		news.Reason = connectors.ReasonOther
		if len(s.Errors) > 0 {
			news.Reason, _ = meaning(s.Errors[0].Code)
			news.Code, news.Said = s.Errors[0].Code, s.Errors[0].said()
		}
	}
	return news
}
