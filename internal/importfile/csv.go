package importfile

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/charmap"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Decode returns the text of a file, whatever a spreadsheet of today or of twenty years ago made of it.
func Decode(content []byte) ([]byte, error) {
	if bytes.IndexByte(content, 0) >= 0 {
		return nil, refuse("Berkas ini bukan teks biasa; simpan sebagai CSV UTF-8", "This file is not plain text; save it as CSV UTF-8")
	}
	if !utf8.Valid(content) {
		if hasUTF8(content) {
			return nil, refuse("Berkas ini berisi karakter yang rusak; simpan lagi sebagai CSV UTF-8", "This file has broken characters; save it again as CSV UTF-8")
		}
		// Older programs of Windows write Western text in one byte per character.
		decoded, err := charmap.Windows1252.NewDecoder().Bytes(content)
		if err != nil {
			return nil, refuse("Berkas ini tidak dapat dibaca; simpan sebagai CSV UTF-8", "This file cannot be read; save it as CSV UTF-8")
		}
		content = decoded
	}
	return bytes.TrimPrefix(content, []byte("\xef\xbb\xbf")), nil
}

// hasUTF8 reports whether a text has characters that only UTF-8 writes so. It is then not one of an older encoding.
func hasUTF8(content []byte) bool {
	for len(content) > 0 {
		char, size := utf8.DecodeRune(content)
		if size > 1 && char != utf8.RuneError {
			return true
		}
		content = content[size:]
	}
	return false
}

// CSV returns a reader for a decoded file. Spreadsheets separate with semicolons or tabs where the comma is decimal.
func CSV(content []byte) *csv.Reader {
	first, _, _ := bytes.Cut(content, []byte("\n"))
	reader := csv.NewReader(bytes.NewReader(content))
	reader.FieldsPerRecord = -1
	for _, separator := range ";\t" {
		if bytes.Count(first, []byte(string(separator))) > bytes.Count(first, []byte(string(reader.Comma))) {
			reader.Comma = separator
		}
	}
	reader.TrimLeadingSpace = reader.Comma != '\t' // it would skip empty fields between tabs
	return reader
}

func readCSV(ctx context.Context, content []byte, most int) ([]line, error) {
	content, err := Decode(content)
	if err != nil {
		return nil, err
	}
	reader := CSV(content)
	var lines []line
	inside := 0 // line breaks in cells so far: a spreadsheet does not count them as rows
	for len(lines) < most {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		record, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			at := 0
			var broken *csv.ParseError
			if errors.As(err, &broken) {
				at = broken.StartLine - inside
			}
			return nil, refuse(fmt.Sprintf("Baris %d tidak dapat dibaca", at), fmt.Sprintf("Row %d cannot be read", at))
		}
		at, _ := reader.FieldPos(0)
		at -= inside
		filled := false
		for _, text := range record {
			inside += strings.Count(text, "\n")
			filled = filled || strings.TrimSpace(text) != ""
		}
		if !filled {
			continue
		}
		if len(record) > mostColumns {
			return nil, tooWide()
		}
		cells := make([]cell, len(record))
		for i, text := range record {
			// The list of wrong rows has a mark in front of what a spreadsheet would take for a formula.
			if rest, marked := strings.CutPrefix(text, "'"); marked && shared.CSVSafeCell(rest) == text {
				text = rest
			}
			cells[i] = cell{text: text}
		}
		lines = append(lines, line{at, cells})
	}
	return lines, nil
}
