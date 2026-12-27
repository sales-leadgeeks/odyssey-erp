package documents

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestPlainTextOCRExtractorExtractsText(t *testing.T) {
	text, err := (PlainTextOCRExtractor{}).Extract(context.Background(), "text/plain; charset=utf-8", strings.NewReader("  purchase order 42  "))
	if err != nil {
		t.Fatal(err)
	}
	if len(text.Pages) != 1 || text.Pages[0] != "purchase order 42" || text.Recognized {
		t.Fatalf("text=%+v", text)
	}
}

// A long text is cut between words, so that the words of a part fit into the index, and nothing of it is lost.
func TestPlainTextOCRExtractorCutsLongTexts(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("faktur pembelian é ", 9000))
	for name, file := range map[string]string{"words": long, "without spaces": strings.Repeat("é", 60000)} {
		text, err := (PlainTextOCRExtractor{}).Extract(context.Background(), "text/plain", strings.NewReader(file))
		if err != nil || len(text.Pages) < 3 {
			t.Fatalf("%s: %d parts, err=%v", name, len(text.Pages), err)
		}
		separator := map[string]string{"words": " "}[name]
		if strings.Join(text.Pages, separator) != file {
			t.Fatalf("%s: something is lost", name)
		}
		for _, page := range text.Pages {
			if len(page) > partOfText || strings.HasPrefix(page, "embelian") {
				t.Fatalf("%s: part of %d bytes", name, len(page))
			}
		}
	}
	if _, err := (PlainTextOCRExtractor{}).Extract(context.Background(), "text/plain", strings.NewReader("a\x00b")); !errors.Is(err, ErrNoText) {
		t.Fatalf("err=%v", err)
	}
}

func TestPiecesOfASearch(t *testing.T) {
	got := pieces("sewa \x02gudang\x03 di \x02Bekasi\x03")
	want := []Piece{{Text: "sewa "}, {Text: "gudang", Found: true}, {Text: " di "}, {Text: "Bekasi", Found: true}, {}}
	if !slices.Equal(got, want) {
		t.Fatalf("pieces=%+v", got)
	}
	// The database leaves out what looks like a tag. The text of the page does not.
	got = mark("<b>gudang</b> gudangan, Gudang-gudang (gudang)", " \x02gudang\x03  gudangan, \x02Gudang\x03-\x02gudang\x03 (\x02gudang\x03)")
	want = []Piece{{Text: "<b>"}, {Text: "gudang", Found: true}, {Text: "</b> gudangan, "}, {Text: "Gudang", Found: true}, {Text: "-"}, {Text: "gudang", Found: true}, {Text: " ("}, {Text: "gudang", Found: true}, {Text: ")"}}
	if !slices.Equal(got, want) {
		t.Fatalf("mark=%+v", got)
	}
	if got := mark("a.b c", ""); !slices.Equal(got, []Piece{{Text: "a.b c"}}) {
		t.Fatalf("mark=%+v", got)
	}
	if got := cleaned(" a\x02b\x00\f\n\tc\xff "); got != "ab\n\tc" {
		t.Fatalf("cleaned=%q", got)
	}
}

func TestExcerptShowsWhereTheWordsStandTogether(t *testing.T) {
	filler := strings.Repeat("lorem ipsum dolor ", 40)
	text := filler + "sewa " + filler + "akhir kata: sewa gudang é di Bekasi " + filler + "gudang " + filler
	got := excerpt(mark(text, "\x02sewa\x03 \x02gudang\x03"))
	var all strings.Builder
	found := ""
	for _, piece := range got {
		all.WriteString(piece.Text)
		if piece.Found {
			found += piece.Text + " "
		}
	}
	if found != "sewa gudang " || !strings.Contains(all.String(), "akhir kata: sewa gudang é di Bekasi") || !strings.HasPrefix(all.String(), "… ") || !strings.HasSuffix(all.String(), " …") || len(all.String()) > 300 {
		t.Fatalf("excerpt=%q", all.String())
	}
	if got := excerpt(mark("sewa gudang", "\x02gudang\x03")); !slices.Equal(got, []Piece{{Text: "sewa "}, {Text: "gudang", Found: true}}) {
		t.Fatalf("excerpt=%+v", got)
	}
	// Chinese has no blanks between words.
	got = excerpt([]Piece{{Text: strings.Repeat("文件", 100)}, {Text: "合同", Found: true}, {Text: strings.Repeat("条款", 100)}})
	if len(got) != 5 || !strings.HasPrefix(got[1].Text, "文件") && !strings.HasPrefix(got[1].Text, "件") || !strings.HasPrefix(got[3].Text, "条款条款") || len(got[3].Text) < 150 {
		t.Fatalf("excerpt=%+v", got)
	}
	if got := excerpt([]Piece{{Text: "nothing"}}); got != nil {
		t.Fatalf("excerpt=%+v", got)
	}
}

func TestASearchHasALimit(t *testing.T) {
	service := NewService(nil, nil)
	pasted := strings.Repeat("kata ", 21)
	if err := service.CheckSearch(pasted); err != nil {
		t.Fatalf("where no text is searched there is no limit: %v", err)
	}
	service.ReadTexts(nil)
	for search, allowed := range map[string]bool{"": true, strings.Repeat("kata ", 20): true, pasted: false, strings.Repeat("a-", 21): false, strings.Repeat("é", 200): true, strings.Repeat("é", 201): false, `"in quotes" -not`: true} {
		if err := service.CheckSearch(search); (err == nil) != allowed {
			t.Errorf("%q: %v", search, err)
		}
	}
}

func TestPlainTextOCRExtractorRejectsBinaryDocuments(t *testing.T) {
	_, err := (PlainTextOCRExtractor{}).Extract(context.Background(), "application/pdf", strings.NewReader("%PDF-1.7\x00binary"))
	if err == nil || !strings.Contains(err.Error(), "configured OCR extractor") {
		t.Fatalf("err=%v", err)
	}
}

func TestNewCollaborationTokenIsOpaque(t *testing.T) {
	first, err := newCollaborationToken()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newCollaborationToken()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || len(first) < 40 || len(second) < 40 {
		t.Fatalf("tokens are not unique opaque values: %q %q", first, second)
	}
}
