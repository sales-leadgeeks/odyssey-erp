package audit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

type fakePDFClient struct {
	html string
	pdf  []byte
	err  error
}

func (f *fakePDFClient) RenderHTML(_ context.Context, html string) ([]byte, error) {
	f.html = html
	return f.pdf, f.err
}

func sampleViewModel(rows []TimelineRow) ViewModel {
	return ViewModel{
		Filters: FiltersViewModel{
			From:   time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC),
			To:     time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC),
			Actor:  "42",
			Entity: "journal_entries",
			Action: "POST",
		},
		Rows: rows,
	}
}

func TestRenderPDFWithoutClient(t *testing.T) {
	_, err := NewExporter(nil).RenderPDF(context.Background(), sampleViewModel(nil))
	if !errors.Is(err, ErrPDFUnavailable) {
		t.Fatalf("expected ErrPDFUnavailable, got %v", err)
	}
}

func TestRenderPDFRendersRowsAndFilters(t *testing.T) {
	client := &fakePDFClient{pdf: []byte("%PDF-fake")}
	exporter := NewExporter(nil)
	exporter.SetPDFClient(client)
	rows := []TimelineRow{{
		At:        time.Date(2024, 3, 10, 10, 30, 0, 0, time.UTC),
		Actor:     "auditor@example.com",
		Action:    "JOURNAL_POSTED",
		Entity:    "journal_entries",
		EntityID:  "77",
		Period:    "2024-03",
		JournalNo: "1001",
	}, {
		Actor:  "<script>alert(1)</script>",
		Action: "UPDATE",
	}}
	pdf, err := exporter.RenderPDF(context.Background(), sampleViewModel(rows))
	if err != nil {
		t.Fatalf("render pdf: %v", err)
	}
	if string(pdf) != "%PDF-fake" {
		t.Fatalf("unexpected pdf bytes %q", pdf)
	}
	html := client.html
	for _, want := range []string{
		"Audit Timeline",
		"auditor@example.com", "JOURNAL_POSTED", "77", "2024-03", "1001", "2024-03-10 10:30:00",
		"2024-03-01", "2024-03-15", ">42<", ">journal_entries<", ">POST<",
		"Timestamp", "Entity ID", "Journal No",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("html missing %q", want)
		}
	}
	if strings.Contains(html, "<script>alert(1)</script>") {
		t.Error("actor not escaped")
	}
	if strings.Contains(html, "Truncated") {
		t.Error("unexpected truncated footer")
	}
}

func TestRenderPDFClientError(t *testing.T) {
	boom := errors.New("gotenberg down")
	exporter := NewExporter(nil)
	exporter.SetPDFClient(&fakePDFClient{err: boom})
	_, err := exporter.RenderPDF(context.Background(), sampleViewModel(nil))
	if !errors.Is(err, boom) {
		t.Fatalf("expected client error, got %v", err)
	}
	if !errors.Is(err, ErrPDFConversion) {
		t.Fatalf("client error must wrap ErrPDFConversion, got %v", err)
	}
	if errors.Is(err, ErrPDFUnavailable) {
		t.Fatal("client error must not be ErrPDFUnavailable")
	}
}

func timelineRows(n int) []TimelineRow {
	rows := make([]TimelineRow, n)
	for i := range rows {
		rows[i] = TimelineRow{Actor: fmt.Sprintf("actor-%05d", i), Action: "UPDATE"}
	}
	return rows
}

// The handler fetches MaxPDFRows+1 rows; the extra row only marks truncation.
func TestRenderPDFTruncatesAtLimit(t *testing.T) {
	client := &fakePDFClient{pdf: []byte("%PDF")}
	exporter := NewExporter(nil)
	exporter.SetPDFClient(client)
	if _, err := exporter.RenderPDF(context.Background(), sampleViewModel(timelineRows(MaxPDFRows+1))); err != nil {
		t.Fatalf("render pdf: %v", err)
	}
	html := client.html
	if !strings.Contains(html, "Truncated") {
		t.Fatal("expected truncated footer")
	}
	if !strings.Contains(html, fmt.Sprintf("lebih dari %d baris", MaxPDFRows)) {
		t.Error("footer must say more than MaxPDFRows rows exist")
	}
	if !strings.Contains(html, fmt.Sprintf("hanya menampilkan %d baris", MaxPDFRows)) {
		t.Error("footer must give the printed row count")
	}
	if !strings.Contains(html, "ekspor CSV") {
		t.Error("footer must point to the CSV export")
	}
	if !strings.Contains(html, fmt.Sprintf("actor-%05d", MaxPDFRows-1)) {
		t.Error("last kept row missing")
	}
	if strings.Contains(html, fmt.Sprintf("actor-%05d", MaxPDFRows)) {
		t.Error("row beyond the cap was printed")
	}
}

func TestRenderPDFExactlyAtLimitIsNotTruncated(t *testing.T) {
	client := &fakePDFClient{pdf: []byte("%PDF")}
	exporter := NewExporter(nil)
	exporter.SetPDFClient(client)
	if _, err := exporter.RenderPDF(context.Background(), sampleViewModel(timelineRows(MaxPDFRows))); err != nil {
		t.Fatalf("render pdf: %v", err)
	}
	if strings.Contains(client.html, "Truncated") {
		t.Fatal("exactly MaxPDFRows rows must not be marked truncated")
	}
	if !strings.Contains(client.html, fmt.Sprintf("%d baris.", MaxPDFRows)) {
		t.Error("expected row count in footer")
	}
}
