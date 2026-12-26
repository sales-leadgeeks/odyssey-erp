package reporting

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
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
	Read        int  // rows of the dataset
	Hidden      bool // groups of few people were put together
	MadeAt      time.Time
}

// Reader makes reports.
type Reader struct {
	pool *pgxpool.Pool
	busy chan struct{} // one place for each report that is made at the same time
	now  func() time.Time
}

// NewReader returns a reader.
func NewReader(pool *pgxpool.Pool) *Reader {
	return &Reader{pool: pool, busy: make(chan struct{}, 4), now: time.Now}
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
	ctx, stop := context.WithTimeout(ctx, Patience)
	defer stop()
	select {
	case r.busy <- struct{}{}:
		defer func() { <-r.busy }()
	case <-ctx.Done():
		return nil, tooSlow(ctx.Err())
	}
	out := &Result{Dataset: set, Definition: def, MadeAt: r.now()}
	if err := r.read(ctx, companyID, plan, out, today); err != nil {
		return nil, tooSlow(err)
	}
	return out, nil
}

// tooSlow says it in words when the time was up.
func tooSlow(err error) error {
	var refused *pgconn.PgError
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &refused) && refused.Code == "57014") {
		return shared.NewValidationError("", fmt.Sprintf("Laporan ini memerlukan lebih dari %d detik; pilih periode yang lebih pendek / This report takes more than %d seconds; choose a shorter period", int(Patience.Seconds()), int(Patience.Seconds())))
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
	if err := tx.QueryRow(ctx, `SELECT c.base_currency::text, c.fiscal_year_start_month, COALESCE(s.smallest_group, 5) FROM companies c LEFT JOIN report_settings s ON s.company_id = c.id WHERE c.id = $1`, companyID).Scan(&base, &starts, &few); err != nil {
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
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '30s'`); err != nil {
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

// fewPeople is what a group is called that stands for several with few people.
const fewPeople = "Kelompok kecil digabung / Small groups together"

// withoutFew puts the groups together that have fewer than a number of people, before anything else is done with them: no
// filter can then find out how many there are in one of them. If they are still few together, the next smallest group
// goes with them, and if that is everybody there is nothing to show.
func withoutFew(rows [][]cell, place, few int) (_ [][]cell, hidden bool) {
	slices.SortStableFunc(rows, func(a, b []cell) int { return b[place].number.Cmp(a[place].number) })
	limit, together, kept := whole(few), fx.Decimal{}, len(rows)
	for kept > 0 && (rows[kept-1][place].number.Cmp(limit) < 0 || (kept < len(rows) && together.Cmp(limit) < 0)) {
		kept--
		together = together.Add(rows[kept][place].number)
	}
	if kept == len(rows) {
		return rows, false
	}
	small := make([]cell, len(rows[0]))
	small[0].text = fewPeople
	small[place] = cell{number: together, some: true}
	if together.Cmp(limit) < 0 {
		return nil, true
	}
	return append(rows[:kept:kept], small), true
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
