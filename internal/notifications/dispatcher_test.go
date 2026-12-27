package notifications

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

type preferenceFake struct {
	channels Channels
	email    string
}

func (p preferenceFake) Channels(context.Context, int64, string) (Channels, error) {
	return p.channels, nil
}
func (p preferenceFake) UserEmail(context.Context, int64) (string, error) { return p.email, nil }
func (p preferenceFake) UserPhone(context.Context, int64) (string, error) { return "", nil }

type preferenceMatrixFake struct {
	channels map[string]Channels
	email    string
}

func (p preferenceMatrixFake) Channels(_ context.Context, _ int64, typ string) (Channels, error) {
	if ch, ok := p.channels[typ]; ok {
		return ch, nil
	}
	return Channels{InApp: true, Email: true}, nil
}

func (p preferenceMatrixFake) UserEmail(context.Context, int64) (string, error) { return p.email, nil }
func (p preferenceMatrixFake) UserPhone(context.Context, int64) (string, error) { return "", nil }

type emailQueueFake struct {
	messages []Email
	failures int
}

func (q *emailQueueFake) EnqueueEmail(_ context.Context, email Email) error {
	q.messages = append(q.messages, email)
	if q.failures > 0 {
		q.failures--
		return errors.New("queue unavailable")
	}
	return nil
}

func TestDispatcherHonorsChannelPreferences(t *testing.T) {
	store := &memoryStore{}
	queue := &emailQueueFake{}
	dispatcher := NewDispatcher(NewService(store), preferenceFake{channels: Channels{InApp: false, Email: true}, email: "person@example.com"}, queue, nil)
	require.NoError(t, dispatcher.Dispatch(context.Background(), InvoiceIssued(8, 12, "INV-12")))
	require.Empty(t, store.items)
	require.Len(t, queue.messages, 1)
	require.Equal(t, "person@example.com", queue.messages[0].To)

	queue.messages = nil
	dispatcher = NewDispatcher(NewService(store), preferenceFake{channels: Channels{InApp: true, Email: false}}, queue, nil)
	require.NoError(t, dispatcher.Dispatch(context.Background(), ReportDelivered(8, 1)))
	require.Len(t, store.items, 1)
	require.Empty(t, queue.messages)

	queue.messages = nil
	dispatcher = NewDispatcher(NewService(store), preferenceFake{channels: Channels{InApp: true, Email: true}, email: "admin@example.com"}, queue, nil)
	require.NoError(t, dispatcher.Dispatch(context.Background(), ApprovalRequested(8, 42, "PO-100")))
	require.Len(t, store.items, 2)
	require.Len(t, queue.messages, 1)
}

func TestDispatcherRetryDoesNotDuplicateInAppNotification(t *testing.T) {
	store := &memoryStore{}
	queue := &emailQueueFake{failures: 1}
	dispatcher := NewDispatcher(NewService(store), preferenceFake{channels: Channels{InApp: true, Email: true}, email: "person@example.com"}, queue, nil)
	message := InvoiceIssued(8, 12, "INV-12")

	require.Error(t, dispatcher.Dispatch(context.Background(), message))
	require.NoError(t, dispatcher.Dispatch(context.Background(), message))
	require.Len(t, store.items, 1)
	require.Len(t, queue.messages, 2)
	require.Equal(t, "notification-email-1", queue.messages[0].CorrelationID)
	require.Equal(t, queue.messages[0].CorrelationID, queue.messages[1].CorrelationID)
}

func TestDispatcherHonorsPerEventChannelPreferences(t *testing.T) {
	store := &memoryStore{}
	queue := &emailQueueFake{}
	dispatcher := NewDispatcher(NewService(store), preferenceMatrixFake{
		channels: map[string]Channels{
			TypeInvoiceIssued:   {InApp: false, Email: true},
			TypeReportDelivered: {InApp: true, Email: false},
		},
		email: "person@example.com",
	}, queue, nil)

	require.NoError(t, dispatcher.Dispatch(context.Background(), InvoiceIssued(8, 12, "INV-12")))
	require.Empty(t, store.items)
	require.Len(t, queue.messages, 1)
	require.Equal(t, "person@example.com", queue.messages[0].To)

	require.NoError(t, dispatcher.Dispatch(context.Background(), ReportDelivered(8, 2)))
	require.Len(t, store.items, 1)
	require.Len(t, queue.messages, 1)
	require.Equal(t, TypeReportDelivered, store.items[0].Type)
}

// TestNobodySwitchesOffTheirSecurity: whoever has got into an account can store a choice for it past the page, and its
// owner still hears of the new password, in the app and by email.
func TestNobodySwitchesOffTheirSecurity(t *testing.T) {
	kinds := 0
	for _, group := range Kinds {
		for _, kind := range group.Kinds {
			if !kind.Always {
				continue
			}
			kinds++
			store, queue := &memoryStore{}, &emailQueueFake{}
			dispatcher := NewDispatcher(NewService(store), preferenceFake{email: "person@example.com"}, queue, nil)
			require.NoError(t, dispatcher.Dispatch(t.Context(), Message{RecipientID: 8, Type: kind.Type, Title: "x", DedupeKey: "x"}))
			require.Len(t, store.items, 1, kind.Type)
			require.Len(t, queue.messages, 1, kind.Type)
		}
	}
	require.NotZero(t, kinds)
	for _, about := range []Message{PasswordReset(8, "x"), PasswordGiven(8, "x"), IdentityLinked(8, "x@example.com", "x")} {
		require.True(t, always[about.Type], about.Title)
	}
}

type placesFake struct{ preferenceFake }

func (placesFake) CompanyToSay(_ context.Context, _, company int64) (string, error) {
	return map[int64]string{7: "PT Laut / Darat"}[company], nil
}

// TestSeveralThingsAreOneEmail, and each says its company to somebody who works in several.
func TestSeveralThingsAreOneEmail(t *testing.T) {
	store, queue := &memoryStore{}, &emailQueueFake{failures: 1}
	dispatcher := NewDispatcher(NewService(store), placesFake{preferenceFake{channels: Channels{InApp: true, Email: true}, email: "person@example.com"}}, queue, nil).LinkTo("https://erp.example.test")
	things := []Message{
		{RecipientID: 8, Type: TypeWorkOrdersDue, Title: "Perintah kerja / Work orders", Body: "W-1\nW-<2>", DedupeKey: "a", URL: "/cmms/work-orders?company=7"},
		{RecipientID: 8, Type: TypeInspectionsDue, Title: "Pemeriksaan / Inspections", Body: "Q-1", DedupeKey: "a", URL: "/qms/inspections", CompanyID: 9},
	}
	require.Error(t, dispatcher.DispatchTogether(t.Context(), "Pagi / Morning", "day", things))
	require.NoError(t, dispatcher.DispatchTogether(t.Context(), "Pagi / Morning", "day", things))
	require.Len(t, store.items, 2)
	require.Equal(t, "Perintah kerja · PT Laut/Darat / Work orders · PT Laut/Darat", store.items[0].Title)
	require.Equal(t, "Pemeriksaan / Inspections", store.items[1].Title)
	require.Len(t, queue.messages, 2)
	require.Equal(t, queue.messages[0], queue.messages[1], "the queue takes it once")
	mail := queue.messages[0]
	require.Equal(t, "Pagi / Morning", mail.Subject)
	require.Contains(t, mail.Body, "<h3>Perintah kerja · PT Laut/Darat / Work orders · PT Laut/Darat</h3><p>W-1<br>W-&lt;2&gt;</p>")
	require.Contains(t, mail.Body, `href="https://erp.example.test/cmms/work-orders?company=7"`)
	require.Contains(t, mail.Body, `<h3>Pemeriksaan / Inspections</h3><p>Q-1</p>`)

	require.NoError(t, dispatcher.DispatchTogether(t.Context(), "Pagi / Morning", "next day", things[:1]))
	require.Equal(t, store.items[0].Title, queue.messages[2].Subject, "one thing is an email of its own")
	require.ErrorIs(t, dispatcher.DispatchTogether(t.Context(), "x", "x", []Message{things[0], {RecipientID: 9, Type: "x", Title: "x", DedupeKey: "x"}}), ErrInvalidNotification)
}

// TestEmailsLeadToWhatTheyAreAbout, and what somebody wrote in a name stays text.
func TestEmailsLeadToWhatTheyAreAbout(t *testing.T) {
	queue := &emailQueueFake{}
	dispatcher := NewDispatcher(NewService(&memoryStore{}), preferenceFake{channels: Channels{Email: true}, email: "person@example.com"}, queue, nil)
	message := InvoiceIssued(8, 12, `INV-<a href="https://evil.test">12</a>`)
	require.NoError(t, dispatcher.Dispatch(context.Background(), message))
	require.Equal(t, "<p>Invoice INV-&lt;a href=&#34;https://evil.test&#34;&gt;12&lt;/a&gt; has been issued.</p>", queue.messages[0].Body, "no address, no link")
	dispatcher.LinkTo("https://erp.example.test/")
	require.NoError(t, dispatcher.Dispatch(context.Background(), message))
	require.Contains(t, queue.messages[1].Body, `<p><a href="https://erp.example.test/finance/ar/invoices/12">Buka di Odyssey / Open in Odyssey</a></p>`)
	message.URL = "https://evil.test/x"
	require.NoError(t, dispatcher.Dispatch(context.Background(), message))
	require.NotContains(t, queue.messages[2].Body, "Open in Odyssey", "only to pages of ours")
	message.URL = "//evil.test/x"
	require.NoError(t, dispatcher.Dispatch(context.Background(), message))
	require.Contains(t, queue.messages[3].Body, `href="https://erp.example.test//evil.test/x"`)
}

// memory remembers whom a notice has reached, as the repository does.
type memory struct {
	preferenceFake
	told map[string]bool
}

func (m memory) Told(_ context.Context, recipient int64, kind, key string) (bool, error) {
	return m.told[fmt.Sprint(recipient, kind, key)], nil
}

func (m memory) RememberTold(_ context.Context, recipient int64, kind, key string) error {
	m.told[fmt.Sprint(recipient, kind, key)] = true
	return nil
}

// TestAMorningIsOneEmail, however often the worker looks: what it finds later stands in the app.
func TestAMorningIsOneEmail(t *testing.T) {
	store, queue := &memoryStore{}, &emailQueueFake{}
	dispatcher := NewDispatcher(NewService(store), memory{preferenceFake{channels: Channels{InApp: true, Email: true}, email: "person@example.com"}, map[string]bool{}}, queue, nil)
	thing := func(kind, day string) Message {
		return Message{RecipientID: 8, Type: kind, Title: kind, Body: "x", DedupeKey: day}
	}
	tell := func(day string, kinds ...string) (notices, mails int) {
		notices, mails = len(store.items), len(queue.messages)
		var msgs []Message
		for _, kind := range kinds {
			msgs = append(msgs, thing(kind, day))
		}
		require.NoError(t, dispatcher.DispatchTogether(t.Context(), "Pagi / Morning", day, msgs))
		return len(store.items) - notices, len(queue.messages) - mails
	}
	for _, c := range []struct {
		day            string
		kinds          []string
		notices, mails int
	}{{"1", []string{"a"}, 1, 1}, {"1", []string{"a"}, 0, 0}, {"1", []string{"a", "b"}, 1, 0}, {"1", []string{"c"}, 1, 0}, {"2", []string{"a", "b", "c"}, 3, 1}} {
		notices, mails := tell(c.day, c.kinds...)
		require.Equal(t, []int{c.notices, c.mails}, []int{notices, mails}, "%+v", c)
	}
	require.NotEqual(t, queue.messages[0].CorrelationID, queue.messages[1].CorrelationID)
	require.Contains(t, queue.messages[1].Body, "<h3>c</h3>")
	require.NoError(t, dispatcher.Dispatch(t.Context(), thing("d", "2")))
	require.Len(t, queue.messages, 3, "anything else is an email of its own")
}

func TestPlainHasOneSide(t *testing.T) {
	require.EqualValues(t, "Other/Lain, a/b/c", Plain("Other / Lain, a / b / c"))
	require.EqualValues(t, "1 / 2", Text("1 / 2"))
}
