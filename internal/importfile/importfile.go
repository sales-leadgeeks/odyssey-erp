// Package importfile reads tables that people filled in with a spreadsheet, CSV or XLSX, and writes the templates for
// them. It knows what a column takes and refuses what could be read in two ways. What the rows are about is the
// business of whoever asks.
package importfile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Kind says what the cells of a column hold.
type Kind int

const (
	Text     Kind = iota // names and addresses, and codes, phone and tax numbers, whose zeros in front count
	Money                // at most two decimals
	Quantity             // at most four decimals
	Rate                 // at most ten decimals
	Whole                // 0, 1, 2
	Date
	YesNo
	Choice // one of the options
)

// Yes and No are the values of a YesNo column.
const (
	Yes = "yes"
	No  = "no"
)

// Option is one of the values of a Choice column, with the words for it.
type Option struct {
	Value string
	Label string   // "Indonesian / English"; both words are understood as well
	Also  []string // other words
}

// Column is a column of a file.
type Column struct {
	Key                 string
	Indonesian, English string   // the heading
	Also                []string // other headings
	Kind                Kind
	Options             []Option
	Needed              bool   // the file is refused without this column, and a new record without a value in it
	Signed              bool   // an amount can be less than zero
	Digits              int    // before the decimal point, 12 if it is not given
	Longest             int    // characters of a text, 200 if it is not given
	Lines               bool   // a text that may have several lines
	Example             string // for the template
	Help                string // "Indonesian / English"
}

// Heading is the title in a template. Either half of it is understood as well.
func (c Column) Heading() string {
	if c.Indonesian == c.English {
		return c.English
	}
	return c.Indonesian + " / " + c.English
}

// Show returns a value as people read it.
func (c Column) Show(value string) string {
	switch {
	case value == Yes && c.Kind == YesNo:
		return "Ya / Yes"
	case value == No && c.Kind == YesNo:
		return "Tidak / No"
	}
	for _, option := range c.Options {
		if option.Value == value {
			return option.Label
		}
	}
	return value
}

// Fixed reports whether the values are words of the program, which a page shows in the language of the reader.
func (c Column) Fixed() bool { return c.Kind == YesNo || c.Kind == Choice }

// Amount reports whether the values are numbers, which stand on the right.
func (c Column) Amount() bool {
	return c.Kind == Money || c.Kind == Quantity || c.Kind == Rate || c.Kind == Whole
}

// Day reports whether the values are days.
func (c Column) Day() bool { return c.Kind == Date }

// Row is a row of a file.
type Row struct {
	Line     int      // as the spreadsheet numbers it
	Values   []string // by column, empty where the cell is
	Written  []string // what stands in the file, by column
	Problems []string // "Indonesian / English"
}

const mostProblems = 10

// Refuse adds what is wrong with the row. After ten things nobody needs more to know that it is.
func (r *Row) Refuse(indonesian, english string) {
	if len(r.Problems) < mostProblems {
		r.Problems = append(r.Problems, indonesian+" / "+english)
	}
}

// Table is a file that was read. A row can have problems; everything else that is wrong refuses the file.
type Table struct {
	Columns []Column
	Present []bool // whether the file has the column
	Rows    []Row
}

// Place returns where the values of a column are.
func (t Table) Place(key string) int {
	return slices.IndexFunc(t.Columns, func(c Column) bool { return c.Key == key })
}

// Get returns the value of a column, empty for one that there is not.
func (t Table) Get(row Row, key string) string {
	if place := t.Place(key); place >= 0 {
		return row.Values[place]
	}
	return ""
}

// Missing lists the headings of columns that the file does not have.
func (t Table) Missing() []string {
	var missing []string
	for i, column := range t.Columns {
		if !t.Present[i] {
			missing = append(missing, column.Heading())
		}
	}
	return missing
}

// Wrong counts the rows with a problem.
func (t Table) Wrong() int {
	count := 0
	for _, row := range t.Rows {
		if len(row.Problems) > 0 {
			count++
		}
	}
	return count
}

// FileError says why a file cannot be read at all, "Indonesian / English".
type FileError struct{ Problems []string }

func (e *FileError) Error() string { return "import file: " + strings.Join(e.Problems, "; ") }

func refuse(indonesian, english string) error {
	return &FileError{Problems: []string{indonesian + " / " + english}}
}

// Problems returns the reasons for which a file was refused, nil if err is something else.
func Problems(err error) []string {
	var refused *FileError
	if errors.As(err, &refused) {
		return refused.Problems
	}
	return nil
}

// Largest is how large a file can be, in bytes.
const Largest = 10 << 20

// cell is what stands in a cell. A spreadsheet knows more than its text.
type cell struct {
	text   string
	number bool   // text is the number as the file stores it
	format string // of a number: how it is shown
	truth  bool   // TRUE or FALSE, text is 1 or 0
	broken bool   // #N/A, #REF! and so on
	open   bool   // a formula that nothing has calculated yet
	early  bool   // dates of the workbook begin in 1904
}

func (c cell) empty() bool { return !c.open && strings.TrimSpace(c.text) == "" }

// written is what people see in the cell. A spreadsheet stores a day as a number, and 00123 as 123. An amount is written
// as it is stored, with all its digits.
func (c cell) written(kind Kind) string {
	switch {
	case c.number && dateFormat(c.format):
		if day, _, wrong := date(c); wrong == "" {
			return day
		}
	case c.number && kind == Text:
		value, clear := shown(c)
		if clear {
			return value
		}
		if whole, sure := inDigits(value); sure && plainFormat(c.format) {
			return shortened(whole)
		}
	}
	return c.text
}

// line is a row of cells before anything is known about them.
type line struct {
	number int
	cells  []cell
}

// Read reads a file with at most most rows, until the context ends. The kind of the file is taken from its content.
func Read(ctx context.Context, content []byte, columns []Column, most int) (Table, error) {
	if len(content) > Largest {
		return Table{}, refuse(fmt.Sprintf("Berkas paling besar %d MB; bagi menjadi beberapa berkas", Largest>>20), fmt.Sprintf("A file is at most %d MB; divide it into several files", Largest>>20))
	}
	read := readCSV
	switch {
	case strings.HasPrefix(string(content[:min(4, len(content))]), "PK\x03\x04"):
		read = readXLSX
	case strings.HasPrefix(string(content[:min(4, len(content))]), "\xd0\xcf\x11\xe0"):
		return Table{}, refuse("Ini berkas Excel lama atau yang diberi kata sandi; simpan sebagai .xlsx tanpa kata sandi, atau CSV UTF-8", "This is an old Excel file or one with a password; save it as .xlsx without a password, or as CSV UTF-8")
	}
	// One row more than allowed is enough to know, and the headings are one.
	lines, err := read(ctx, content, most+2)
	if err != nil {
		return Table{}, err
	}
	if len(lines) == 0 {
		return Table{}, refuse("Berkasnya kosong", "The file is empty")
	}
	if len(lines) == 1 {
		return Table{}, refuse("Berkas ini hanya berisi judul kolom", "This file has headings and nothing else")
	}
	if len(lines) > most+1 {
		return Table{}, refuse(fmt.Sprintf("Berkas paling banyak %d baris; bagi menjadi beberapa berkas", most), fmt.Sprintf("A file has at most %d rows; divide it into several files", most))
	}
	places, err := find(lines[0].cells, columns)
	if err != nil {
		return Table{}, err
	}
	table := Table{Columns: columns, Present: make([]bool, len(columns)), Rows: make([]Row, len(lines)-1)}
	for column := range columns {
		table.Present[column] = slices.Contains(places, column)
	}
	readers, example := make([]reader, len(columns)), make([]string, len(columns))
	for i, column := range columns {
		readers[i] = newReader(column)
		example[i], _, _ = readers[i](cell{text: column.Example})
	}
	for i, line := range lines[1:] {
		if err := ctx.Err(); err != nil {
			return Table{}, err
		}
		row := Row{Line: line.number, Values: make([]string, len(columns)), Written: make([]string, len(columns))}
		for at, c := range line.cells {
			column := beyond
			if at < len(places) {
				column = places[at]
			}
			if column < 0 {
				if column == beyond && !c.empty() {
					row.Refuse(fmt.Sprintf("Ada isi tanpa judul kolom: %q. Beri tanda kutip pada nilai yang memakai koma", short(c.text)), fmt.Sprintf("A cell has no heading: %q. Put quotes around values with a comma", short(c.text)))
				}
				continue
			}
			row.Written[column] = c.written(columns[column].Kind)
			value, indonesian, english := readers[column](c)
			if english != "" {
				name, inEnglish := columns[column].Indonesian, columns[column].English
				row.Refuse(name+": "+indonesian, inEnglish+": "+english)
			}
			row.Values[column] = value
		}
		if len(row.Problems) == 0 && slices.Equal(row.Values, example) {
			row.Refuse("Ini baris contoh dari templat; hapus", "This is the example of the template; delete it")
		}
		table.Rows[i] = row
	}
	return table, nil
}

// Form reads what somebody has typed for one row, by the rules for files.
func Form(columns []Column, typed func(key string) string) Row {
	row := Row{Values: make([]string, len(columns)), Written: make([]string, len(columns))}
	for i, column := range columns {
		c := cell{text: typed(column.Key)}
		value, indonesian, english := newReader(column)(c)
		if english != "" {
			row.Refuse(column.Indonesian+": "+indonesian, column.English+": "+english)
		}
		row.Values[i], row.Written[i] = value, c.text
	}
	return row
}

func short(text string) string {
	if runes := []rune(text); len(runes) > 40 {
		return string(runes[:40]) + "…"
	}
	return text
}

// What a column of the file can be other than one of the columns.
const (
	beyond = -1 // it has no heading
	ours   = -2 // the list of wrong rows added it
)

// The headings that the list of wrong rows puts in front. Somebody corrects the rows in it and sends it back.
const (
	lineHeading   = "Baris / Row"
	reasonHeading = "Alasan / Reason"
)

func plain(heading string) string { return strings.ToLower(strings.Join(strings.Fields(heading), " ")) }

// find tells for every column of the file which one it is. Everything has to be clear: a heading that is not known may
// be one that was written wrongly.
func find(headings []cell, columns []Column) ([]int, error) {
	known := map[string]int{plain(lineHeading): ours, plain(reasonHeading): ours}
	for i, column := range columns {
		for _, name := range append([]string{column.Heading(), column.Indonesian, column.English}, column.Also...) {
			known[plain(name)] = i
		}
	}
	places, taken := make([]int, len(headings)), map[int]string{}
	var problems []string
	add := func(indonesian, english string) { problems = append(problems, indonesian+" / "+english) }
	for i, heading := range headings {
		name := strings.TrimSpace(heading.text)
		column, found := known[plain(name)]
		switch {
		case name == "":
			places[i] = beyond
			continue
		case !found:
			add(fmt.Sprintf("Judul kolom %q tidak dikenal", short(name)), fmt.Sprintf("The heading %q is not known", short(name)))
			continue
		}
		if column >= 0 {
			if other, twice := taken[column]; twice {
				add(fmt.Sprintf("Dua kolom berisi hal yang sama: %q dan %q", other, short(name)), fmt.Sprintf("Two columns mean the same: %q and %q", other, short(name)))
				continue
			}
			taken[column] = name
		}
		places[i] = column
	}
	for i, column := range columns {
		if _, there := taken[i]; column.Needed && !there {
			add(fmt.Sprintf("Kolom %q tidak ada", column.Indonesian), fmt.Sprintf("There is no column %q", column.English))
		}
	}
	if len(problems) > 0 {
		const most = 10
		if len(problems) > most {
			problems = append(problems[:most], "Dan lainnya / And others")
		}
		return nil, &FileError{Problems: problems}
	}
	return places, nil
}
