package forecasting

import (
	"encoding/csv"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/xuri/excelize/v2"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	periodHeads = []string{"From", "To", "Currency", "Opening", "In (committed)", "In (probable)", "Out (committed)", "Out (probable)", "Closing", "Lowest", "Lowest on"}
	lineHeads   = []string{"Expected on", "Was due on", "Kind", "Document", "Certainty", "Currency", "Amount", "Note"}
)

func (d Period) amounts() []fx.Decimal {
	return []fx.Decimal{d.Opening, d.In, d.MaybeIn, d.Out, d.MaybeOut, d.Closing, d.Lowest}
}

// exported is the forecast that somebody looks at, or an answer to them.
func (p *Pages) exported(w http.ResponseWriter, r *http.Request) (f forecast, l look, days []Period, ok bool) {
	l = lookOf(r)
	f, err := p.read(r, l.Scenario)
	if err == nil && f.Run == nil {
		err = ErrNotFound
	}
	if err == nil {
		days, err = Days(f.buckets, f.Rates, l.Currency, !l.Committed)
	}
	if err == nil && len(days) == 0 {
		err = ErrNotFound
	}
	if err != nil {
		p.failed(w, r, err)
		return f, l, nil, false
	}
	return f, l, days, true
}

func (f forecast) fileName(ending string) string {
	return fmt.Sprintf(`attachment; filename="cash-forecast-%s.%s"`, f.Run.AsOf.Format(time.DateOnly), ending)
}

// exportCSV writes the table that somebody looks at, or with what=lines every line behind it.
func (p *Pages) exportCSV(w http.ResponseWriter, r *http.Request) {
	f, l, days, ok := p.exported(w, r)
	if !ok {
		return
	}
	var lines []shownLine
	whole := r.URL.Query().Get("what") == "lines"
	if whole {
		var err error
		if lines, err = p.lines(r, f, l, days[0].From, days[len(days)-1].To); err != nil {
			p.failed(w, r, err)
			return
		}
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", f.fileName("csv"))
	out := csv.NewWriter(w)
	var failed error
	write := func(cells ...string) {
		if failed == nil {
			failed = shared.WriteCSVRow(out, cells...)
		}
	}
	if whole {
		write(lineHeads...)
		for _, line := range lines {
			write(line.cells()...)
		}
	} else {
		if !l.ByDay {
			days = Weeks(days)
		}
		write(periodHeads...)
		for _, d := range days {
			cells := []string{d.From.Format(time.DateOnly), d.To.Format(time.DateOnly), f.unit(l)}
			for _, amount := range d.amounts() {
				cells = append(cells, plain(amount))
			}
			write(append(cells, d.LowestOn.Format(time.DateOnly))...)
		}
	}
	out.Flush()
	if failed == nil {
		failed = out.Error()
	}
	if failed != nil {
		p.logger.ErrorContext(r.Context(), "export forecast", slog.Any("error", failed))
	}
}

func (line shownLine) cells() []string {
	due := ""
	if line.DueOn != nil {
		due = line.DueOn.Format(time.DateOnly)
	}
	amount, _ := fx.ParseDecimal(line.Amount)
	return []string{line.ExpectedDate.Format(time.DateOnly), due, line.Name, line.Label, line.Certainty, line.Currency, plain(amount), line.Note}
}

// exportXLSX writes weeks, days and lines on a sheet each. Cells are text or numbers, never formulas.
func (p *Pages) exportXLSX(w http.ResponseWriter, r *http.Request) {
	f, l, days, ok := p.exported(w, r)
	if !ok {
		return
	}
	lines, err := p.lines(r, f, l, days[0].From, days[len(days)-1].To)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	book := excelize.NewFile()
	defer func() { _ = book.Close() }()
	bold, err := book.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	if err != nil {
		p.failed(w, r, err)
		return
	}
	sheet := func(name string, heads []string, rows int, row func(i int) []any) error {
		if _, err := book.NewSheet(name); err != nil {
			return err
		}
		out, err := book.NewStreamWriter(name)
		if err != nil {
			return err
		}
		if err := out.SetColWidth(1, len(heads), 18); err != nil {
			return err
		}
		cells := make([]any, len(heads))
		for i, head := range heads {
			cells[i] = excelize.Cell{StyleID: bold, Value: head}
		}
		if err := out.SetRow("A1", cells); err != nil {
			return err
		}
		for i := range rows {
			if err := out.SetRow(fmt.Sprintf("A%d", i+2), row(i)); err != nil {
				return err
			}
		}
		return out.Flush()
	}
	periods := func(list []Period) func(int) []any {
		return func(i int) []any {
			cells := []any{list[i].From.Format(time.DateOnly), list[i].To.Format(time.DateOnly), f.unit(l)}
			for _, amount := range list[i].amounts() {
				cells = append(cells, amount.Round(2).Float64())
			}
			return append(cells, list[i].LowestOn.Format(time.DateOnly))
		}
	}
	weeks := Weeks(days)
	for _, write := range []func() error{
		func() error { return sheet("Weeks", periodHeads, len(weeks), periods(weeks)) },
		func() error { return sheet("Days", periodHeads, len(days), periods(days)) },
		func() error {
			return sheet("Lines", lineHeads, len(lines), func(i int) []any {
				var cells []any
				for n, text := range lines[i].cells() {
					if n == 6 {
						amount, _ := fx.ParseDecimal(text)
						cells = append(cells, amount.Float64())
						continue
					}
					cells = append(cells, text)
				}
				return cells
			})
		},
		func() error { return book.DeleteSheet("Sheet1") },
	} {
		if err := write(); err != nil {
			p.failed(w, r, err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	w.Header().Set("Content-Disposition", f.fileName("xlsx"))
	if err := book.Write(w); err != nil {
		p.logger.ErrorContext(r.Context(), "export forecast", slog.Any("error", err))
	}
}
