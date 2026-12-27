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

// Morning is the kind of the message that has everything of a morning.
const Morning = "morning"

// OutboundMessage is a notice for the phone of somebody who works here.
type OutboundMessage struct {
	RecipientID int64
	CompanyID   int64  // that it is about, or 0 if that is not known
	Kind        string // of the notice, or Morning
	Title       string
	Body        Text
	URL         string
	DedupeKey   string
	// Instead is the email that goes if the message fails, without its address. It is nil for somebody who gets the same by
	// email anyway. OrNothing is the one that goes if it is not to be sent any more: only what they would not get at all.
	Instead, OrNothing *Email
}

// MessagingEnqueuer sends messages to phones.
type MessagingEnqueuer interface {
	// Way returns nil if a kind of notice of a company can go to the phone of somebody, ErrNoNumber or ErrNoWay.
	Way(ctx context.Context, recipientID, companyID int64, kind string) error
	// EnqueueMessage sends a message once for each key. It returns ErrNoNumber or ErrNoWay if it cannot, and then has done
	// nothing.
	EnqueueMessage(context.Context, OutboundMessage) error
}

func NewDispatcher(service *Service, prefs PreferenceStore, email EmailEnqueuer, messaging MessagingEnqueuer) *Dispatcher {
	return &Dispatcher{service: service, prefs: prefs, email: email, messaging: messaging}
}

// SetMessaging adds the way to phones.
func (d *Dispatcher) SetMessaging(messaging MessagingEnqueuer) { d.messaging = messaging }

// ErrNoWay is returned by a MessagingEnqueuer that cannot reach the recipient now, as nothing is connected, for example. They
// get an email if they would not get the notice at all otherwise. ErrNoNumber is about somebody who has no phone here: they get
// the notice as they have chosen it for the app and for email, as the page shows them no other way.
var (
	ErrNoWay    = errors.New("notifications: no way to send this message")
	ErrNoNumber = errors.New("notifications: no number to send this message to")
)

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
// email with this subject, and one message to their phone from each company. Which of them come in which way is chosen for
// each kind. There is one email for each occasion, unless that is empty: what comes up later stands in the app only. What
// cannot go to a phone goes by email if it would not come at all otherwise.
func (d *Dispatcher) DispatchTogether(ctx context.Context, subject, occasion string, msgs []Message) error {
	told, remembers := d.prefs.(toldStore)
	var news, mailed, phoned []Message
	var one int64 // the notice in the app that goes with the email, if it is about one thing
	chosen := map[string]Channels{}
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
		if msg.CompanyID == 0 { // a link to a list says which company it is about
			if page, err := url.Parse(msg.URL); err == nil {
				msg.CompanyID = shared.FormID(page.Query().Get("company"))
			}
		}
		if msg.Title, err = d.titleFor(ctx, msg); err != nil {
			return err
		}
		if channels.InApp {
			if one, err = d.inApp(ctx, msg); err != nil {
				return err
			}
		}
		news, chosen[msg.Type+"\n"+msg.DedupeKey] = append(news, msg), channels
		if channels.WhatsApp {
			phoned = append(phoned, msg)
		}
	}
	unreached, err := d.toPhone(ctx, subject, occasion, phoned, chosen)
	if err != nil {
		return err
	}
	for _, msg := range news {
		key := msg.Type + "\n" + msg.DedupeKey
		if !chosen[key].Email && !unreached[key] {
			continue
		}
		if d.email == nil && unreached[key] { // whoever wants nothing else finds it here
			if _, err := d.inApp(ctx, msg); err != nil {
				return err
			}
		}
		if d.email != nil {
			mailed = append(mailed, msg)
		}
	}
	if len(news) != 1 {
		one = 0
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

// inApp puts a notice into the app, once, and returns its number.
func (d *Dispatcher) inApp(ctx context.Context, msg Message) (int64, error) {
	created, err := d.service.Create(ctx, Notification{RecipientID: msg.RecipientID, DedupeKey: msg.DedupeKey, Type: msg.Type, Title: msg.Title, Body: string(msg.Body), URL: msg.URL})
	return created.ID, err
}

// toPhone sends each of these, or those of an occasion as one message from each company: another company does not get to
// know them. It returns those that cannot go this way and would not come at all.
func (d *Dispatcher) toPhone(ctx context.Context, subject, occasion string, msgs []Message, chosen map[string]Channels) (map[string]bool, error) {
	key := func(msg Message) string { return msg.Type + "\n" + msg.DedupeKey }
	unreached := map[string]bool{}
	missed := func(msg Message, why error) error {
		if errors.Is(why, ErrNoWay) && !chosen[key(msg)].InApp && !chosen[key(msg)].Email {
			unreached[key(msg)] = true
		}
		if errors.Is(why, ErrNoWay) || errors.Is(why, ErrNoNumber) {
			return nil
		}
		return why
	}
	var going []Message
	for _, msg := range msgs {
		err := ErrNoWay
		if d.messaging != nil && !aboutMessages[msg.Type] {
			err = d.messaging.Way(ctx, msg.RecipientID, msg.CompanyID, msg.Type)
		}
		if err == nil {
			going = append(going, msg)
		} else if err = missed(msg, err); err != nil {
			return nil, err
		}
	}
	for len(going) > 0 {
		var together, others []Message
		for _, msg := range going {
			if len(together) == 0 || occasion != "" && msg.CompanyID == together[0].CompanyID {
				together = append(together, msg)
			} else {
				others = append(others, msg)
			}
		}
		going = others
		out := OutboundMessage{RecipientID: together[0].RecipientID, CompanyID: together[0].CompanyID, Kind: together[0].Type, Title: together[0].Title, Body: together[0].Body, URL: together[0].URL, DedupeKey: together[0].Type + ":" + together[0].DedupeKey}
		if occasion != "" {
			out.Kind, out.DedupeKey = Morning, Morning+":"+occasion
		}
		if len(together) > 1 {
			out.Title, out.Body, out.URL = subject, inShort(together), Inbox
		}
		out.Instead = d.composeIf(subject, together, func(msg Message) bool { return !chosen[key(msg)].Email })
		out.OrNothing = d.composeIf(subject, together, func(msg Message) bool { return !chosen[key(msg)].Email && !chosen[key(msg)].InApp })
		if err := d.messaging.EnqueueMessage(ctx, out); err != nil {
			for _, msg := range together {
				if err := missed(msg, err); err != nil {
					return nil, err
				}
			}
		}
	}
	return unreached, nil
}

// composeIf writes the email about some of these things, or none if there are none.
func (d *Dispatcher) composeIf(subject string, msgs []Message, is func(Message) bool) *Email {
	var some []Message
	for _, msg := range msgs {
		if is(msg) {
			some = append(some, msg)
		}
	}
	if len(some) == 0 {
		return nil
	}
	mail := d.compose(subject, some)
	return &mail
}

// inShort says several things in a line each.
func inShort(msgs []Message) Text {
	lines := make([]string, len(msgs))
	for i, msg := range msgs {
		var indonesian, english []string
		for _, line := range strings.Split(string(msg.Body), "\n") {
			one, other := Text(line).Sides()
			indonesian, english = append(indonesian, one), append(english, other)
		}
		one, other := Text(msg.Title).Sides()
		lines[i] = one + ": " + strings.Join(indonesian, ", ") + " / " + other + ": " + strings.Join(english, ", ")
	}
	return Text(strings.Join(lines, "\n"))
}

// mail queues one email about these things.
func (d *Dispatcher) mail(ctx context.Context, subject, occasion string, msgs []Message, notificationID int64) error {
	address, err := d.prefs.UserEmail(ctx, msgs[0].RecipientID)
	if err != nil {
		return err
	}
	mail := d.compose(subject, msgs)
	mail.To, mail.CorrelationID = address, correlation(notificationID, msgs[0])
	if occasion != "" { // the queue takes one, too, if somebody stops the worker before it has noted that
		mail.CorrelationID = fmt.Sprintf("notifications-email-%d-%x", msgs[0].RecipientID, sha256.Sum256([]byte(occasion)))
	}
	return d.email.EnqueueEmail(ctx, mail)
}

// compose writes the email about these things.
func (d *Dispatcher) compose(subject string, msgs []Message) Email {
	if len(msgs) == 1 {
		return Email{Subject: msgs[0].Title, Body: d.emailBody(msgs[0])}
	}
	var body strings.Builder
	for _, msg := range msgs {
		body.WriteString("<h3>" + html.EscapeString(msg.Title) + "</h3>" + d.emailBody(msg))
	}
	return Email{Subject: subject, Body: body.String()}
}

// correlation names the email of a notice, so that a queue takes it once.
func correlation(notificationID int64, msg Message) string {
	if notificationID > 0 {
		return fmt.Sprintf("notification-email-%d", notificationID)
	}
	return fmt.Sprintf("notification-email-%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%s:%s", msg.RecipientID, msg.Type, msg.DedupeKey))))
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
