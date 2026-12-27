package reporting

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Definition says what a report shows. It names columns of its dataset and nothing else.
type Definition struct {
	Dataset string   `json:"dataset"`
	Columns []string `json:"columns"`
	// Alone shows each row by itself. Otherwise those with the same texts and dates are put together and their numbers added.
	Alone   bool     `json:"alone,omitempty"`
	Filters []Filter `json:"filters,omitempty"`
	Sort    string   `json:"sort,omitempty"`
	Down    bool     `json:"down,omitempty"`
	Period  Period   `json:"period"`

	// Known is what the columns were when the report was saved, to say it when one of them is gone or has become another.
	Known map[string]Known `json:"known,omitempty"`
}

// Known is a column as it was.
type Known struct {
	Name string `json:"name"`
	Kind Kind   `json:"kind"`
}

// Filter keeps the rows whose column has a text, or a number or a date in a range.
type Filter struct {
	Column string `json:"column"`
	How    string `json:"how,omitempty"`   // of a text: Is, IsNot, Has
	Value  string `json:"value,omitempty"` // of a text
	From   string `json:"from,omitempty"`  // of a number or a date; both ends belong to it
	Until  string `json:"until,omitempty"`
}

// What a filter does with a text.
const (
	Is    = "is"
	IsNot = "not"
	Has   = "has"
)

// Period is one in words, which moves on with the calendar, or from one day to another.
type Period struct {
	Word  string `json:"word"`
	From  string `json:"from,omitempty"`
	Until string `json:"until,omitempty"`
}

// Dates is the word for a period that is given by its days.
const Dates = "dates"

// Word is a period in words.
type Word struct{ Key, Name string }

// Words are the periods in words, in the order in which they are offered.
var Words = []Word{
	{"today", "Hari ini / Today"}, {"yesterday", "Kemarin / Yesterday"}, {"last-7-days", "7 hari terakhir / Last 7 days"}, {"last-30-days", "30 hari terakhir / Last 30 days"},
	{"this-month", "Bulan ini / This month"}, {"last-month", "Bulan lalu / Last month"}, {"this-quarter", "Kuartal ini / This quarter"}, {"last-quarter", "Kuartal lalu / Last quarter"},
	{"this-year", "Tahun kalender ini / This calendar year"}, {"last-year", "Tahun kalender lalu / Last calendar year"}, {"this-fiscal-year", "Tahun buku ini / This financial year"}, {"last-fiscal-year", "Tahun buku lalu / Last financial year"},
	{"last-12-months", "12 bulan terakhir / Last 12 months"}, {"next-30-days", "30 hari ke depan / Next 30 days"}, {"next-90-days", "90 hari ke depan / Next 90 days"}, {Dates, "Dari tanggal sampai tanggal / From one day to another"},
}

// Limits of a report. One that is reached is said; nothing is cut off.
const (
	MaxRead  = 300_000 // rows of the dataset in the period
	MaxRows  = 50_000  // rows of the report
	Patience = 30 * time.Second
	LookBack = 5 // years
	Ahead    = 1 // year
)

var errDates = shared.NewValidationError("", "Isi tanggal awal dan akhir periode, yang awal lebih dulu / Enter the first and the last day of the period, the first one before the last")

// Days are the first and the last day of a period.
func (p Period) Days(today time.Time, yearStarts time.Month) (from, until time.Time, err error) {
	first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, time.UTC)
	quarter := first.AddDate(0, -int(first.Month()-1)%3, 0)
	year := time.Date(today.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	fiscal := time.Date(today.Year(), yearStarts, 1, 0, 0, 0, 0, time.UTC)
	if fiscal.After(today) {
		fiscal = fiscal.AddDate(-1, 0, 0)
	}
	switch p.Word {
	case "today":
		return today, today, nil
	case "yesterday":
		return today.AddDate(0, 0, -1), today.AddDate(0, 0, -1), nil
	case "last-7-days":
		return today.AddDate(0, 0, -6), today, nil
	case "last-30-days":
		return today.AddDate(0, 0, -29), today, nil
	case "this-month":
		return first, first.AddDate(0, 1, -1), nil
	case "last-month":
		return first.AddDate(0, -1, 0), first.AddDate(0, 0, -1), nil
	case "this-quarter":
		return quarter, quarter.AddDate(0, 3, -1), nil
	case "last-quarter":
		return quarter.AddDate(0, -3, 0), quarter.AddDate(0, 0, -1), nil
	case "this-year":
		return year, year.AddDate(1, 0, -1), nil
	case "last-year":
		return year.AddDate(-1, 0, 0), year.AddDate(0, 0, -1), nil
	case "this-fiscal-year":
		return fiscal, fiscal.AddDate(1, 0, -1), nil
	case "last-fiscal-year":
		return fiscal.AddDate(-1, 0, 0), fiscal.AddDate(0, 0, -1), nil
	case "last-12-months":
		return first.AddDate(-1, 1, 0), first.AddDate(0, 1, -1), nil
	case "next-30-days":
		return today, today.AddDate(0, 0, 29), nil
	case "next-90-days":
		return today, today.AddDate(0, 0, 89), nil
	case Dates:
		from, err = time.Parse(time.DateOnly, p.From)
		if err == nil {
			until, err = time.Parse(time.DateOnly, p.Until)
		}
		if err != nil || until.Before(from) {
			return from, until, errDates
		}
	default:
		return from, until, shared.NewValidationError("", "Pilih periode / Choose a period")
	}
	return from, until, nil
}

// covered are the days that a dataset is asked for: how things are at the end of a day is known until today.
func (p Period) covered(covers Covers, today time.Time, yearStarts time.Month) (from, until time.Time, err error) {
	if covers == Now {
		return today, today, nil
	}
	if from, until, err = p.Days(today, yearStarts); err != nil {
		return from, until, err
	}
	if covers == AtTheEnd {
		if until.After(today) {
			until = today
		}
		from = until
	}
	if oldest := today.AddDate(-LookBack, 0, 0); from.Before(oldest) && from.Before(time.Date(oldest.Year(), 1, 1, 0, 0, 0, 0, time.UTC)) {
		return from, until, shared.NewValidationError("", fmt.Sprintf("Laporan melihat paling jauh %d tahun ke belakang; pilih awal yang lebih baru / A report looks back at most %d years; choose a later first day", LookBack, LookBack))
	}
	if until.After(today.AddDate(Ahead, 0, 0)) {
		return from, until, shared.NewValidationError("", "Laporan melihat paling jauh satu tahun ke depan / A report looks at most one year ahead")
	}
	return from, until, nil
}

// names are the columns that a definition names, each once.
func (d Definition) names() []string {
	all := slices.Clone(d.Columns)
	for _, f := range d.Filters {
		all = append(all, f.Column)
	}
	if d.Sort != "" {
		all = append(all, d.Sort)
	}
	slices.Sort(all)
	return slices.Compact(all)
}

// Remember writes down what the columns are now.
func (d Definition) Remember() Definition {
	d.Known = map[string]Known{}
	if set, ok := Find(d.Dataset); ok {
		for _, key := range d.names() {
			if c, ok := set.Column(key); ok {
				d.Known[key] = Known{Name: c.Name, Kind: c.Kind}
			}
		}
	}
	return d
}

// Lost names the columns that are gone or have become something else since the report was saved.
func (d Definition) Lost() []string {
	set, ok := Find(d.Dataset)
	if !ok {
		return nil
	}
	var lost []string
	for _, key := range d.names() {
		c, found := set.Column(key)
		was, saved := d.Known[key]
		if !found || (saved && was.Kind != c.Kind) {
			lost = append(lost, cmp.Or(was.Name, key))
		}
	}
	return lost
}

// Check says what is wrong with a definition.
func (d Definition) Check() (Dataset, error) {
	set, ok := Find(d.Dataset)
	if !ok {
		return set, shared.NewValidationError("", "Laporan ini memakai data yang sudah tidak ada / This report uses data that is no longer there")
	}
	if lost := d.Lost(); len(lost) > 0 {
		id, en := make([]string, len(lost)), make([]string, len(lost))
		for i, name := range lost {
			id[i], en[i] = halves(name)
		}
		return set, shared.NewValidationError("", "Kolom ini sudah tidak ada atau berubah: "+strings.Join(id, ", ")+". Pilih kolom lain / These columns are gone or have changed: "+strings.Join(en, ", ")+". Choose others")
	}
	if len(d.Columns) == 0 {
		return set, shared.NewValidationError("", "Pilih setidaknya satu kolom / Choose at least one column")
	}
	if d.Sort != "" && !slices.Contains(d.Columns, d.Sort) {
		return set, shared.NewValidationError("", "Urutkan menurut kolom yang ditampilkan / Sort by a column that is shown")
	}
	for _, f := range d.Filters {
		c, _ := set.Column(f.Column)
		if _, err := f.compile(c, 0); err != nil {
			return set, err
		}
	}
	return set, nil
}

// halves are the Indonesian and the English part of a name.
func halves(name string) (id, en string) {
	id, en, ok := strings.Cut(name, " / ")
	if !ok {
		en = id
	}
	return id, en
}

// compile returns whether a cell in a place passes the filter.
func (f Filter) compile(c Column, place int) (func(row []cell) bool, error) {
	id, en := halves(c.Name)
	wrong := func(idWhat, enWhat string) error {
		return shared.NewValidationError("", fmt.Sprintf("Saringan %s: %s / Filter on %s: %s", id, idWhat, en, enWhat))
	}
	if c.from != nil || c.Key == rowsKey {
		return nil, wrong("kolom ini dihitung dari baris dan tidak dapat disaring", "this column is worked out of the rows and cannot be filtered")
	}
	switch c.Kind {
	case Text:
		want := strings.ToLower(strings.TrimSpace(f.Value))
		if want == "" {
			return nil, wrong("isi teks yang dicari", "enter the text to look for")
		}
		switch f.How {
		case Is:
			return func(row []cell) bool { return strings.ToLower(row[place].text) == want }, nil
		case IsNot:
			return func(row []cell) bool { return strings.ToLower(row[place].text) != want }, nil
		case Has:
			return func(row []cell) bool { return strings.Contains(strings.ToLower(row[place].text), want) }, nil
		}
		return nil, wrong("pilih cara menyaring", "choose how to filter")
	case Date:
		for _, day := range []string{f.From, f.Until} {
			if _, err := time.Parse(time.DateOnly, day); day != "" && err != nil {
				return nil, wrong("tanggal ini tidak ada", "there is no such day")
			}
		}
		return func(row []cell) bool {
			day := row[place].text
			return day != "" && day >= f.From && (f.Until == "" || day <= f.Until)
		}, nil
	}
	var ends [2]*fx.Decimal
	for i, text := range []string{f.From, f.Until} {
		if text == "" {
			continue
		}
		if !plainNumber.MatchString(text) {
			return nil, wrong("tulis angka seperti 1500.50", "write a number like 1500.50")
		}
		n := fx.MustDecimal(text)
		ends[i] = &n
	}
	return func(row []cell) bool {
		c := row[place]
		return c.some && (ends[0] == nil || c.number.Cmp(*ends[0]) >= 0) && (ends[1] == nil || c.number.Cmp(*ends[1]) <= 0)
	}, nil
}
