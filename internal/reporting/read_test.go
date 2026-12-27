package reporting

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestDatasetsAreWhole: what a dataset names is there, in both languages, and somebody can be given the right.
func TestDatasetsAreWhole(t *testing.T) {
	permissions := shared.AllPermissionNames()
	seen := map[string]bool{}
	for _, d := range Datasets {
		require.False(t, seen[d.Key], d.Key)
		seen[d.Key] = true
		require.NotEmpty(t, d.Opens, d.Key)
		for _, p := range d.Opens {
			require.Contains(t, permissions, p, d.Key)
			require.NotContains(t, []string{"hr.compensation.view", "payroll.view"}, p, "salaries are no dataset")
		}
		require.Contains(t, d.SQL, "$1", d.Key)
		require.Equal(t, d.Covers == FromTo, strings.Contains(d.SQL, "$3"), d.Key)
		keys := map[string]bool{}
		for _, c := range d.Offers() {
			require.False(t, keys[c.Key], "%s %s", d.Key, c.Key)
			keys[c.Key] = true
			require.Contains(t, c.Name, " / ", "%s %s", d.Key, c.Key)
			for _, word := range c.Words {
				require.NotEmpty(t, word)
			}
			if c.In != "" {
				in, ok := d.Column(c.In)
				require.True(t, ok && in.Kind == Text && c.isNumber(), "%s %s", d.Key, c.Key)
			}
			require.False(t, c.Kind == Quantity && c.In == "", "%s %s has no unit", d.Key, c.Key)
			for _, key := range c.needs {
				n, ok := d.Column(key)
				require.True(t, ok && n.isNumber() && n.In == "", "%s %s", d.Key, key)
			}
		}
		require.Contains(t, d.Name, " / ")
		require.Contains(t, d.About, " / ")
		require.True(t, slices.ContainsFunc(Words, func(w Word) bool { return w.Key == d.Over }), d.Key)
		_, err := d.NewDefinition().Check()
		require.NoError(t, err, d.Key)
	}
}

// sold is a dataset in memory.
var sold = Dataset{Key: "sold", Name: "Terjual / Sold", Columns: []Column{
	{Key: "day", Name: "Tanggal / Date", Kind: Date}, {Key: "code", Name: "Kode / Code", Kind: Text},
	{Key: "kind", Name: "Jenis / Kind", Kind: Text, Words: map[string]string{"A": "Satu / One"}},
	money("net", "Nilai / Net", "currency"), currency, money("base", "Nilai / Value", ""),
	{Key: "days", Name: "Hari / Days", Kind: Number, Average: true},
}}

// made puts rows together without a database; an empty number is none.
func made(t *testing.T, set Dataset, def Definition, rows ...string) *Result {
	t.Helper()
	p, err := newPlan(set, def)
	require.NoError(t, err)
	out := &Result{Dataset: set, Definition: def, From: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), Until: time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)}
	m := &making{plan: p, alone: def.Alone, byKey: map[string]*group{}, totals: map[string]map[string]*group{}, all: p.newGroup(nil)}
	for _, line := range rows {
		var raw [][]byte
		for _, value := range strings.Split(line, "|") {
			if value == "" {
				raw = append(raw, nil)
				continue
			}
			raw = append(raw, []byte(value))
		}
		row, err := p.cells(raw)
		require.NoError(t, err)
		require.NoError(t, m.take(row))
		out.Read++
	}
	m.finish(out, "IDR", 31)
	return out
}

func lines(rows [][]Cell) (out []string) {
	for _, row := range rows {
		var cells []string
		for _, c := range row {
			if c.Some {
				cells = append(cells, plain(c.Number, 0))
			} else {
				cells = append(cells, c.Text)
			}
		}
		out = append(out, strings.Join(cells, "|"))
	}
	return out
}

func TestRowsArePutTogetherExactly(t *testing.T) {
	rows := []string{
		"2026-03-01|0012|A|0.10|IDR|0.10|3", "2026-03-02|0012|A|0.20|IDR|0.20|", "2026-03-02|0012|A|99999999999999.99|USD|0.01|4", "2026-03-03|7|B|1|IDR|1|1",
	}
	// Currencies stay apart although nobody asked for the column that says them, and an average leaves out what has no number.
	r := made(t, sold, Definition{Columns: []string{"code", "net", "base", "days"}, Sort: "net", Down: true}, rows...)
	require.Equal(t, []string{"7|1|IDR|1|1", "0012|0.3|IDR|0.3|3", "0012|99999999999999.99|USD|0.01|4"}, lines(r.Rows))
	require.Equal(t, []string{"|1.3|IDR|1.31|2.67", "|99999999999999.99|USD||"}, lines(r.Totals))
	require.Equal(t, "Nilai (IDR) / Value (IDR)", r.Columns[3].Name)
	require.Equal(t, "Hari, rata-rata / Days, average", r.Columns[4].Name)

	r = made(t, sold, Definition{Columns: []string{"kind", rowsKey}, Filters: []Filter{{Column: "code", How: Is, Value: " 0012 "}, {Column: "net", From: "0.15"}, {Column: "day", From: "2026-03-02"}}}, rows...)
	require.Equal(t, []string{"A|2"}, lines(r.Rows))
	require.Equal(t, []string{"|2"}, lines(r.Totals))
	r = made(t, sold, Definition{Columns: []string{"code"}, Filters: []Filter{{Column: "kind", How: IsNot, Value: "a"}}}, rows...)
	require.Equal(t, []string{"7"}, lines(r.Rows))
	require.Empty(t, r.Totals)
	r = made(t, sold, Definition{Columns: []string{"day", "net"}, Alone: true, Sort: "day", Down: true}, rows...)
	require.Equal(t, "2026-03-03|1|IDR", lines(r.Rows)[0])
	require.Len(t, r.Rows, 4)
}

func TestWhatADefinitionCannotSay(t *testing.T) {
	good := Definition{Dataset: "sales", Columns: []string{"customer", "net"}, Period: Period{Word: "last-month"}}
	for name, change := range map[string]func(*Definition){
		"uses data that is no longer there":    func(d *Definition) { d.Dataset = "users" },
		"are gone or have changed: password":   func(d *Definition) { d.Columns = append(d.Columns, "password") },
		"are gone or have changed: x; DROP":    func(d *Definition) { d.Filters = []Filter{{Column: "x; DROP", How: Is, Value: "1"}} },
		"are gone or have changed: rows desc":  func(d *Definition) { d.Sort = "rows desc" },
		"Choose at least one column":           func(d *Definition) { d.Columns = nil },
		"Sort by a column that is shown":       func(d *Definition) { d.Sort = "tax" },
		"enter the text to look for":           func(d *Definition) { d.Filters = []Filter{{Column: "customer", How: Is}} },
		"choose how to filter":                 func(d *Definition) { d.Filters = []Filter{{Column: "customer", How: "like", Value: "a"}} },
		"write a number like 1500.50":          func(d *Definition) { d.Filters = []Filter{{Column: "net", From: "1e9"}} },
		"there is no such day":                 func(d *Definition) { d.Filters = []Filter{{Column: "day", From: "2026-02-30"}} },
		"worked out of the rows":               func(d *Definition) { d.Filters = []Filter{{Column: "rows", From: "2"}} },
		"gone or have changed: Net, back then": func(d *Definition) { d.Known = map[string]Known{"net": {Name: "Bersih / Net, back then", Kind: Text}} },
	} {
		def := good
		def.Columns = slices.Clone(good.Columns)
		change(&def)
		_, err := def.Check()
		require.ErrorContains(t, err, name)
		var said *shared.ValidationError
		require.True(t, errors.As(err, &said), name)
	}
	_, err := good.Remember().Check()
	require.NoError(t, err)
	// An address says the same as the definition.
	good.Filters = []Filter{{Column: "customer", How: Has, Value: "a&b=c"}, {Column: "net", From: "-1", Until: "2.5"}}
	good.Sort, good.Down, good.Alone, good.Period = "net", true, true, Period{Word: Dates, From: "2026-01-01", Until: "2026-01-31"}
	q, err := url.ParseQuery(good.Query().Encode())
	require.NoError(t, err)
	require.Equal(t, good, FromQuery(q))
}

func TestPeriods(t *testing.T) {
	today := time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC)
	for word, want := range map[string]string{
		"today": "2026-02-28 2026-02-28", "yesterday": "2026-02-27 2026-02-27", "last-7-days": "2026-02-22 2026-02-28", "last-30-days": "2026-01-30 2026-02-28",
		"this-month": "2026-02-01 2026-02-28", "last-month": "2026-01-01 2026-01-31", "this-quarter": "2026-01-01 2026-03-31", "last-quarter": "2025-10-01 2025-12-31",
		"this-year": "2026-01-01 2026-12-31", "last-year": "2025-01-01 2025-12-31", "this-fiscal-year": "2025-04-01 2026-03-31", "last-fiscal-year": "2024-04-01 2025-03-31",
		"last-12-months": "2025-03-01 2026-02-28", "next-30-days": "2026-02-28 2026-03-29", "next-90-days": "2026-02-28 2026-05-28",
	} {
		from, until, err := Period{Word: word}.Days(today, time.April)
		require.NoError(t, err, word)
		require.Equal(t, want, from.Format(time.DateOnly)+" "+until.Format(time.DateOnly), word)
	}
	require.Len(t, Words, 16, "each word has a case above, and dates one below")
	_, until, err := Period{Word: "this-year"}.covered(AtTheEnd, today, time.January)
	require.NoError(t, err)
	require.Equal(t, today, until, "nobody knows the end of the year yet")
	for want, p := range map[string]Period{
		"Choose a period":                      {Word: "since forever"},
		"Enter the first and the last day":     {Word: Dates, From: "2026-02-02"},
		"the first one before the last":        {Word: Dates, From: "2026-02-02", Until: "2026-02-01"},
		"looks back at most 5 years":           {Word: Dates, From: "2020-12-31", Until: "2026-02-01"},
		"A report looks at most one year ahea": {Word: Dates, From: "2026-02-02", Until: "2027-03-01"},
	} {
		_, _, err := p.covered(FromTo, today, time.January)
		require.ErrorContains(t, err, want)
	}
	_, _, err = Period{Word: Dates, From: "2021-01-01", Until: "2026-02-01"}.covered(FromTo, today, time.January)
	require.NoError(t, err)
}

// TestFewPeopleAreNotShown: neither in their group nor by taking away one number from another.
func TestFewPeopleAreNotShown(t *testing.T) {
	for _, c := range []struct {
		groups []string
		want   string
		hidden bool
	}{
		{[]string{"a 9", "b 5"}, "a 9, b 5", false},
		{[]string{"a 9", "b 3", "c 2", "d 1"}, "a 9, " + FewPeople + " 6", true},
		{[]string{"a 9", "b 7", "c 2"}, "a 9, " + FewPeople + " 9", true}, // c alone could be found out from the total
		{[]string{"a 3"}, "", true},
		{[]string{"a 9", "b 1"}, FewPeople + " 10", true},
		{nil, "", false},
	} {
		var rows [][]cell
		for _, g := range c.groups {
			name, count, _ := strings.Cut(g, " ")
			rows = append(rows, []cell{{text: name}, {number: fx.MustDecimal(count), some: true}})
		}
		rows, hidden := withoutFew(rows, 1, 5)
		var got []string
		for _, row := range rows {
			got = append(got, row[0].text+" "+plain(row[1].number, 0))
		}
		require.Equal(t, c.want, strings.Join(got, ", "))
		require.Equal(t, c.hidden, hidden)
	}
}

func TestFilesSayWhatThePageSays(t *testing.T) {
	r := made(t, sold, Definition{Columns: []string{"day", "code", "kind", "net", "base", "days"}, Alone: true, Filters: []Filter{{Column: "net", From: "-5"}}},
		"2026-03-01|0012|A|12345678901234.56|IDR|12345678901234.56|3", `2026-03-02|=HYPERLINK("http://x")|B|-0.10|IDR|-0.10|`, "2026-03-02|+62811|A|1|USD|16000|10")
	page := tableOf(r, "Uji / Test", 2)
	require.Equal(t, 1, page.More())
	require.Equal(t, "12.345.678.901.234,56", page.Body[0][3].Text)
	require.Equal(t, value{Text: "Satu / One", Ours: true}, page.Body[0][2])

	content, err := r.file("Uji / Test", CSV)
	require.NoError(t, err)
	table, err := csv.NewReader(bytes.NewReader(content)).ReadAll()
	require.NoError(t, err)
	require.Equal(t, [][]string{
		{"No. / No.", "Tanggal / Date", "Kode / Code", "Jenis / Kind", "Nilai / Net", "Mata uang / Currency", "Nilai (IDR) / Value (IDR)", "Hari / Days"},
		{"1", "2026-03-01", "0012", "Satu / One", "12345678901234.56", "IDR", "12345678901234.56", "3"},
		{"2", "2026-03-02", `'=HYPERLINK("http://x")`, "B", "-0.10", "IDR", "-0.10", ""},
		{"3", "2026-03-02", "'+62811", "Satu / One", "1.00", "USD", "16000.00", "10"},
		{"Total / Total", "", "", "", "12345678901234.46", "IDR", "12345678917234.46", "6.5"},
		{"Total / Total", "", "", "", "1.00", "USD", "", ""},
	}, table)
	require.Equal(t, "12.345.678.917.234,46", page.Foot[0][5].Text)

	content, err = r.file("Uji / Test", XLSX)
	require.NoError(t, err)
	book, err := excelize.OpenReader(bytes.NewReader(content))
	require.NoError(t, err)
	defer func() { _ = book.Close() }()
	sheet := book.GetSheetList()[0]
	raw := func(at string) string {
		t.Helper()
		text, err := book.GetCellValue(sheet, at, excelize.Options{RawCellValue: true})
		require.NoError(t, err)
		return text
	}
	shown := func(at string) string {
		t.Helper()
		text, err := book.GetCellValue(sheet, at)
		require.NoError(t, err)
		return text
	}
	require.Equal(t, "2026-03-01", shown("B2"))
	require.Equal(t, "46082", raw("B2"), "a date and not a text")
	require.Equal(t, "0012", raw("C2"))
	require.Equal(t, `=HYPERLINK("http://x")`, raw("C3"))
	formula, err := book.GetCellFormula(sheet, "C3")
	require.NoError(t, err)
	require.Empty(t, formula)
	kind, err := book.GetCellType(sheet, "C3")
	require.NoError(t, err)
	require.Equal(t, excelize.CellTypeSharedString, kind)
	require.Equal(t, "Total / Total", raw("A5"))
	require.Equal(t, "", raw("H3"))
	about, err := book.GetRows(book.GetSheetList()[1])
	require.NoError(t, err)
	require.Contains(t, about, []string{"Saringan / Filter: Nilai / Net", "≥ -5"})
	// The digits themselves, which a floating number would not keep.
	files, err := zip.NewReader(bytes.NewReader(content), int64(len(content)))
	require.NoError(t, err)
	f, err := files.Open("xl/worksheets/sheet1.xml")
	require.NoError(t, err)
	xml, err := io.ReadAll(f)
	require.NoError(t, err)
	require.Contains(t, string(xml), "<v>12345678901234.56</v>")
	require.Contains(t, string(xml), "<v>12345678917234.46</v>")
	require.Equal(t, "test-2026-03-31.xlsx", r.FileName("Uji / Test", XLSX))
}

// TestTooMuchIsRefused: a report that is cut off would look whole.
func TestTooMuchIsRefused(t *testing.T) {
	p, err := newPlan(sold, Definition{Columns: []string{"code"}, Alone: true})
	require.NoError(t, err)
	m := &making{plan: p, alone: true, all: p.newGroup(nil)}
	row, err := p.cells([][]byte{nil, []byte("1"), nil, nil, nil, nil, nil})
	require.NoError(t, err)
	for range MaxRows {
		require.NoError(t, m.take(row))
	}
	require.ErrorContains(t, m.take(row), "This report has more than 50000 rows")
}

// TestAPageAnswersBeforeItsTimeIsUp: reading ends early enough to say so.
func TestAPageAnswersBeforeItsTimeIsUp(t *testing.T) {
	for request, want := range map[time.Duration]time.Duration{15 * time.Second: 10 * time.Second, 5 * time.Minute: Patience, 0: Patience, 4 * time.Second: 2 * time.Second} {
		r := NewReader(nil).ForPages(request)
		require.Equal(t, want, r.patience, request.String())
		require.LessOrEqual(t, r.queue, 2*time.Second)
	}
	require.Equal(t, Patience, NewReader(nil).patience, "a worker has all the time")
}
