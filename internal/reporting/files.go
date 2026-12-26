package reporting

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Format is a kind of file.
type Format string

// Formats of files.
const (
	CSV  Format = "CSV"
	XLSX Format = "XLSX"
)

// ContentType is that of a file in the format.
func (f Format) ContentType() string {
	if f == XLSX {
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	}
	return "text/csv; charset=utf-8"
}

// FileName is a name for the file of a report.
func (r *Result) FileName(name string, format Format) string {
	_, name = halves(name)
	name = strings.Trim(strings.Join(strings.FieldsFunc(strings.ToLower(name), func(c rune) bool { return (c < 'a' || c > 'z') && (c < '0' || c > '9') }), "-"), "-")
	if name == "" {
		name = r.Dataset.Key
	}
	if len(name) > 60 {
		name = name[:60]
	}
	return name + "-" + r.Until.Format(time.DateOnly) + "." + strings.ToLower(string(format))
}

// File makes a file with every row and the totals, the same ones as on the page.
func (r *Result) File(name string, format Format) ([]byte, error) {
	if format == XLSX {
		return r.xlsx(name)
	}
	return r.csv()
}

// plain writes every digit of a number that there is, with at least so many decimals.
func plain(n fx.Decimal, decimals int) string {
	whole, part, _ := strings.Cut(n.String(), ".")
	part = strings.TrimRight(part, "0")
	if len(part) < decimals {
		part += strings.Repeat("0", decimals-len(part))
	}
	if part == "" {
		return whole
	}
	return whole + "." + part
}

func (c Column) decimals() int {
	if c.Kind == Money {
		return 2
	}
	return 0
}

// words is what a text says to people.
func (c Column) words(text string) string {
	if word, ok := c.Words[text]; ok {
		return word
	}
	return text
}

const (
	rowHeading = "No. / No."
	totalWord  = "Total / Total"
)

func (r *Result) csv() ([]byte, error) {
	var out bytes.Buffer
	w := csv.NewWriter(&out)
	line := make([]string, len(r.Columns)+1)
	line[0] = rowHeading
	for i, c := range r.Columns {
		line[i+1] = c.Name
	}
	if err := shared.WriteCSVRow(w, line...); err != nil {
		return nil, err
	}
	write := func(first string, row []Cell) error {
		line[0] = first
		for i, c := range r.Columns {
			line[i+1] = ""
			if row[i].Some {
				line[i+1] = plain(row[i].Number, c.decimals())
			} else if !c.isNumber() {
				line[i+1] = c.words(row[i].Text)
			}
		}
		return shared.WriteCSVRow(w, line...)
	}
	for i, row := range r.Rows {
		if err := write(strconv.Itoa(i+1), row); err != nil {
			return nil, err
		}
	}
	for _, row := range r.Totals {
		if err := write(totalWord, row); err != nil {
			return nil, err
		}
	}
	w.Flush()
	return out.Bytes(), w.Error()
}

// longestText is what a cell of a spreadsheet can hold.
const longestText = 32767

// books are the spreadsheets that are made at the same time: one of the longest reports takes a few hundred megabytes.
var books = make(chan struct{}, 2)

func (r *Result) xlsx(name string) (_ []byte, err error) {
	books <- struct{}{}
	defer func() { <-books }()
	book := excelize.NewFile()
	defer func() { _ = book.Close() }()
	const sheet, about = "Laporan - Report", "Tentang - About"
	if err := book.SetSheetName("Sheet1", sheet); err != nil {
		return nil, err
	}
	style := func(s *excelize.Style) int {
		id, failed := book.NewStyle(s)
		if failed != nil {
			err = failed
		}
		return id
	}
	format := func(code string) *string { return &code }
	const integer, fraction = "#,##0", "#,##0.00##"
	styles, bold := map[string]int{}, map[string]int{}
	for _, code := range []string{integer, fraction, "#,##0.00", "yyyy-mm-dd", "@"} {
		styles[code] = style(&excelize.Style{CustomNumFmt: format(code)})
		bold[code] = style(&excelize.Style{CustomNumFmt: format(code), Font: &excelize.Font{Bold: true}})
	}
	codes := make([]string, len(r.Columns)) // how the column is written
	for i, c := range r.Columns {
		switch c.Kind {
		case Money:
			codes[i] = "#,##0.00"
		case Date:
			codes[i] = "yyyy-mm-dd"
		case Text:
			codes[i] = "@"
		default:
			codes[i] = integer
			for _, row := range r.Rows {
				if row[i].Some && strings.Contains(plain(row[i].Number, 0), ".") {
					codes[i] = fraction
					break
				}
			}
		}
	}
	heading := style(&excelize.Style{Font: &excelize.Font{Bold: true}, Alignment: &excelize.Alignment{WrapText: true, Vertical: "top"}})
	if err != nil {
		return nil, err
	}
	set := func(column, row int, c Column, value Cell, style int) error {
		at, err := excelize.CoordinatesToCellName(column, row)
		if err != nil {
			return err
		}
		if err := book.SetCellStyle(sheet, at, at, style); err != nil {
			return err
		}
		switch {
		case value.Some: // the digits as they are, a float would be another number
			return book.SetCellDefault(sheet, at, plain(value.Number, c.decimals()))
		case c.isNumber() || value.Text == "":
			return nil
		case c.Kind == Date:
			if day, err := time.Parse(time.DateOnly, value.Text); err == nil && day.Year() >= 1900 {
				return book.SetCellDefault(sheet, at, strconv.Itoa(int(day.Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)).Hours()/24)))
			}
		}
		text := c.words(value.Text)
		if utf8.RuneCountInString(text) > longestText {
			text = string([]rune(text)[:longestText-1]) + "…"
		}
		return book.SetCellStr(sheet, at, text)
	}
	first := Column{Kind: Text}
	if err := set(1, 1, first, Cell{Text: rowHeading}, heading); err != nil {
		return nil, err
	}
	for i, c := range r.Columns {
		if err := set(i+2, 1, first, Cell{Text: c.Name}, heading); err != nil {
			return nil, err
		}
		letter, err := excelize.ColumnNumberToName(i + 2)
		if err != nil {
			return nil, err
		}
		width := 18.0
		if c.Kind == Text {
			width = 28
		}
		if err := book.SetColWidth(sheet, letter, letter, width); err != nil {
			return nil, err
		}
	}
	line := 1
	for i, row := range r.Rows {
		line++
		if err := set(1, line, Column{Kind: Number}, Cell{Number: whole(i + 1), Some: true}, styles[integer]); err != nil {
			return nil, err
		}
		for at, c := range r.Columns {
			if err := set(at+2, line, c.Column, row[at], styles[codes[at]]); err != nil {
				return nil, err
			}
		}
	}
	for _, row := range r.Totals {
		line++
		if err := set(1, line, first, Cell{Text: totalWord}, bold["@"]); err != nil {
			return nil, err
		}
		for at, c := range r.Columns {
			if err := set(at+2, line, c.Column, row[at], bold[codes[at]]); err != nil {
				return nil, err
			}
		}
	}
	if err := book.SetPanes(sheet, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}); err != nil {
		return nil, err
	}
	if _, err := book.NewSheet(about); err != nil {
		return nil, err
	}
	for i, fact := range r.About(name) {
		for column, text := range []string{fact.Name, fact.Value} {
			at, _ := excelize.CoordinatesToCellName(column+1, i+1)
			if err := book.SetCellStr(about, at, text); err != nil {
				return nil, err
			}
		}
	}
	if err := book.SetColWidth(about, "A", "B", 60); err != nil {
		return nil, err
	}
	out, err := book.WriteToBuffer()
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Fact is something to know about a report.
type Fact struct{ Name, Value string }

// About says what a report shows, for the second sheet of a file and for the page.
func (r *Result) About(name string) []Fact {
	facts := []Fact{{"Laporan / Report", name}, {"Data / Data", r.Dataset.Name}, {"Periode / Period", r.PeriodName()}}
	for _, f := range r.Definition.Filters {
		c, _ := r.Dataset.Column(f.Column)
		facts = append(facts, Fact{"Saringan / Filter: " + c.Name, f.Words(c)})
	}
	if r.Hidden {
		facts = append(facts, Fact{"Perhatian / Note", "Kelompok dengan sedikit orang digabung atau tidak ditampilkan / Groups of few people are put together or not shown"})
	}
	return append(facts, Fact{"Jumlah baris / Number of rows", strconv.Itoa(len(r.Rows))}, Fact{"Dibuat / Made at", r.MadeAt.In(shared.BusinessLocation).Format("2006-01-02 15:04")})
}

// PeriodName is what a report is about, in days.
func (r *Result) PeriodName() string {
	from, until := r.From.Format(time.DateOnly), r.Until.Format(time.DateOnly)
	switch r.Dataset.Covers {
	case Now:
		return fmt.Sprintf("Keadaan sekarang, %s / As it is now, %s", until, until)
	case AtTheEnd:
		return fmt.Sprintf("Pada akhir %s / At the end of %s", until, until)
	}
	return fmt.Sprintf("%s sampai %s / %s to %s", from, until, from, until)
}

// Words is what a filter does.
func (f Filter) Words(c Column) string {
	if c.Kind == Text {
		how := map[string]string{Is: "sama dengan / is", IsNot: "bukan / is not", Has: "berisi / contains"}
		return how[f.How] + ": " + c.words(f.Value)
	}
	switch {
	case f.Until == "":
		return "≥ " + f.From
	case f.From == "":
		return "≤ " + f.Until
	}
	return f.From + " – " + f.Until
}
