package notifications

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"strings"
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
	body := "<p>" + strings.ReplaceAll(html.EscapeString(msg.Body), "\n", "<br>") + "</p>"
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

// Dispatch tells somebody something, once for each key, in the ways that they have chosen. After an error it can be called
// again: whoever was reached is not told a second time.
func (d *Dispatcher) Dispatch(ctx context.Context, msg Message) error {
	if msg.RecipientID <= 0 || msg.DedupeKey == "" || msg.Type == "" || msg.Title == "" {
		return ErrInvalidNotification
	}
	told, remembers := d.prefs.(toldStore)
	if remembers {
		if done, err := told.Told(ctx, msg.RecipientID, msg.Type, msg.DedupeKey); err != nil || done {
			return err
		}
	}
	channels, err := d.prefs.Channels(ctx, msg.RecipientID, msg.Type)
	if err != nil {
		return err
	}
	var notificationID int64
	create := func() error {
		created, err := d.service.Create(ctx, Notification{RecipientID: msg.RecipientID, DedupeKey: msg.DedupeKey, Type: msg.Type, Title: msg.Title, Body: msg.Body, URL: msg.URL})
		notificationID = created.ID
		return err
	}
	if channels.InApp {
		if err := create(); err != nil {
			return err
		}
	}
	if channels.Email && d.email != nil {
		address, err := d.prefs.UserEmail(ctx, msg.RecipientID)
		if err != nil {
			return err
		}
		if err := d.email.EnqueueEmail(ctx, Email{To: address, Subject: msg.Title, Body: d.emailBody(msg), CorrelationID: correlation("email", notificationID, msg)}); err != nil {
			return err
		}
	}
	if channels.SMS || channels.WhatsApp {
		err := d.message(ctx, msg, channels, notificationID)
		if errors.Is(err, ErrNoWay) { // whoever wants nothing else finds it here
			if err = nil; !channels.InApp && !channels.Email {
				err = create()
			}
		}
		if err != nil {
			return err
		}
	}
	if remembers {
		return told.RememberTold(ctx, msg.RecipientID, msg.Type, msg.DedupeKey)
	}
	return nil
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
	return d.messaging.EnqueueMessage(ctx, OutboundMessage{RecipientID: msg.RecipientID, To: phone, Content: msg.Title + "\n\n" + msg.Body, Channel: channel, CorrelationID: correlation("msg", notificationID, msg)})
}

func InvoiceIssued(recipientID, invoiceID int64, number string) Message {
	return Message{RecipientID: recipientID, DedupeKey: fmt.Sprintf("invoice:%d", invoiceID), Type: TypeInvoiceIssued, Title: "Invoice issued", Body: fmt.Sprintf("Invoice %s has been issued.", number), URL: fmt.Sprintf("/finance/ar/invoices/%d", invoiceID)}
}
func ApprovalRequested(recipientID, poID int64, number string) Message {
	return Message{RecipientID: recipientID, DedupeKey: fmt.Sprintf("purchase-order:%d", poID), Type: TypeApprovalRequested, Title: "Approval requested", Body: fmt.Sprintf("Purchase order %s is awaiting approval.", number), URL: fmt.Sprintf("/procurement/pos/%d", poID)}
}

// PasswordGiven tells somebody that a person who manages accounts has given them a new password.
func PasswordGiven(recipientID int64, eventID string) Message {
	return Message{RecipientID: recipientID, DedupeKey: "password-given:" + eventID, Type: TypePasswordReset, Title: "Password baru dari pengelola akun / New password from whoever manages accounts",
		Body: "Pengelola akun membuat password baru untuk Anda dan akan memberikannya. Bila Anda tidak memintanya, tanyakan. / Somebody who manages accounts has made a new password for you, and will give it to you. If you did not ask for it, ask them.", URL: "/settings"}
}

// IdentityLinked tells the owner of an account that an identity of a provider may sign in to it from now on.
func IdentityLinked(recipientID int64, email, eventID string) Message {
	return Message{RecipientID: recipientID, DedupeKey: "identity-linked:" + eventID, Type: TypePasswordReset, Title: "Akun Anda terhubung dengan penyedia identitas / Your account was linked with an identity provider",
		Body: "Mulai sekarang " + email + " dapat masuk ke akun Anda. Bila itu bukan Anda, beri tahu pengelola akun. / From now on " + email + " can sign in to your account. If that is not you, tell whoever manages accounts.", URL: "/auth/mfa/setup"}
}

func ReportDelivered(recipientID, reportID int64) Message {
	return Message{RecipientID: recipientID, DedupeKey: fmt.Sprintf("report:%d", reportID), Type: TypeReportDelivered, Title: "Report delivered", Body: "Your report is ready to download.", URL: fmt.Sprintf("/board-packs/%d", reportID)}
}
func PasswordReset(recipientID int64, eventID string) Message {
	return Message{RecipientID: recipientID, DedupeKey: "password-change:" + eventID, Type: TypePasswordReset, Title: "Password changed", Body: "Your Odyssey password was changed successfully.", URL: "/settings"}
}
