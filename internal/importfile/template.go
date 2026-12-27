package importfile

import (
	"encoding/csv"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// What the files are called for a browser.
const (
	TypeCSV  = "text/csv; charset=utf-8"
	TypeXLSX = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
)

func headings(columns []Column) []string {
	names := make([]string, len(columns))
	for i, column := range columns {
		names[i] = column.Heading()
	}
	return names
}

func examples(columns []Column) []string {
	values := make([]string, len(columns))
	for i, column := range columns {
		values[i] = column.Example
	}
	return values
}

// WriteTemplate writes a file to fill in: the headings with one example, and for a spreadsheet a second sheet that
// says what each column takes.
func WriteTemplate(w io.Writer, spreadsheet bool, columns []Column) error {
	rows := [][]string{headings(columns), examples(columns)}
	if !spreadsheet {
		return writeCSV(w, rows)
	}
	guide := [][]string{{"Kolom / Column", "Wajib / Needed", "Isi / What it takes", "Contoh / Example"}}
	for _, column := range columns {
		needed := ""
		if column.Needed {
			needed = "Ya / Yes"
		}
		guide = append(guide, []string{column.Heading(), needed, column.About(), column.Example})
	}
	return writeXLSX(w, columns, rows, guide)
}

// About says what a column takes.
func (c Column) About() string {
	about := map[Kind]string{
		Money:    "Angka biasa, misalnya 1250.50 / A plain number, such as 1250.50",
		Quantity: "Angka biasa, misalnya 2.5 / A plain number, such as 2.5",
		Rate:     "Angka biasa, misalnya 15750.25 / A plain number, such as 15750.25",
		Whole:    "Angka bulat / A whole number",
		Date:     "Tanggal, misalnya 2026-12-31 / A date, such as 2026-12-31",
		YesNo:    "Ya atau Tidak / Yes or No",
		Text:     "Teks / Text",
	}[c.Kind]
	if c.Kind == Choice {
		var indonesian, english []string
		for _, option := range c.Options {
			one, two, found := strings.Cut(option.Label, " / ")
			if !found {
				two = one
			}
			indonesian, english = append(indonesian, one), append(english, two)
		}
		about = strings.Join(indonesian, ", ") + " / " + strings.Join(english, ", ")
	}
	if c.Help == "" {
		return about
	}
	one, two, _ := strings.Cut(about, " / ")
	help, inEnglish, _ := strings.Cut(c.Help, " / ")
	return one + ". " + help + " / " + two + ". " + inEnglish
}

// WriteWrong writes the rows that have a problem as they stand in the file, with their number and the reasons, for
// somebody who corrects them. The columns are those of the file.
func WriteWrong(w io.Writer, spreadsheet bool, table Table) error {
	pick := func(values []string) []string {
		var picked []string
		for i, value := range values {
			if table.Present[i] {
				picked = append(picked, value)
			}
		}
		return picked
	}
	rows := [][]string{append([]string{lineHeading, reasonHeading}, pick(headings(table.Columns))...)}
	columns := make([]Column, 2)
	for i, column := range table.Columns {
		if table.Present[i] {
			columns = append(columns, column)
		}
	}
	for _, row := range table.Rows {
		if len(row.Problems) > 0 {
			rows = append(rows, append([]string{strconv.Itoa(row.Line), strings.Join(row.Problems, "; ")}, pick(row.Written)...))
		}
	}
	if spreadsheet {
		return writeXLSX(w, columns, rows, nil)
	}
	return writeCSV(w, rows)
}

func writeCSV(w io.Writer, rows [][]string) error {
	if _, err := io.WriteString(w, "\xef\xbb\xbf"); err != nil { // so that a spreadsheet reads it as UTF-8
		return err
	}
	writer := csv.NewWriter(w)
	for _, row := range rows {
		if err := shared.WriteCSVRow(writer, row...); err != nil {
			return err
		}
	}
	writer.Flush()
	return writer.Error()
}

// writeXLSX formats the columns with codes, numbers of people and other text as text. A spreadsheet then keeps zeros in
// front and long numbers as they are typed. Amounts and days it stores as such, whatever way its language writes them.
func writeXLSX(w io.Writer, columns []Column, rows, guide [][]string) error {
	book := excelize.NewFile()
	defer func() { _ = book.Close() }()
	const sheet = "Data"
	if err := book.SetSheetName(book.GetSheetName(0), sheet); err != nil {
		return err
	}
	if err := fill(book, sheet, columns, rows); err != nil {
		return err
	}
	if guide != nil {
		if _, err := book.NewSheet(guideSheet); err != nil {
			return err
		}
		if err := fill(book, guideSheet, make([]Column, len(guide[0])), guide); err != nil {
			return err
		}
	}
	return book.Write(w)
}

func fill(book *excelize.File, sheet string, columns []Column, rows [][]string) error {
	const asText = 49
	day := "yyyy-mm-dd"
	styles := map[bool]*excelize.Style{false: {NumFmt: asText}, true: {CustomNumFmt: &day}}
	last := ""
	for i, column := range columns {
		name, err := excelize.ColumnNumberToName(i + 1)
		if err != nil {
			return err
		}
		if last = name; amounts(column.Kind) {
			continue
		}
		style, err := book.NewStyle(styles[column.Kind == Date])
		if err != nil {
			return err
		}
		if err := book.SetColStyle(sheet, name, style); err != nil {
			return err
		}
	}
	if err := book.SetColWidth(sheet, "A", last, 24); err != nil {
		return err
	}
	for i, row := range rows {
		for j, value := range row {
			at, err := excelize.CoordinatesToCellName(j+1, i+1)
			if err != nil {
				return err
			}
			if stored, isNumber := asNumber(columns[j], value); isNumber && i > 0 {
				err = book.SetCellFloat(sheet, at, stored, -1, 64)
			} else {
				err = book.SetCellStr(sheet, at, value) // text, also when it begins with =
			}
			if err != nil {
				return err
			}
		}
	}
	bold, err := book.NewStyle(&excelize.Style{NumFmt: asText, Font: &excelize.Font{Bold: true}})
	if err != nil {
		return err
	}
	return book.SetCellStyle(sheet, "A1", last+"1", bold)
}

func amounts(kind Kind) bool {
	return kind == Money || kind == Quantity || kind == Rate || kind == Whole
}

// asNumber returns what a spreadsheet stores for an amount or a day.
func asNumber(column Column, value string) (float64, bool) {
	if day, err := time.Parse(time.DateOnly, value); err == nil && column.Kind == Date {
		return day.Sub(time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)).Hours() / 24, true
	}
	if !amounts(column.Kind) || len(value) > 15 {
		return 0, false
	}
	stored, err := shared.ParseMoney(value)
	return stored, err == nil
}
