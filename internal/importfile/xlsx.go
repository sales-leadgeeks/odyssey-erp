package importfile

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// This reads what a cell holds and how it is shown, both of which decide whether a code or a phone number is still
// what somebody typed. Formulas are not calculated: their last result counts, as it stands in the sheet.

// A small archive can unpack to any size, and to any number of things that say nothing. These are far more than twenty
// thousand rows need.
const (
	unpacked    = 96 << 20 // bytes of all parts together
	mostSheets  = 100
	mostStrings = 1_000_000
	mostFormats = 65_536  // as a spreadsheet itself allows
	longestCell = 131_068 // bytes: 32,767 characters, as a spreadsheet itself allows
)

const guideSheet = "Petunjuk - Guide" // of the template, which a sheet cannot call "Petunjuk / Guide"

func unreadable() error {
	return refuse("Berkas Excel ini tidak dapat dibaca; simpan lagi sebagai .xlsx atau CSV UTF-8", "This Excel file cannot be read; save it again as .xlsx or CSV UTF-8")
}

func tooLarge() error {
	return refuse("Berkas Excel ini terlalu besar setelah dibuka; hapus format dan lembar yang tidak dipakai", "This Excel file is too large once it is unpacked; remove formats and sheets that are not used")
}

func tooWide() error {
	return refuse(fmt.Sprintf("Berkas paling banyak %d kolom", mostColumns), fmt.Sprintf("A file has at most %d columns", mostColumns))
}

type workbook struct {
	ctx     context.Context //nolint:containedctx // it lives as long as the one call of readXLSX
	left    int64           // bytes that can still be unpacked
	parts   map[string]*zip.File
	strings []string
	formats []string // by the style of a cell
	early   bool
}

// each goes through the elements of a part, once. The function is told about every start and end, and about text.
func (w *workbook) each(name string, visit func(token xml.Token) error) error {
	name = strings.ToLower(name)
	part := w.parts[name]
	if part == nil {
		return nil
	}
	delete(w.parts, name)
	file, err := part.Open()
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	limited := &io.LimitedReader{R: file, N: w.left}
	defer func() { w.left = limited.N }()
	decoder := xml.NewDecoder(limited)
	for turn := 0; ; turn++ {
		if turn%1024 == 0 {
			if err := w.ctx.Err(); err != nil {
				return err
			}
		}
		token, err := decoder.RawToken()
		if limited.N <= 0 {
			return tooLarge()
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return unreadable()
		}
		if err := visit(token); err != nil {
			return err
		}
	}
}

func attribute(element xml.StartElement, name string) string {
	for _, a := range element.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

var errEnough = errors.New("enough rows")

func readXLSX(ctx context.Context, content []byte, most int) ([]line, error) {
	archive, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	if err != nil {
		return nil, unreadable()
	}
	w := &workbook{ctx: ctx, left: unpacked, parts: map[string]*zip.File{}}
	for _, file := range archive.File {
		w.parts[strings.ToLower(strings.TrimPrefix(file.Name, "/"))] = file
	}
	type sheet struct{ name, link string }
	var sheets []sheet
	err = w.each("xl/workbook.xml", func(token xml.Token) error {
		if element, ok := token.(xml.StartElement); ok {
			switch element.Name.Local {
			case "sheet":
				link := ""
				for _, a := range element.Attr { // r:id, while sheetId is something else
					if a.Name.Local == "id" {
						link = a.Value
					}
				}
				if sheets = append(sheets, sheet{attribute(element, "name"), link}); len(sheets) > mostSheets {
					return refuse(fmt.Sprintf("Berkas paling banyak %d lembar", mostSheets), fmt.Sprintf("A file has at most %d sheets", mostSheets))
				}
			case "workbookPr":
				early := attribute(element, "date1904")
				w.early = early == "1" || early == "true"
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	targets := map[string]string{}
	err = w.each("xl/_rels/workbook.xml.rels", func(token xml.Token) error {
		if element, ok := token.(xml.StartElement); ok && element.Name.Local == "Relationship" {
			target := attribute(element, "Target")
			if !strings.HasPrefix(target, "/") {
				target = path.Join("xl", target)
			}
			targets[attribute(element, "Id")] = strings.TrimPrefix(target, "/")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(sheets) == 0 {
		return nil, unreadable()
	}
	if err := w.readStrings(); err != nil {
		return nil, err
	}
	if err := w.readFormats(); err != nil {
		return nil, err
	}
	var lines []line
	filled := ""
	for _, sheet := range sheets {
		if sheet.name == guideSheet {
			continue
		}
		rows := most
		if filled != "" { // the first row is enough to know that this one has something in it as well
			rows = 1
		}
		found, err := w.readSheet(targets[sheet.link], rows)
		if err != nil {
			return nil, err
		}
		if len(found) == 0 {
			continue
		}
		if filled != "" {
			return nil, refuse(fmt.Sprintf("Lembar %q dan %q sama-sama berisi; sisakan satu", filled, sheet.name), fmt.Sprintf("The sheets %q and %q both have something in them; keep one", filled, sheet.name))
		}
		lines, filled = found, sheet.name
	}
	return lines, nil
}

func (w *workbook) readStrings() error {
	var text strings.Builder
	reading, phonetic := false, false
	return w.each("xl/sharedstrings.xml", func(token xml.Token) error {
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "si":
				text.Reset()
			case "rPh":
				phonetic = true
			case "t":
				reading = !phonetic
			}
		case xml.EndElement:
			switch element.Name.Local {
			case "si":
				if text.Len() > longestCell || len(w.strings) == mostStrings {
					return tooLarge()
				}
				w.strings = append(w.strings, unescape(text.String()))
			case "rPh":
				phonetic = false
			case "t":
				reading = false
			}
		case xml.CharData:
			if reading {
				text.Write(element)
			}
		}
		return nil
	})
}

var escaped = regexp.MustCompile(`_x([0-9A-Fa-f]{4})_`)

// unescape undoes the way in which a workbook writes characters that XML does not have, such as _x000D_.
func unescape(text string) string {
	if !strings.Contains(text, "_x") {
		return text
	}
	return escaped.ReplaceAllStringFunc(text, func(code string) string {
		char, _ := strconv.ParseUint(code[2:6], 16, 32)
		return string(rune(char))
	})
}

// builtIn are the formats that a workbook only names by number. Those of dates depend on the language of the
// computer, but they are dates everywhere.
func builtIn(id int) string {
	switch {
	case id == 0:
		return "General"
	case id == 1:
		return "0"
	case id == 9, id == 10:
		return "0%"
	case id >= 14 && id <= 17, id == 22, id >= 27 && id <= 36, id >= 50 && id <= 58:
		return "yyyy-mm-dd"
	case id >= 18 && id <= 21, id >= 45 && id <= 47:
		return "h:mm:ss"
	case id == 49:
		return "@"
	}
	return "#,##0.00"
}

func (w *workbook) readFormats() error {
	own := map[int]string{}
	cells := false
	return w.each("xl/styles.xml", func(token xml.Token) error {
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "numFmt":
				id, _ := strconv.Atoi(attribute(element, "numFmtId"))
				if own[id] = attribute(element, "formatCode"); len(own) > mostFormats {
					return tooLarge()
				}
			case "cellXfs":
				cells = true
			case "xf":
				if !cells {
					return nil
				}
				id, _ := strconv.Atoi(attribute(element, "numFmtId"))
				format, found := own[id]
				if !found {
					format = builtIn(id)
				}
				if w.formats = append(w.formats, format); len(w.formats) > mostFormats {
					return tooLarge()
				}
			}
		case xml.EndElement:
			if element.Name.Local == "cellXfs" {
				cells = false
			}
		}
		return nil
	})
}

const mostColumns = 200

// column turns the letters of A1 into 0.
func column(reference string) int {
	at := 0
	for _, letter := range reference {
		if letter < 'A' || letter > 'Z' {
			break
		}
		if at = at*26 + int(letter-'A') + 1; at > 1<<20 {
			break
		}
	}
	return at - 1
}

func (w *workbook) readSheet(name string, most int) ([]line, error) {
	if w.parts[strings.ToLower(name)] == nil {
		return nil, unreadable()
	}
	var (
		lines   []line
		row     line
		at      int
		kind    string
		format  string
		text    strings.Builder
		reading bool
		filled  bool
		formula bool // the cell has one
		result  bool // and its result, which can be empty
	)
	err := w.each(name, func(token xml.Token) error {
		switch element := token.(type) {
		case xml.StartElement:
			switch element.Name.Local {
			case "row":
				number, err := strconv.Atoi(attribute(element, "r"))
				if err != nil {
					number = row.number + 1
				}
				row, at, filled = line{number: number}, -1, false
			case "c":
				at++
				if reference := attribute(element, "r"); reference != "" {
					at = column(reference)
				}
				kind = attribute(element, "t")
				format = "General"
				if style, err := strconv.Atoi(attribute(element, "s")); err == nil && style >= 0 && style < len(w.formats) {
					format = w.formats[style]
				}
				text.Reset()
				formula, result = false, false
			case "f":
				formula = true
			case "v", "t": // the value, or the text that stands in the cell itself
				reading, result = true, true
			}
		case xml.CharData:
			if reading {
				text.Write(element)
			}
		case xml.EndElement:
			switch element.Name.Local {
			case "v", "t":
				reading = false
			case "c":
				if text.Len() > longestCell {
					return tooLarge()
				}
				found := cell{text: text.String(), early: w.early, open: formula && !result}
				switch kind {
				case "s":
					place, err := strconv.Atoi(strings.TrimSpace(found.text))
					if err != nil || place < 0 || place >= len(w.strings) {
						return unreadable()
					}
					found.text = w.strings[place]
				case "inlineStr", "str":
					found.text = unescape(found.text)
				case "b":
					found.truth = found.text != ""
				case "e":
					found.broken = true
				case "d": // a date as text
					found.text, _, _ = strings.Cut(found.text, "T")
				default:
					found.number, found.format = found.text != "", format
				}
				if found.empty() {
					return nil
				}
				if at < 0 || at >= mostColumns {
					return tooWide()
				}
				for len(row.cells) <= at {
					row.cells = append(row.cells, cell{})
				}
				row.cells[at], filled = found, true
			case "row":
				if filled {
					if lines = append(lines, row); len(lines) == most {
						return errEnough
					}
				}
			}
		}
		return nil
	})
	if errors.Is(err, errEnough) {
		err = nil
	}
	return lines, err
}
