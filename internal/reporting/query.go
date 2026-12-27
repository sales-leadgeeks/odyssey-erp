package reporting

import (
	"net/url"
	"slices"
	"strings"
)

// A report that is being put together is all in the address of its page, so that it can be sent to somebody and nothing
// is kept until somebody saves it.

// FromQuery reads a definition from an address, or from a form.
func FromQuery(q url.Values) Definition {
	d := Definition{Dataset: q.Get("dataset"), Columns: slices.Compact(slices.Clone(q["c"])), Alone: q.Get("alone") != "", Sort: q.Get("sort"), Down: q.Get("down") != "",
		Period: Period{Word: q.Get("period")}}
	if d.Period.Word == Dates {
		d.Period.From, d.Period.Until = q.Get("from"), q.Get("until")
	}
	var columns []string
	for key := range q {
		if kind, column, ok := strings.Cut(key, "."); ok && slices.Contains([]string{"v", "a", "b"}, kind) && strings.TrimSpace(q.Get(key)) != "" {
			columns = append(columns, column)
		}
	}
	slices.Sort(columns)
	for _, column := range slices.Compact(columns) {
		f := Filter{Column: column, Value: strings.TrimSpace(q.Get("v." + column)), From: strings.TrimSpace(q.Get("a." + column)), Until: strings.TrimSpace(q.Get("b." + column))}
		if f.Value != "" {
			f.How = q.Get("h." + column)
		}
		d.Filters = append(d.Filters, f)
	}
	return d
}

// Query writes a definition into an address.
func (d Definition) Query() url.Values {
	q := url.Values{"dataset": {d.Dataset}, "c": d.Columns, "period": {d.Period.Word}}
	set := func(key, value string) {
		if value != "" {
			q.Set(key, value)
		}
	}
	if d.Alone {
		q.Set("alone", "1")
	}
	set("sort", d.Sort)
	if d.Down {
		q.Set("down", "1")
	}
	set("from", d.Period.From)
	set("until", d.Period.Until)
	for _, f := range d.Filters {
		set("h."+f.Column, f.How)
		set("v."+f.Column, f.Value)
		set("a."+f.Column, f.From)
		set("b."+f.Column, f.Until)
	}
	return q
}

// NewDefinition is what a new report of a dataset shows.
func (d Dataset) NewDefinition() Definition {
	return Definition{Dataset: d.Key, Columns: d.Start, Alone: d.Alone, Period: Period{Word: d.Over}}
}
