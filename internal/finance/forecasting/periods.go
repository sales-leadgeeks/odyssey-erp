package forecasting

import (
	"fmt"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// Period is a day or a week of a forecast. What goes out is below zero. In and Out are committed, and MaybeIn and
// MaybeOut only probable.
type Period struct {
	From, To                       time.Time // the first and the last day
	Opening, In, MaybeIn           fx.Decimal
	Out, MaybeOut, Closing, Lowest fx.Decimal
	LowestOn                       time.Time // the day at whose end the least is there
}

// Short says that there is less than nothing at the end of a day.
func (p Period) Short() bool { return p.Lowest.Cmp(fx.Decimal{}) < 0 }

// value is what one unit of a currency is worth in that of the company.
func (s FXSnapshot) value(currency string) (fx.Decimal, error) {
	rate, known := s.Rates[currency]
	if !known {
		return fx.Decimal{}, fmt.Errorf("forecasting: the run has no rate of %s", currency)
	}
	return fx.ParseDecimal(rate.Rate)
}

// Days are the days of a run in one currency, or all currencies together in that of the company at the rates of the
// run. Without what is only probable, every balance is another one.
func Days(buckets []ForecastDailyBucket, rates FXSnapshot, currency string, probable bool) ([]Period, error) {
	var days []Period
	places := map[string]int{}
	begun := map[string]bool{}
	for _, b := range buckets {
		if currency != "" && b.Currency != currency {
			continue
		}
		worth := func(amount fx.Decimal) fx.Decimal { return amount }
		if currency == "" && b.Currency != rates.BaseCurrency {
			rate, err := rates.value(b.Currency)
			if err != nil {
				return nil, err
			}
			worth = func(amount fx.Decimal) fx.Decimal { return amount.Mul(rate).Round(2) }
		}
		day := b.BucketDate.Format(time.DateOnly)
		place, known := places[day]
		if !known {
			place = len(days)
			places[day] = place
			days = append(days, Period{From: b.BucketDate, To: b.BucketDate, LowestOn: b.BucketDate})
		}
		d := &days[place]
		if !begun[b.Currency] { // the buckets of a currency are in order
			begun[b.Currency] = true
			d.Opening = d.Opening.Add(worth(b.OpeningBalance))
		}
		d.In = d.In.Add(worth(b.TotalInflow.Sub(b.ProbableInflow)))
		d.Out = d.Out.Add(worth(b.TotalOutflow.Sub(b.ProbableOutflow)))
		if probable {
			d.MaybeIn = d.MaybeIn.Add(worth(b.ProbableInflow))
			d.MaybeOut = d.MaybeOut.Add(worth(b.ProbableOutflow))
		}
	}
	for i := range days {
		d := &days[i]
		if i > 0 {
			d.Opening = days[i-1].Closing
		}
		d.Closing = d.Opening.Add(d.In).Add(d.MaybeIn).Add(d.Out).Add(d.MaybeOut)
		d.Lowest = d.Closing
	}
	return days, nil
}

// Weeks puts the days of a week together, which begins on Monday; the first and the last may be short.
func Weeks(days []Period) []Period {
	var weeks []Period
	for i := 0; i < len(days); {
		n := i + 1
		for n < len(days) && days[n].From.Weekday() != time.Monday {
			n++
		}
		weeks = append(weeks, together(days[i:n]))
		i = n
	}
	return weeks
}

// together puts days together that follow each other.
func together(days []Period) Period {
	if len(days) == 0 {
		return Period{}
	}
	all := days[0]
	for _, d := range days[1:] {
		all.To, all.Closing = d.To, d.Closing
		all.In, all.MaybeIn, all.Out, all.MaybeOut = all.In.Add(d.In), all.MaybeIn.Add(d.MaybeIn), all.Out.Add(d.Out), all.MaybeOut.Add(d.MaybeOut)
		if d.Lowest.Cmp(all.Lowest) < 0 {
			all.Lowest, all.LowestOn = d.Lowest, d.LowestOn
		}
	}
	return all
}

// plain writes an amount with two decimals.
func plain(amount fx.Decimal) string {
	text := amount.Round(2).String() // with ten
	return text[:len(text)-8]
}
