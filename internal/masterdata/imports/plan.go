// Package imports takes master data from files that people filled in with a spreadsheet. Somebody sends a file, looks at
// what it would change, and takes it over, all of it or nothing. The rules for each record are those of its form.
package imports

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Who asks, and in which company.
type Who struct {
	UserID, CompanyID int64
	Shared            bool // may change what every company uses
	Granted           []string
	Hides             func(path string) bool // what the company has switched off; nil for nothing
}

func (w Who) may(permission string) bool { return slices.Contains(w.Granted, permission) }

// Kind is something that can be taken from a file.
type Kind struct {
	Key, Name string   // Name is "Indonesian / English"
	Note      string   // the same, on the page
	Rights    []string // those of its forms, all of them
	Route     string   // its list; a release that does not serve it has no such kind
	Most      int      // rows of a file
	columns   func(who Who) []importfile.Column
	initial   map[string]string // what a new record has where the file says nothing
	everyone  bool              // every company uses all of them
	adds      string            // a column whose value is added to those that the record has
	find      func(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error)
	check     func(p *Plan, k *known)
	save      func(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error
}

// Columns are those that somebody can fill in.
func (k Kind) Columns(who Who) []importfile.Column { return k.columns(who) }

// OpenTo says whether somebody may change these records.
func (k Kind) OpenTo(who Who) bool {
	if _, page, _ := strings.Cut(k.Route, " "); who.Hides != nil && who.Hides(page) {
		return false
	}
	return !slices.ContainsFunc(k.Rights, func(right string) bool { return !who.may(right) })
}

// record is what there is under a code. Its values are in the order of the columns.
type record struct {
	id     int64
	shared bool // every company uses it
	values []string
}

// known is what the database has about the codes of a file.
type known struct {
	records  map[string]record
	choices  map[string]map[string]bool // by column, the codes that it can name
	barcodes map[string]string          // the product of each, empty for a place in the warehouse
	accounts map[string]accountUse
}

type accountUse struct{ posted, mapped bool }

// State is what becomes of a row.
type State string

// States of a row.
const (
	New     State = "new"
	Changed State = "changed"
	Same    State = "same"
	Wrong   State = "wrong"
)

// Change is a value that is written, with the one before for a record that there is.
type Change struct {
	Column   importfile.Column
	From, To string
}

// Entry is a row of a file with what becomes of it.
type Entry struct {
	Line       int
	State      State
	Code, Name string
	Shared     bool // every company uses the record
	Changes    []Change
	Problems   []string
	Warnings   []string // that somebody should look at, though the row can be taken

	id     int64
	values []string // of the record afterwards
	given  []string // of the file
}

func (e *Entry) refuse(indonesian, english string) {
	e.State, e.Problems = Wrong, append(e.Problems, indonesian+" / "+english)
}

// refuseFor says what the rules of the forms have against a record.
func (e *Entry) refuseFor(err error) {
	if err == nil {
		return
	}
	message := shared.UserMessage(err)
	if message == shared.UserMessage(errPlain) {
		message = err.Error() // one of the rules themselves, which has no other words
	}
	e.State, e.Problems = Wrong, append(e.Problems, message)
}

var errPlain = fmt.Errorf("an error without words for people")

// Plan is what a file would do now.
type Plan struct {
	Kind    Kind
	Table   importfile.Table
	Entries []*Entry
	Count   map[State]int
	Digest  string // of all of it: the same file does something else after somebody has changed a record
}

func (p *Plan) place(key string) int { return p.Table.Place(key) }

// get is a value of the record afterwards.
func (p *Plan) get(e *Entry, key string) string {
	if place := p.place(key); place >= 0 {
		return e.values[place]
	}
	return ""
}

// column lists one value of several records.
func (p *Plan) column(entries []*Entry, key string) []string {
	place := p.place(key)
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.values[place]
	}
	return out
}

func (p *Plan) yes(entries []*Entry, key string) []bool {
	out := make([]bool, len(entries))
	for i, value := range p.column(entries, key) {
		out[i] = value == importfile.Yes
	}
	return out
}

func (p *Plan) in(states ...State) (out []*Entry) {
	for _, e := range p.Entries {
		if slices.Contains(states, e.State) {
			out = append(out, e)
		}
	}
	return out
}

func ids(entries []*Entry) []int64 {
	out := make([]int64, len(entries))
	for i, e := range entries {
		out[i] = e.id
	}
	return out
}

// codes lists what a column of a file says, each once.
func codes(t importfile.Table, key string) []string {
	place, seen, out := t.Place(key), map[string]bool{}, []string{}
	if place < 0 {
		return out
	}
	for _, row := range t.Rows {
		if value := row.Values[place]; value != "" && !seen[value] {
			seen[value], out = true, append(out, value)
		}
	}
	return out
}

const between = " · " // of several values in one, as barcodes

// newPlan compares a file with what there is. With lock nobody changes the records until the transaction is over.
func newPlan(ctx context.Context, q *sqlc.Queries, kind Kind, who Who, table importfile.Table, lock bool) (*Plan, error) {
	k, err := kind.find(ctx, q, who, table, lock)
	if err != nil {
		return nil, err
	}
	p := &Plan{Kind: kind, Table: table, Count: map[State]int{}}
	first := map[string]int{}
	for _, row := range table.Rows {
		e := &Entry{Line: row.Line, State: New, Code: row.Values[0], Name: row.Values[1], given: row.Values, values: make([]string, len(table.Columns)), Problems: slices.Clone(row.Problems)}
		p.Entries = append(p.Entries, e)
		if len(e.Problems) > 0 {
			e.State = Wrong
			continue
		}
		if e.Code == "" {
			e.refuse(table.Columns[0].Indonesian+" wajib diisi", table.Columns[0].English+" is needed")
			continue
		}
		if line, twice := first[e.Code]; twice {
			e.refuse(fmt.Sprintf("%s ini sudah ada di baris %d", table.Columns[0].Indonesian, line), fmt.Sprintf("Row %d has this one already", line))
			continue
		}
		first[e.Code] = row.Line
		p.compare(e, k, who)
	}
	if kind.check != nil {
		kind.check(p, k)
	}
	if err := p.warnOfSpellings(ctx, q, who); err != nil {
		return nil, err
	}
	sum := sha256.New()
	for _, e := range p.Entries {
		p.Count[e.State]++
		_, _ = fmt.Fprintf(sum, "%d %s %d %t %q %q %q\n", e.Line, e.State, e.id, e.Shared, e.values, e.Problems, e.Warnings)
		for _, c := range e.Changes {
			_, _ = fmt.Fprintf(sum, "%q %q %q\n", c.Column.Key, c.From, c.To)
		}
	}
	p.Digest = hex.EncodeToString(sum.Sum(nil))
	return p, nil
}

// spelled is a code without what people overlook: capitals and blanks.
func spelled(code string) string {
	return strings.ToLower(strings.Join(strings.Fields(code), ""))
}

// warnOfSpellings tells of new codes that are there already but for capitals and blanks, in the records or in the file.
func (p *Plan) warnOfSpellings(ctx context.Context, q *sqlc.Queries, who Who) error {
	added := p.in(New)
	if len(added) == 0 {
		return nil
	}
	keys := make([]string, len(added))
	for i, e := range added {
		keys[i] = spelled(e.Code)
	}
	rows, err := q.OtherSpellings(ctx, sqlc.OtherSpellingsParams{Kind: p.Kind.Key, CompanyID: who.CompanyID, Spelled: keys})
	if err != nil {
		return err
	}
	others := map[string]string{}
	for _, r := range rows {
		others[r.Spelled] = r.Code
	}
	first := map[string]*Entry{}
	for i, e := range added {
		if other := others[keys[i]]; other != "" {
			e.Warnings = append(e.Warnings, fmt.Sprintf("Sudah ada %q, yang hanya berbeda huruf besar atau spasi. Pakai kode itu bila sama / There is %q already, which differs only in capitals or blanks. Use that code if it is the same", other, other))
		} else if before := first[keys[i]]; before != nil {
			e.Warnings = append(e.Warnings, fmt.Sprintf("Baris %d punya %q, yang hanya berbeda huruf besar atau spasi / Row %d has %q, which differs only in capitals or blanks", before.Line, before.Code, before.Line, before.Code))
		} else {
			first[keys[i]] = e
		}
	}
	return nil
}

// compare fills in what a row makes of its record. A cell that is empty leaves what there is.
func (p *Plan) compare(e *Entry, k *known, who Who) {
	old, there := k.records[e.Code]
	if there {
		e.State, e.id, e.Shared = Same, old.id, old.shared
		if e.Name == "" {
			e.Name = old.values[1]
		}
	}
	for i, column := range p.Table.Columns {
		before, value := p.Kind.initial[column.Key], e.given[i]
		if there {
			before = old.values[i]
		}
		if column.Key == p.Kind.adds && value != "" && before != "" {
			if slices.Contains(strings.Split(before, between), value) {
				value = before
			} else {
				value = before + between + value
			}
		}
		e.values[i] = before
		if value != "" {
			e.values[i] = value
		}
		switch {
		case value != "" && k.choices[column.Key] != nil && !k.choices[column.Key][value]:
			e.refuse(fmt.Sprintf("%s: %q tidak ada", column.Indonesian, value), fmt.Sprintf("%s: there is no %q", column.English, value))
		case there && e.values[i] != before:
			e.Changes = append(e.Changes, Change{column, before, value})
			if e.State == Same {
				e.State = Changed
			}
		case !there && e.values[i] == "" && column.Needed:
			e.refuse(column.Indonesian+" wajib diisi untuk data baru", column.English+" is needed for a new record")
		case !there && value != "" && i > 1:
			e.Changes = append(e.Changes, Change{Column: column, To: value})
		}
	}
	if (e.State == Changed && old.shared || e.State == New && p.Kind.everyone) && !who.Shared {
		e.refuse("Dipakai semua perusahaan; hanya administrator organisasi yang dapat mengubah atau menambahnya", "Every company uses it; only an organization administrator can change or add it")
	}
}
