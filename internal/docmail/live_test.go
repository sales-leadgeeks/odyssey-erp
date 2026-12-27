//go:build live

package docmail

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/letterhead"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/jobs"
	"github.com/odyssey-erp/odyssey-erp/report"
)

type fixedDocument struct{ doc jobs.DocumentEmail }

func (f fixedDocument) LoadDocumentEmail(context.Context, jobs.DocumentKind, int64, int64) (jobs.DocumentEmail, error) {
	return f.doc, nil
}

// TestLiveDocumentEmail renders with a real Gotenberg and delivers through a
// real SMTP server, then reads the message back from Mailpit.
func TestLiveDocumentEmail(t *testing.T) {
	gotenberg, mailpit := os.Getenv("GOTENBERG_URL"), os.Getenv("MAILPIT_URL")
	if gotenberg == "" || mailpit == "" {
		t.Fatal("GOTENBERG_URL and MAILPIT_URL must name running services")
	}
	port, err := strconv.Atoi(os.Getenv("SMTP_PORT"))
	require.NoError(t, err)
	renderer, err := NewRenderer(report.NewClient(gotenberg), letterhead.Head{Name: "PT Contoh"})
	require.NoError(t, err)
	mailer := shared.NewMailClient(shared.MailConfig{Host: os.Getenv("SMTP_HOST"), Port: port, From: "no-reply@odyssey.local"})
	number := fmt.Sprintf("INV/LIVE/%d", time.Now().UnixNano())
	doc := jobs.DocumentEmail{Title: "Invoice", Number: number, Currency: "IDR", Issuer: "PT Contoh", PartyLabel: "Customer", Party: "Pelanggan", Email: "live@example.test",
		Lines: []jobs.DocumentEmailLine{{Description: "Baut", Quantity: "2", UnitPrice: "500.00", Tax: "110.00", Total: "1110.00"}}, Totals: []jobs.DocumentField{{Label: "Total", Value: "1110.00"}}}
	require.NoError(t, jobs.HandleDocumentEmailTask(nil, fixedDocument{doc}, renderer, mailer)(t.Context(),
		asynq.NewTask(jobs.TypeDocumentEmail, []byte(`{"kind":"ar_invoice","company_id":1,"document_id":1}`))))

	get := func(path string) []byte {
		t.Helper()
		resp, err := http.Get(mailpit + path)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return body
	}
	var list struct {
		Messages []struct{ ID, Subject string }
	}
	require.NoError(t, json.Unmarshal(get("/api/v1/messages?limit=20"), &list))
	for _, m := range list.Messages {
		if m.Subject != "Invoice "+number {
			continue
		}
		var message struct {
			Attachments []struct{ PartID, FileName, ContentType string }
		}
		require.NoError(t, json.Unmarshal(get("/api/v1/message/"+m.ID), &message))
		require.Len(t, message.Attachments, 1)
		require.Equal(t, "application/pdf", message.Attachments[0].ContentType)
		pdf := get("/api/v1/message/" + m.ID + "/part/" + message.Attachments[0].PartID)
		require.Equal(t, "%PDF-", string(pdf[:5]))
		require.Greater(t, len(pdf), 5000)
		return
	}
	t.Fatalf("message %q did not arrive", number)
}
