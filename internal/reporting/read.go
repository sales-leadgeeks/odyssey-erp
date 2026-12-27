package reporting

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ErrNotAllowed is returned to a reader who does not have the right of the dataset.
var ErrNotAllowed = errors.New("reporting: the reader may not see this data")

func init() {
	shared.RegisterUserSafeMessage(ErrBusy, "Banyak laporan sedang dibuat pada saat yang sama; coba lagi sebentar lagi / Many reports are being made at the same time; try again in a moment")
	shared.RegisterUserSafeMessage(ErrNotAllowed, "Anda tidak memiliki izin untuk data laporan ini / You do not have the permission for the data of this report")
}

var plainNumber = regexp.MustCompile(`^-?[0-9]{1,18}(\.[0-9]{1,6})?$`)

// cell is a value of the database: a text, a date like 2026-03-01, or a number.
type cell struct {
	text   string
	number fx.Decimal
	some   bool // there is a number
}

// Cell is a value of a report.
type Cell struct {
	Text   string
	Number fx.Decimal
	Some   bool // there is a number
}

// Shown is a column of a report. Name says more than that of the dataset: the currency, or that it is an average.
type Shown struct {
	Column
	Name string
}

// Result is a report that was made. Totals are of all its rows; there is one for each currency and unit.
type Result struct {
	Dataset     Dataset
	Definition  Definition
	From, Until time.Time
	Columns     []Shown
	Rows        [][]Cell
	Totals      [][]Cell
	Read        int    // rows of the dataset
	Hidden      bool   // groups of few people were put together
	LeftOut     string // rows that the reader may not see, see Part
	MadeAt      time.Time
}

// Reader makes reports. Only so many at a time: one of the longest takes a few hundred megabytes as a spreadsheet.
type Reader struct {
	pool     *pgxpool.Pool
	reading  chan struct{} // one place for each report that is read at the same time
	files    chan struct{} // one for each file, from its first row until it is ready
	patience time.Duration // for reading
	queue    time.Duration // how long to wait for a place
	now      func() time.Time
}

// NewReader returns a reader for a worker: it has all the time there is, and waits for its turn.
func NewReader(pool *pgxpool.Pool) *Reader {
	return &Reader{pool: pool, reading: make(chan struct{}, 4), files: make(chan struct{}, 2), patience: Patience, queue: 10 * time.Minute, now: time.Now}
}

// answers is how much of the time for a request is kept for its answer.
const answers = 5 * time.Second

// ForPages makes it one for pages, whose requests are cut off after a time, 0 for never. A report that takes longer is
// refused before that, so that people hear why, and nobody waits for a place while their request runs out.
func (r *Reader) ForPages(request time.Duration) *Reader {
	if request > 0 {
		r.patience = min(r.patience, max(request-answers, request/2))
	}
	r.queue = 2 * time.Second
	return r
}

// ErrBusy is returned when there are too many reports at the same time.
var ErrBusy = errors.New("reporting: too many reports at the same time")

// enter takes a place.
func (r *Reader) enter(ctx context.Context, places chan struct{}) (leave func(), err error) {
	timer := time.NewTimer(r.queue)
	defer timer.Stop()
	select {
	case places <- struct{}{}:
		return func() { <-places }, nil
	case <-timer.C:
		return nil, ErrBusy
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrBusy
		}
		return nil, ctx.Err()
	}
}

// SetNow changes the clock.
func (r *Reader) SetNow(now func() time.Time) { r.now = now }

// sum is what a number of several rows adds up to.
type sum struct {
	total fx.Decimal
	count int
}

func (s *sum) add(c cell) {
	if c.some {
		s.total, s.count = s.total.Add(c.number), s.count+1
	}
}

// columns are those of a report and where they come from.
type plan struct {
	set     Dataset
	shown   []Column
	read    []Column       // of the statement
	place   map[string]int // in the statement
	numbers []int          // places of those to add up
	keys    []int          // places of the texts and dates that are shown
	pass    []func([]cell) bool
}

func newPlan(set Dataset, def Definition) (*plan, error) {
	p := &plan{set: set, place: map[string]int{}}
	for _, c := range set.Columns {
		if c.from == nil {
			p.place[c.Key] = len(p.read)
			p.read = append(p.read, c)
		}
	}
	wanted := map[string]bool{}
	for _, key := range def.Columns {
		c, _ := set.Column(key)
		wanted[key] = true
		if c.In != "" {
			wanted[c.In] = true
		}
	}
	adds := map[int]bool{}
	for _, c := range set.Offers() {
		if !wanted[c.Key] {
			continue
		}
		p.shown = append(p.shown, c)
		if place, ok := p.place[c.Key]; ok && c.isNumber() {
			adds[place] = true
		} else if ok {
			p.keys = append(p.keys, place)
		}
		for _, key := range c.needs {
			adds[p.place[key]] = true
		}
	}
	for place := range p.read {
		if adds[place] {
			p.numbers = append(p.numbers, place)
		}
	}
	for _, f := range def.Filters {
		c, _ := set.Column(f.Column)
		pass, err := f.compile(c, p.place[f.Column])
		if err != nil {
			return nil, err
		}
		p.pass = append(p.pass, pass)
	}
	return p, nil
}

// group is a row of a report while it is put together.
type group struct {
	texts []cell // by place in the statement
	sums  []sum  // by place in the statement
	rows  int
}

func (p *plan) newGroup(row []cell) *group {
	return &group{texts: row, sums: make([]sum, len(p.read))}
}

func (p *plan) add(g *group, row []cell) {
	g.rows++
	for _, place := range p.numbers {
		g.sums[place].add(row[place])
	}
}

// value is what a column says of a group.
func (p *plan) value(g *group, c Column, days int) Cell {
	switch {
	case c.Key == rowsKey:
		return Cell{Number: whole(g.rows), Some: true}
	case c.from != nil:
		n, ok := c.from(func(key string) fx.Decimal { return g.sums[p.place[key]].total }, days)
		return Cell{Number: n, Some: ok}
	case !c.isNumber():
		return Cell{Text: g.texts[p.place[c.Key]].text}
	}
	s := g.sums[p.place[c.Key]]
	if c.Average && s.count > 1 {
		return Cell{Number: s.total.Div(whole(s.count)).Round(2), Some: true}
	}
	return Cell{Number: s.total, Some: s.count > 0}
}

// Read makes a report for somebody with these permissions in the company.
func (r *Reader) Read(ctx context.Context, companyID int64, granted []string, def Definition) (*Result, error) {
	return r.ReadOn(ctx, companyID, granted, def, shared.BusinessDate(r.now()))
}

// ReadOn makes one as on a day: "last month" is the month before that.
func (r *Reader) ReadOn(ctx context.Context, companyID int64, granted []string, def Definition, today time.Time) (*Result, error) {
	set, err := def.Check()
	if err != nil {
		return nil, err
	}
	if !set.OpenTo(granted) {
		return nil, ErrNotAllowed
	}
	plan, err := newPlan(set, def)
	if err != nil {
		return nil, err
	}
	leave, err := r.enter(ctx, r.reading)
	if err != nil {
		return nil, err
	}
	defer leave()
	ctx, stop := context.WithTimeout(ctx, r.patience)
	defer stop()
	out := &Result{Dataset: set, Definition: def, MadeAt: r.now()}
	if !set.whole(granted) {
		out.LeftOut = set.Part.Name
	}
	if err := r.read(ctx, companyID, plan, out, today); err != nil {
		return nil, r.tooSlow(err)
	}
	return out, nil
}

// File is a report as a file.
type File struct {
	Name        string
	Content     []byte
	Rows        int
	From, Until time.Time
	Definition  Definition
	Dataset     Dataset
	LeftOut     string
}

// File makes a report of today as a file. Name is what the report is called.
func (r *Reader) File(ctx context.Context, companyID int64, granted []string, def Definition, name string, format Format) (*File, error) {
	return r.FileOn(ctx, companyID, granted, def, shared.BusinessDate(r.now()), name, format)
}

// FileOn makes one as on a day. It has its place until the file is ready, since the rows and what becomes of them are in
// memory for so long.
func (r *Reader) FileOn(ctx context.Context, companyID int64, granted []string, def Definition, today time.Time, name string, format Format) (*File, error) {
	leave, err := r.enter(ctx, r.files)
	if err != nil {
		return nil, err
	}
	defer leave()
	result, err := r.ReadOn(ctx, companyID, granted, def, today)
	if err != nil {
		return nil, err
	}
	content, err := result.file(name, format)
	return &File{Name: result.FileName(name, format), Content: content, Rows: len(result.Rows), From: result.From, Until: result.Until, Definition: result.Definition, Dataset: result.Dataset, LeftOut: result.LeftOut}, err
}

// tooSlow says it in words when the time was up.
func (r *Reader) tooSlow(err error) error {
	var refused *pgconn.PgError
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &refused) && refused.Code == "57014") {
		seconds, otherwise, inEnglish := max(1, int(r.patience.Seconds())), "", ""
		if r.patience < Patience {
			otherwise, inEnglish = ", atau kirim laporannya dengan jadwal, yang boleh lebih lama", ", or send the report by a timetable, which may take longer"
		}
		return shared.NewValidationError("", fmt.Sprintf("Laporan ini memerlukan lebih dari %d detik; pilih periode yang lebih pendek%s / This report takes more than %d seconds; choose a shorter period%s", seconds, otherwise, seconds, inEnglish))
	}
	return err
}

func (r *Reader) read(ctx context.Context, companyID int64, p *plan, out *Result, today time.Time) error {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var base string
	var starts, few int
	if err := tx.QueryRow(ctx, `SELECT c.base_currency::text, c.fiscal_year_start_month, `+SmallestGroup+` FROM companies c WHERE c.id = $1`, companyID).Scan(&base, &starts, &few); err != nil {
		return err
	}
	if out.From, out.Until, err = out.Definition.Period.covered(p.set.Covers, today, time.Month(starts)); err != nil {
		return err
	}
	args := []any{pgx.QueryResultFormats{pgx.TextFormatCode}, companyID}
	switch p.set.Covers {
	case FromTo:
		args = append(args, out.From, out.Until)
	case AtTheEnd:
		args = append(args, out.Until)
	}
	if p.set.Part != nil {
		args = append(args, out.LeftOut == "")
	}
	if _, err := tx.Exec(ctx, `SELECT SET_CONFIG('statement_timeout', $1, TRUE)`, strconv.FormatInt(r.patience.Milliseconds(), 10)); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, p.set.SQL, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	made := &making{plan: p, alone: out.Definition.Alone, byKey: map[string]*group{}, totals: map[string]map[string]*group{}, all: p.newGroup(nil)}
	var people [][]cell
	for rows.Next() {
		if out.Read++; out.Read > MaxRead {
			return shared.NewValidationError("", fmt.Sprintf("Periode ini memiliki lebih dari %d baris data; pilih yang lebih pendek / This period has more than %d rows of data; choose a shorter one", MaxRead, MaxRead))
		}
		row, err := p.cells(rows.RawValues())
		if err != nil {
			return err
		}
		if p.set.People != "" {
			people = append(people, row)
		} else if err := made.take(row); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if p.set.People != "" {
		people, out.Hidden = withoutFew(people, p.place[p.set.People], few)
		for _, row := range people {
			if err := made.take(row); err != nil {
				return err
			}
		}
	}
	days := int(out.Until.Sub(out.From).Hours()/24) + 1
	made.finish(out, base, days)
	return nil
}

// cells reads a row. The bytes are those of the connection and are copied.
func (p *plan) cells(raw [][]byte) ([]cell, error) {
	if len(raw) != len(p.read) {
		return nil, fmt.Errorf("reporting: dataset %s has %d columns and its statement %d", p.set.Key, len(p.read), len(raw))
	}
	row := make([]cell, len(raw))
	for i, c := range p.read {
		switch {
		case raw[i] == nil:
		case c.isNumber():
			n, err := fx.ParseDecimal(string(raw[i]))
			if err != nil {
				return nil, fmt.Errorf("reporting: column %s of %s: %w", c.Key, p.set.Key, err)
			}
			row[i] = cell{number: n, some: true}
		default:
			row[i] = cell{text: string(raw[i])}
		}
	}
	return row, nil
}

// withoutFew puts groups with few people together, before anything else is done with them: no filter can then find out how
// many there are in one of them.
func withoutFew(rows [][]cell, place, few int) (_ [][]cell, hidden bool) {
	counts := make([]int64, len(rows))
	for i, row := range rows {
		counts[i], _ = strconv.ParseInt(plain(row[place].number, 0), 10, 64)
	}
	alone, together := FewTogether(counts, int64(few))
	var out [][]cell
	for i, row := range rows {
		if alone[i] {
			out = append(out, row)
		}
	}
	if len(out) == len(rows) {
		return rows, false
	}
	if together > 0 {
		small := make([]cell, len(rows[0]))
		small[0].text = FewPeople
		small[place] = cell{number: whole(int(together)), some: true}
		out = append(out, small)
	}
	return out, true
}

// making is a report while its rows come in.
type making struct {
	plan   *plan
	alone  bool
	groups []*group
	byKey  map[string]*group
	all    *group
	totals map[string]map[string]*group // by the column with the currency or unit, and what it says
}

func (m *making) take(row []cell) error {
	for _, pass := range m.plan.pass {
		if !pass(row) {
			return nil
		}
	}
	var g *group
	if !m.alone {
		var key strings.Builder
		for _, place := range m.plan.keys {
			key.WriteString(row[place].text)
			key.WriteByte(0)
		}
		if g = m.byKey[key.String()]; g == nil {
			g = m.plan.newGroup(row)
			m.byKey[key.String()] = g
			m.groups = append(m.groups, g)
		}
	} else {
		g = m.plan.newGroup(row)
		m.groups = append(m.groups, g)
	}
	if len(m.groups) > MaxRows {
		return shared.NewValidationError("", fmt.Sprintf("Laporan ini memiliki lebih dari %d baris; pilih periode yang lebih pendek, saring, atau tampilkan lebih sedikit kolom / This report has more than %d rows; choose a shorter period, filter it, or show fewer columns", MaxRows, MaxRows))
	}
	m.plan.add(g, row)
	m.plan.add(m.all, row)
	for _, c := range m.plan.shown {
		if c.In == "" {
			continue
		}
		in := m.totals[c.In]
		if in == nil {
			in = map[string]*group{}
			m.totals[c.In] = in
		}
		what := row[m.plan.place[c.In]].text
		if in[what] == nil {
			in[what] = m.plan.newGroup(row)
		}
		place := m.plan.place[c.Key]
		in[what].sums[place].add(row[place])
	}
	return nil
}

func (m *making) finish(out *Result, base string, days int) {
	p := m.plan
	for _, c := range p.shown {
		name := c.Name
		id, en := halves(name)
		if c.Kind == Money && c.In == "" {
			name = id + " (" + base + ") / " + en + " (" + base + ")"
		} else if c.Average && !m.alone {
			name = id + ", rata-rata / " + en + ", average"
		}
		out.Columns = append(out.Columns, Shown{Column: c, Name: name})
	}
	for _, g := range m.groups {
		row := make([]Cell, len(p.shown))
		for i, c := range p.shown {
			row[i] = p.value(g, c, days)
		}
		out.Rows = append(out.Rows, row)
	}
	out.sort()
	out.Totals = m.total(days)
}

// sort orders rows by the column that was chosen, amounts of one currency next to each other, and then as they are read.
func (r *Result) sort() {
	at := slices.IndexFunc(r.Columns, func(c Shown) bool { return c.Key == r.Definition.Sort })
	if at < 0 && r.Definition.Alone {
		return // as the statement has them
	}
	in := -1
	if at >= 0 {
		in = slices.IndexFunc(r.Columns, func(c Shown) bool { return c.Key == r.Columns[at].In })
	}
	slices.SortStableFunc(r.Rows, func(a, b []Cell) int {
		if at >= 0 {
			if in >= 0 && a[in].Text != b[in].Text {
				return cmp.Compare(a[in].Text, b[in].Text)
			}
			if order := compare(a[at], b[at]); order != 0 {
				if r.Definition.Down {
					return -order
				}
				return order
			}
			if r.Definition.Alone {
				return 0
			}
		}
		for i, c := range r.Columns {
			if order := cmp.Compare(a[i].Text, b[i].Text); order != 0 && !c.isNumber() {
				return order
			}
		}
		return 0
	})
}

func compare(a, b Cell) int {
	if a.Some && b.Some {
		return a.Number.Cmp(b.Number)
	}
	if a.Some != b.Some { // nothing comes before a number
		if a.Some {
			return 1
		}
		return -1
	}
	return cmp.Compare(strings.ToLower(a.Text), strings.ToLower(b.Text))
}

// total adds up all rows. Its lines have nothing to do with each other: one has the first currency and the first unit,
// the next one the second of each.
func (m *making) total(days int) [][]Cell {
	p := m.plan
	if len(m.groups) == 0 || !slices.ContainsFunc(p.shown, Column.isNumber) {
		return nil
	}
	in := map[string][]string{}
	lines := 1
	for key, sums := range m.totals {
		for what := range sums {
			in[key] = append(in[key], what)
		}
		slices.Sort(in[key])
		lines = max(lines, len(in[key]))
	}
	totals := make([][]Cell, lines)
	for line := range totals {
		totals[line] = make([]Cell, len(p.shown))
		for i, c := range p.shown {
			switch {
			case c.In != "" && line < len(in[c.In]):
				totals[line][i] = p.value(m.totals[c.In][in[c.In][line]], c, days)
			case c.In == "" && c.isNumber() && line == 0:
				totals[line][i] = p.value(m.all, c, days)
			case line < len(in[c.Key]):
				totals[line][i] = Cell{Text: in[c.Key][line]}
			}
		}
	}
	return totals
}
