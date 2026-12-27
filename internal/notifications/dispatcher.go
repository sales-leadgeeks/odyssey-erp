package notifications

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"net/url"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type PreferenceStore interface {
	Channels(context.Context, int64, string) (Channels, error)
	UserEmail(context.Context, int64) (string, error)
	UserPhone(context.Context, int64) (string, error)
}

type Email struct {
	To, Subject, Body string
	CorrelationID     string
}
type EmailEnqueuer interface {
	EnqueueEmail(context.Context, Email) error
}

type Dispatcher struct {
	service   *Service
	prefs     PreferenceStore
	email     EmailEnqueuer
	messaging MessagingEnqueuer
	baseURL   string
}

// LinkTo lets emails lead to what they are about. baseURL is the address of the application on the internet; without
// it they have no link.
func (d *Dispatcher) LinkTo(baseURL string) *Dispatcher {
	d.baseURL = strings.TrimRight(baseURL, "/")
	return d
}

// emailBody is the text of a message as HTML, which emails are. Names in it are what somebody wrote.
func (d *Dispatcher) emailBody(msg Message) string {
	body := "<p>" + strings.ReplaceAll(html.EscapeString(string(msg.Body)), "\n", "<br>") + "</p>"
	if d.baseURL == "" || !strings.HasPrefix(msg.URL, "/") {
		return body
	}
	return body + `<p><a href="` + html.EscapeString(d.baseURL+msg.URL) + `">Buka di Odyssey / Open in Odyssey</a></p>`
}

type OutboundMessage struct {
	RecipientID   int64
	To            string
	Content       string
	Channel       string // "sms" or "whatsapp"
	CorrelationID string
}

type MessagingEnqueuer interface {
	EnqueueMessage(context.Context, OutboundMessage) error
}

func NewDispatcher(service *Service, prefs PreferenceStore, email EmailEnqueuer, messaging MessagingEnqueuer) *Dispatcher {
	return &Dispatcher{service: service, prefs: prefs, email: email, messaging: messaging}
}

// SetMessaging adds the way to send SMS and WhatsApp messages.
func (d *Dispatcher) SetMessaging(messaging MessagingEnqueuer) { d.messaging = messaging }

// ErrNoWay is returned by a MessagingEnqueuer that cannot reach the recipient at all, as nothing is connected. Trying again
// does not help.
var ErrNoWay = errors.New("notifications: no way to send this message")

// toldStore remembers whom a notice has reached. The repository is one.
type toldStore interface {
	Told(ctx context.Context, recipientID int64, notificationType, dedupeKey string) (bool, error)
	RememberTold(ctx context.Context, recipientID int64, notificationType, dedupeKey string) error
}

// aboutMessages are notices that say that messages do not get through, among others. They would not either.
var aboutMessages = map[string]bool{TypeConnectorDeadLetter: true, TypeConnectionFails: true, TypeEventsParked: true}

// workplaces knows who works in several companies. The repository is one.
type workplaces interface {
	// CompanyToSay is the name of a company for somebody who works in others as well, and empty for anybody else.
	CompanyToSay(ctx context.Context, recipientID, companyID int64) (string, error)
}

// Dispatch tells somebody something, once for each key, in the ways that they have chosen. After an error it can be called
// again: whoever was reached is not told a second time.
func (d *Dispatcher) Dispatch(ctx context.Context, msg Message) error {
	return d.DispatchTogether(ctx, "", "", []Message{msg})
}

// together is the type under which the one email of an occasion is remembered.
const together = "one_email"

// DispatchTogether tells somebody several things at once: in the app each is a notice of its own, and all of them are one
// email with this subject. Which of them come by email is chosen for each kind. There is one email for each occasion, unless
// that is empty: what comes up later stands in the app only.
func (d *Dispatcher) DispatchTogether(ctx context.Context, subject, occasion string, msgs []Message) error {
	told, remembers := d.prefs.(toldStore)
	var news, mailed []Message
	var one int64 // the notice in the app that goes with the email, if it is about one thing
	for _, msg := range msgs {
		if msg.RecipientID <= 0 || msg.RecipientID != msgs[0].RecipientID || msg.DedupeKey == "" || msg.Type == "" || msg.Title == "" {
			return ErrInvalidNotification
		}
		if remembers {
			if done, err := told.Told(ctx, msg.RecipientID, msg.Type, msg.DedupeKey); err != nil {
				return err
			} else if done {
				continue
			}
		}
		channels, err := d.channels(ctx, msg)
		if err != nil {
			return err
		}
		if msg.Title, err = d.titleFor(ctx, msg); err != nil {
			return err
		}
		id, err := d.inAppAndByPhone(ctx, msg, channels)
		if err != nil {
			return err
		}
		if news = append(news, msg); channels.Email && d.email != nil {
			mailed, one = append(mailed, msg), id
		}
	}
	if len(mailed) > 0 && occasion != "" && remembers {
		if sent, err := told.Told(ctx, mailed[0].RecipientID, together, occasion); err != nil {
			return err
		} else if sent {
			mailed = nil
		}
	}
	if len(mailed) > 0 {
		if err := d.mail(ctx, subject, occasion, mailed, one); err != nil {
			return err
		}
		if occasion != "" && remembers {
			if err := told.RememberTold(ctx, mailed[0].RecipientID, together, occasion); err != nil {
				return err
			}
		}
	}
	if remembers {
		for _, msg := range news {
			if err := told.RememberTold(ctx, msg.RecipientID, msg.Type, msg.DedupeKey); err != nil {
				return err
			}
		}
	}
	return nil
}

// channels are the ways that somebody has chosen for a kind. Nobody can switch off the kinds about their own security,
// also not whoever has got into their account and writes a choice of theirs past the page.
func (d *Dispatcher) channels(ctx context.Context, msg Message) (Channels, error) {
	channels, err := d.prefs.Channels(ctx, msg.RecipientID, msg.Type)
	if always[msg.Type] {
		channels.InApp, channels.Email = true, true
	}
	return channels, err
}

// titleFor names the company for somebody who works in several: they have the same documents in each.
func (d *Dispatcher) titleFor(ctx context.Context, msg Message) (string, error) {
	places, ok := d.prefs.(workplaces)
	if msg.CompanyID == 0 { // a link to a list says which company it is about
		if page, err := url.Parse(msg.URL); err == nil {
			msg.CompanyID = shared.FormID(page.Query().Get("company"))
		}
	}
	if !ok || msg.CompanyID <= 0 {
		return msg.Title, nil
	}
	company, err := places.CompanyToSay(ctx, msg.RecipientID, msg.CompanyID)
	if err != nil || company == "" {
		return msg.Title, err
	}
	return AddToBoth(msg.Title, " · "+string(Plain(company))), nil
}

// AddToBoth adds something to a text, on both sides if it is in both languages: a page shows one of them.
func AddToBoth(text, more string) string {
	if indonesian, english, both := strings.Cut(text, " / "); both {
		return indonesian + more + " / " + english + more
	}
	return text + more
}

// inAppAndByPhone returns the notice in the app, or 0 if there is none.
func (d *Dispatcher) inAppAndByPhone(ctx context.Context, msg Message, channels Channels) (id int64, err error) {
	create := func() error {
		created, err := d.service.Create(ctx, Notification{RecipientID: msg.RecipientID, DedupeKey: msg.DedupeKey, Type: msg.Type, Title: msg.Title, Body: string(msg.Body), URL: msg.URL})
		id = created.ID
		return err
	}
	if channels.InApp {
		if err := create(); err != nil {
			return 0, err
		}
	}
	if channels.SMS || channels.WhatsApp {
		err := d.message(ctx, msg, channels, id)
		if errors.Is(err, ErrNoWay) { // whoever wants nothing else finds it here
			if err = nil; !channels.InApp && !channels.Email {
				err = create()
			}
		}
		if err != nil {
			return id, err
		}
	}
	return id, nil
}

// mail queues one email about these things.
func (d *Dispatcher) mail(ctx context.Context, subject, occasion string, msgs []Message, notificationID int64) error {
	address, err := d.prefs.UserEmail(ctx, msgs[0].RecipientID)
	if err != nil {
		return err
	}
	mail := Email{To: address, Subject: msgs[0].Title, Body: d.emailBody(msgs[0]), CorrelationID: correlation("email", notificationID, msgs[0])}
	if occasion != "" { // the queue takes one, too, if somebody stops the worker before it has noted that
		mail.CorrelationID = fmt.Sprintf("notifications-email-%d-%x", msgs[0].RecipientID, sha256.Sum256([]byte(occasion)))
	}
	if len(msgs) > 1 {
		var body strings.Builder
		for _, msg := range msgs {
			body.WriteString("<h3>" + html.EscapeString(msg.Title) + "</h3>" + d.emailBody(msg))
		}
		mail.Subject, mail.Body = subject, body.String()
	}
	return d.email.EnqueueEmail(ctx, mail)
}

// correlation names what goes out for a notice, so that a queue takes it once.
func correlation(kind string, notificationID int64, msg Message) string {
	if notificationID > 0 {
		return fmt.Sprintf("notification-%s-%d", kind, notificationID)
	}
	return fmt.Sprintf("notification-%s-%x", kind, sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", msg.RecipientID, msg.Type, msg.DedupeKey))))
}

// message sends an SMS or a WhatsApp message.
func (d *Dispatcher) message(ctx context.Context, msg Message, channels Channels, notificationID int64) error {
	if d.messaging == nil || aboutMessages[msg.Type] {
		return ErrNoWay
	}
	phone, err := d.prefs.UserPhone(ctx, msg.RecipientID)
	if err != nil {
		return err
	}
	if phone == "" {
		return ErrNoWay
	}
	channel := "sms"
	if channels.WhatsApp {
		channel = "whatsapp"
	}
	return d.messaging.EnqueueMessage(ctx, OutboundMessage{RecipientID: msg.RecipientID, To: phone, Content: msg.Title + "\n\n" + string(msg.Body), Channel: channel, CorrelationID: correlation("msg", notificationID, msg)})
}

func InvoiceIssued(recipientID, invoiceID int64, number string) Message {
	return Message{RecipientID: recipientID, DedupeKey: fmt.Sprintf("invoice:%d", invoiceID), Type: TypeInvoiceIssued, Title: "Invoice issued", Body: Plain(fmt.Sprintf("Invoice %s has been issued.", number)), URL: fmt.Sprintf("/finance/ar/invoices/%d", invoiceID)}
}
func ApprovalRequested(recipientID, poID int64, number string) Message {
	return Message{RecipientID: recipientID, DedupeKey: fmt.Sprintf("purchase-order:%d", poID), Type: TypeApprovalRequested, Title: "Approval requested", Body: Plain(fmt.Sprintf("Purchase order %s is awaiting approval.", number)), URL: fmt.Sprintf("/procurement/pos/%d", poID)}
}

// PasswordGiven tells somebody that a person who manages accounts has given them a new password.
func PasswordGiven(recipientID int64, eventID string) Message {
	return Message{RecipientID: recipientID, DedupeKey: "password-given:" + eventID, Type: TypePasswordReset, Title: "Password baru dari pengelola akun / New password from whoever manages accounts",
		Body: "Pengelola akun membuat password baru untuk Anda dan akan memberikannya. Bila Anda tidak memintanya, tanyakan. / Somebody who manages accounts has made a new password for you, and will give it to you. If you did not ask for it, ask them.", URL: "/settings"}
}

// IdentityLinked tells the owner of an account that an identity of a provider may sign in to it from now on.
func IdentityLinked(recipientID int64, email, eventID string) Message {
	return Message{RecipientID: recipientID, DedupeKey: "identity-linked:" + eventID, Type: TypePasswordReset, Title: "Akun Anda terhubung dengan penyedia identitas / Your account was linked with an identity provider",
		Body: "Mulai sekarang " + Plain(email) + " dapat masuk ke akun Anda. Bila itu bukan Anda, beri tahu pengelola akun. / From now on " + Plain(email) + " can sign in to your account. If that is not you, tell whoever manages accounts.", URL: "/auth/mfa/setup"}
}

func ReportDelivered(recipientID, reportID int64) Message {
	return Message{RecipientID: recipientID, DedupeKey: fmt.Sprintf("report:%d", reportID), Type: TypeReportDelivered, Title: "Report delivered", Body: "Your report is ready to download.", URL: fmt.Sprintf("/board-packs/%d", reportID)}
}
func PasswordReset(recipientID int64, eventID string) Message {
	return Message{RecipientID: recipientID, DedupeKey: "password-change:" + eventID, Type: TypePasswordReset, Title: "Password changed", Body: "Your Odyssey password was changed successfully.", URL: "/settings"}
}
