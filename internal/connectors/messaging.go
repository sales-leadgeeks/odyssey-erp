package connectors

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// MessagingType is the type of connections through which messages go to phones.
const MessagingType = "messaging"

// SendMessage is the command that sends a message to a phone. Its payload is a PhoneMessage.
const SendMessage = "messaging.send"

// What a provider of messages says afterwards. The first four have a MessageNews, the others a StopNews, twice, and a TemplateNews.
const (
	MessageSent      = "messaging.sent"
	MessageDelivered = "messaging.delivered"
	MessageRead      = "messaging.read"
	MessageFailed    = "messaging.failed"
	MessagesStopped  = "messaging.stopped"
	MessagesResumed  = "messaging.resumed"
	TemplateChanged  = "messaging.template"
)

// Messenger is what the adapter of a provider of messages can do besides sending them.
type Messenger interface {
	// Number says how people see the number that the messages come from.
	Number(ctx context.Context, conn *Connection) (SenderNumber, error)
	// Templates lists the texts that the provider has, whatever has become of them.
	Templates(ctx context.Context, conn *Connection) ([]MessageTemplate, error)
	// CallbackWord is what the provider has to know to check our address, see AddressChecker.
	CallbackWord(conn *Connection) (string, error)
}

// AddressChecker is an adapter whose provider checks by GET that an address is ours, before it sends anything there.
type AddressChecker interface {
	// CheckAddress returns what the provider wants to hear, or ErrInvalidSignature if somebody else asks.
	CheckAddress(conn *Connection, query url.Values) (string, error)
}

// AddressNotes remembers when the provider of a connection has checked its address.
type AddressNotes interface {
	AddressChecked(ctx context.Context, conn Connection) error
}

// Discreet is an adapter whose notices contain what people write and who they are. Only the rest is stored.
type Discreet interface {
	WithoutPeople(payload []byte) []byte
}

// SenderNumber is a number of a company, as people see it.
type SenderNumber struct {
	Shown   string // +62 21 …
	Name    string
	Quality string // GREEN, YELLOW, RED, or something else if it is not known
}

// TemplateApproved is the state of a template with which messages can be sent.
const TemplateApproved = "APPROVED"

// MessageTemplate is a text that the provider has checked, with gaps for what differs.
type MessageTemplate struct {
	Name     string           `json:"name"`
	Language string           `json:"language"`
	Category string           `json:"category"` // UTILITY, AUTHENTICATION, MARKETING
	Status   string           `json:"status"`   // TemplateApproved, or what the provider calls it
	Reason   string           `json:"reason,omitempty"`
	Named    bool             `json:"named,omitempty"` // the gaps have names, and not numbers
	Header   string           `json:"header,omitempty"`
	Media    string           `json:"media,omitempty"` // IMAGE, VIDEO, DOCUMENT or LOCATION instead of a header with text
	Body     string           `json:"body"`
	Footer   string           `json:"footer,omitempty"`
	Buttons  []TemplateButton `json:"buttons,omitempty"`
	Other    bool             `json:"other,omitempty"` // it has a part that is not known here
}

// TemplateButton is a button under a message.
type TemplateButton struct {
	Kind string `json:"kind"` // URL, OTP, QUICK_REPLY, PHONE_NUMBER, …
	Text string `json:"text"`
	URL  string `json:"url,omitempty"` // with a gap at its end, or none
}

// PhoneMessage is what a message says, and to whom.
type PhoneMessage struct {
	Message  int64           `json:"message"` // its number here, which the provider repeats in its news
	To       string          `json:"to,omitempty"`
	Template string          `json:"template,omitempty"`
	Language string          `json:"language,omitempty"`
	Values   []TemplateValue `json:"values,omitempty"` // for the gaps of the body
	Button   *ButtonValue    `json:"button,omitempty"`
}

// TemplateValue fills a gap. Name is empty if the gaps have numbers; then the order counts.
type TemplateValue struct {
	Name string `json:"name,omitempty"`
	Text string `json:"text"`
}

// ButtonValue fills the gap in the address of a button.
type ButtonValue struct {
	Index int    `json:"index"`
	Text  string `json:"text"`
}

// MessageNews is what a provider says about a message.
type MessageNews struct {
	Message  int64     `json:"message,omitempty"`     // its number here, if the provider repeats it
	Provider string    `json:"provider_id,omitempty"` // its number there
	At       time.Time `json:"at"`
	Reason   string    `json:"reason,omitempty"` // of a failure, one of those below
	Code     int       `json:"code,omitempty"`
	Said     string    `json:"said,omitempty"`
	Category string    `json:"category,omitempty"` // by which the provider bills it
	Billed   *bool     `json:"billed,omitempty"`
}

// StopNews says that somebody does not want messages any more, or that codes may be sent to them again.
type StopNews struct {
	Number string    `json:"number_hash"` // see NumberHash
	At     time.Time `json:"at"`
}

// TemplateNews says what has become of a template.
type TemplateNews struct {
	Name     string `json:"name"`
	Language string `json:"language"`
	Status   string `json:"status"`
	Reason   string `json:"reason,omitempty"`
}

// Why a message was not sent, or did not arrive.
const (
	ReasonToken     = "TOKEN"     // the provider does not know us any more, or does not let us do this
	ReasonPayment   = "PAYMENT"   // the account cannot pay
	ReasonAccount   = "ACCOUNT"   // the account or its number is blocked or not ready
	ReasonLimit     = "LIMIT"     // too many messages from this number
	ReasonPair      = "PAIR"      // too many messages to this person
	ReasonTemplate  = "TEMPLATE"  // the text is gone, or does not fit what was filled in
	ReasonRecipient = "RECIPIENT" // the number has no account, or cannot get it
	ReasonStopped   = "STOPPED"   // the person has told the provider that they want no such messages
	ReasonHeld      = "HELD"      // the provider has decided not to deliver it
	ReasonAsleep    = "ASLEEP"    // the phone was off for too long
	ReasonLate      = "LATE"      // it could not be sent for so long that it went another way
	ReasonServer    = "SERVER"    // the provider does not work
	ReasonUnclear   = "UNCLEAR"   // nobody knows whether it was sent
	ReasonOff       = "OFF"       // the company has switched messages off since
	ReasonWithdrawn = "WITHDRAWN" // the number is not that of the person any more, or they do not work there
	ReasonOther     = "OTHER"
)

// MessageFailure is the error of a message that was not sent. It never becomes a letter to those who look after the
// connection: whoever has sent the message goes another way.
type MessageFailure struct {
	Reason string
	Code   int // of the provider
	Said   string
	Again  time.Duration // after which it can be tried again; 0: never
}

func (f *MessageFailure) Error() string { return f.Said }

// Is says that nothing was sent, unless that is not clear.
func (f *MessageFailure) Is(target error) bool {
	return target == ErrRefused && f.Reason != ReasonUnclear
}

// Answer is kept with the command.
func (f *MessageFailure) Answer() []byte {
	kept, _ := json.Marshal(MessageAnswer{Reason: f.Reason, Code: f.Code})
	return kept
}

// MessageAnswer is what is kept of the answer to a SendMessage: the number that the provider gives the message, or why there is none.
type MessageAnswer struct {
	ID     string `json:"id,omitempty"`
	Reason string `json:"reason,omitempty"`
	Code   int    `json:"code,omitempty"`
}

// NumberHash is how news name a number: they are kept for longer than anybody needs to know whose they were.
func NumberHash(number string) string {
	sum := sha256.Sum256([]byte(number))
	return hex.EncodeToString(sum[:])
}

// Sender is a connection through which messages go to phones. Its errors name no secret.
type Sender struct {
	Connection Connection
	adapter    Messenger
	vault      *shared.Vault
}

// Sender opens a connection of a company to a provider of messages, also one that is switched off: its page shows it.
func (s *Service) Sender(ctx context.Context, companyID, connectionID int64) (*Sender, error) {
	conn, err := s.repo.GetConnection(ctx, companyID, connectionID)
	if err != nil {
		return nil, err
	}
	adapter, err := s.registry.GetAdapter(conn.Provider)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnknownProvider, err)
	}
	messenger, ok := adapter.(Messenger)
	if !ok {
		return nil, fmt.Errorf("%w: %q sends no messages", ErrUnknownProvider, conn.Provider)
	}
	return &Sender{Connection: conn, adapter: messenger, vault: s.vault}, nil
}

func (s *Sender) clean(err error) error { return withoutSecretsIn(s.vault, &s.Connection, err) }

// withoutSecretsIn takes the secrets out of an error, which stays of the kind that it was.
func withoutSecretsIn(vault *shared.Vault, conn *Connection, err error) error {
	if err == nil {
		return nil
	}
	if text := withoutSecrets(vault, conn, err.Error()); text != err.Error() {
		return hidden{text, err}
	}
	return err
}

// hidden is an error whose own text must not be seen.
type hidden struct {
	text string
	err  error
}

func (h hidden) Error() string        { return h.text }
func (h hidden) Is(target error) bool { return errors.Is(h.err, target) }
func (h hidden) As(target any) bool {
	failure, ok := target.(**MessageFailure)
	if !ok || !errors.As(h.err, failure) {
		return false
	}
	clean := **failure
	clean.Said = h.text
	*failure = &clean
	return true
}

// Number says how people see the number that the messages come from.
func (s *Sender) Number(ctx context.Context) (SenderNumber, error) {
	number, err := s.adapter.Number(ctx, &s.Connection)
	return number, s.clean(err)
}

// Templates lists the texts that the provider has.
func (s *Sender) Templates(ctx context.Context) ([]MessageTemplate, error) {
	templates, err := s.adapter.Templates(ctx, &s.Connection)
	return templates, s.clean(err)
}

// CallbackWord is what the provider has to know to check our address.
func (s *Sender) CallbackWord() (string, error) {
	word, err := s.adapter.CallbackWord(&s.Connection)
	return word, s.clean(err)
}
