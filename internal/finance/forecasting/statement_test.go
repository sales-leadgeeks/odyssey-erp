package forecasting

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRowsArePaymentsOnce pairs rows of statements with payments: what people have said comes first, and then only what
// can be told. Days count from the first of the month; rows and payments have their place as a name.
func TestRowsArePaymentsOnce(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 3, 1+n, 0, 0, 0, 0, time.UTC) }
	row := func(n int, cents int64) *bankRow {
		return &bankRow{Account: 1, Currency: "IDR", Cents: cents, Day: day(n), State: "WAITING"}
	}
	elsewhere := func(r *bankRow) *bankRow { r.State, r.Elsewhere = "STATED", true; return r }
	recorded := func(r *bankRow) *bankRow { r.State = "RECORDED"; return r }
	on := func(account int64, r *bankRow) *bankRow { r.Account = account; return r }
	pay := func(n int, cents int64) *payment {
		return &payment{Currency: "IDR", Cents: cents, Day: day(n), Account: 1}
	}
	anywhere := func(p *payment) *payment { p.Account = 0; return p }
	is := func(payment, row string) link { return link{Payment: payment, Row: row, Is: true, Was: "WAITING"} }
	was := func(state string, l link) link { l.Was = state; return l }
	stated := func(r *bankRow) *bankRow { r.State = "STATED"; return r }
	in := func(currency string, r *bankRow) *bankRow { r.Currency = currency; return r }
	not := func(payment, row string) link { return link{Payment: payment, Row: row} }
	ended := func(l link) link { l.Ended = "GONE"; return l }
	for _, c := range []struct {
		name     string
		rows     []*bankRow
		payments []*payment
		parts    parts
		said     []link
		want     string // for each payment, what is missing and the rows
	}{
		{"five days before, and 31 after", []*bankRow{row(0, -1), row(36, -1)}, []*payment{pay(5, -1), pay(5, -1)}, nil, nil, "0:0 0:1"},
		{"six days before, and 32 after", []*bankRow{row(0, -1), row(38, -1)}, []*payment{pay(6, -1), pay(6, -1)}, nil, nil, "-1 -1"},
		{"the nearest day", []*bankRow{row(1, -1), row(12, -1)}, []*payment{pay(1, -1), pay(11, -1)}, nil, nil, "0:0 0:1"},
		{"of two, the one after it", []*bankRow{row(3, -1), row(7, -1)}, []*payment{pay(5, -1)}, nil, nil, "0:1"},
		{"a row goes to the payment that is nearest", []*bankRow{row(10, -1)}, []*payment{pay(1, -1), pay(9, -1)}, nil, nil, "-1 0:0"},
		{"an entry that was recorded before has its own row", []*bankRow{recorded(row(2, -1)), row(3, -1)}, []*payment{pay(3, -1)}, nil, nil, "-1"},
		{"another currency", []*bankRow{{Account: 1, Currency: "USD", Cents: -1, Day: day(1), State: "WAITING"}}, []*payment{pay(1, -1)}, nil, nil, "-1"},
		{"money in is no payment", []*bankRow{row(1, 1)}, []*payment{pay(1, -1)}, nil, nil, "-1"},
		{"another account", []*bankRow{on(2, row(1, -1)), on(2, row(1, -2))}, []*payment{pay(1, -1), anywhere(pay(1, -2))}, nil, nil, "-1 0:1"},
		{"booked as something else", []*bankRow{elsewhere(row(1, -1))}, []*payment{pay(1, -1)}, nil, nil, "-1"},
		{"every transfer", []*bankRow{row(1, -3), row(6, -4), row(2, -3)}, []*payment{pay(1, -7), pay(2, -7)}, parts{"0": {1: {3, 4}}, "1": {1: {3, 4}}}, nil, "0:0,1 -7"},
		{"every transfer, but one too late", []*bankRow{row(1, -3), row(7, -4)}, []*payment{pay(1, -7)}, parts{"0": {1: {3, 4}}}, nil, "-7"},
		{"every transfer, but one booked as something else", []*bankRow{row(1, -3), elsewhere(row(1, -4))}, []*payment{pay(1, -7)}, parts{"0": {1: {3, 4}}}, nil, "-7"},
		{"most transfers", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -12)}, parts{"0": {1: {3, 4, 5}}}, nil, "-12"},
		{"the second way", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -7)}, parts{"0": {1: {7}, 2: {3, 4}}}, nil, "0:0,1"},
		{"parts that are not all of it", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -9)}, parts{"0": {1: {3, 4}}}, nil, "-9"},
		{"all of a day", []*bankRow{row(1, -3), row(1, -4)}, []*payment{pay(1, -7)}, nil, nil, "-7"},

		{"linked before it is matched", []*bankRow{row(1, -5)}, []*payment{pay(1, -5), pay(3, -5)}, nil, []link{is("1", "0")}, "-5 0:0"},
		{"linked to what the program does not take", []*bankRow{on(2, elsewhere(row(30, -5)))}, []*payment{pay(1, -5)}, nil, []link{was("ELSEWHERE", is("0", "0"))}, "0:0"},
		{"linked before it is an entry", []*bankRow{recorded(row(1, -5)), row(1, -5)}, []*payment{pay(1, -5)}, nil, []link{is("0", "1")}, "0:1"},
		{"a part of it", []*bankRow{row(1, -3), row(1, -9)}, []*payment{pay(1, -9)}, nil, []link{is("0", "0")}, "-6:0"},
		{"one row for two payments, with a fee", []*bankRow{row(1, -10)}, []*payment{pay(1, -5), pay(1, -4)}, nil, []link{is("0", "0"), is("1", "0")}, "0:0 0:0"},
		{"a row is never more than its amount", []*bankRow{row(1, -7)}, []*payment{pay(1, -5), pay(1, -5)}, nil, []link{is("0", "0"), is("1", "0")}, "0:0 -3:0"},
		{"not this one", []*bankRow{row(1, -5), row(9, -5)}, []*payment{pay(1, -5)}, nil, []link{not("0", "0")}, "0:1"},
		{"not this one, also as a transfer", []*bankRow{row(1, -3), row(1, -4)}, []*payment{pay(1, -7)}, parts{"0": {1: {3, 4}}}, []link{not("0", "1")}, "-7"},
		{"booked as what it is", []*bankRow{stated(row(30, -5))}, []*payment{pay(1, -5)}, nil, []link{is("0", "0")}, "0:0"},
		{"linked to an entry of a person", []*bankRow{recorded(row(1, -5)), row(2, -5)}, []*payment{pay(1, -5)}, nil, []link{was("RECORDED", is("0", "0"))}, "0:0"},
		{"in another currency", []*bankRow{in("USD", row(1, -3))}, []*payment{pay(1, -900), pay(1, -700)}, nil, []link{is("0", "0"), is("1", "0")}, "0:0 0:0"},
		{"not this one, whatever becomes of it", []*bankRow{row(1, -5)}, []*payment{pay(1, -5)}, nil, []link{was("STATED", not("0", "0"))}, "-5"},
		{"booked as something else after it was linked", []*bankRow{elsewhere(row(1, -5))}, []*payment{pay(1, -5)}, nil, []link{is("0", "0")}, "-5"},
		{"reconciled, then booked as something else", []*bankRow{elsewhere(row(1, -5))}, []*payment{pay(1, -5)}, nil, []link{was("STATED", is("0", "0"))}, "-5"},
		{"waiting again", []*bankRow{row(30, -3)}, []*payment{pay(1, -5)}, nil, []link{was("STATED", is("0", "0"))}, "-5"},
		{"a link that has ended", []*bankRow{row(1, -3)}, []*payment{pay(1, -5)}, nil, []link{ended(is("0", "0"))}, "-5"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for i, r := range c.rows {
				r.ID = fmt.Sprint(i)
			}
			for i, p := range c.payments {
				p.Key = fmt.Sprint(i)
			}
			s, err := newStatement(c.rows, c.payments, c.said, func() (parts, error) { return c.parts, nil })
			require.NoError(t, err)
			var got []string
			for _, p := range c.payments {
				var ids []string
				for _, r := range p.rows {
					ids = append(ids, r.ID)
				}
				got = append(got, strings.TrimSuffix(fmt.Sprint(p.missing, ":", strings.Join(ids, ",")), ":"))
			}
			require.Equal(t, c.want, strings.Join(got, " "))
			held := 0
			for _, p := range c.payments {
				if p.linked {
					held += len(p.rows)
				}
			}
			links := len(slices.DeleteFunc(slices.Clone(c.said), func(l link) bool { return !l.Is }))
			require.Equal(t, links, held+len(s.ended), "a link holds, or the page says that it does not")
		})
	}
}

// TestRowsThatCanBeChosen: the nearest ones of the same amount, then others in that currency, then those in another one.
// What no payment explains of a row counts as a row that nobody has booked.
func TestRowsThatCanBeChosen(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 3, 1+n, 0, 0, 0, 0, time.UTC) }
	row := func(id string, n int, cents int64) *bankRow {
		return &bankRow{ID: id, Account: 1, Currency: "IDR", Cents: cents, Day: day(n), State: "WAITING"}
	}
	of := func(r *bankRow, currency, state string, byHand bool) *bankRow {
		r.Currency, r.State, r.ByHand = currency, state, byHand
		return r
	}
	rows := []*bankRow{row("early", 8, -5), row("first", 9, -5), row("fee", 40, -1), row("dollars", 41, -2), row("near", 42, -5), row("document", 40, -5), row("hand", 44, -5), row("whole", 40, -7), row("part", 45, -9), row("in", 40, 5), row("last", 71, -5), row("late", 72, -5)}
	of(rows[3], "USD", "STATED", false)
	of(rows[5], "IDR", "RECORDED", false)
	of(rows[6], "IDR", "RECORDED", true)
	paid := []*payment{{Key: "a", Account: 1, Currency: "IDR", Cents: -100, Day: day(40)}, {Key: "b", Account: 1, Currency: "IDR", Cents: -7, Day: day(40)}, {Key: "c", Account: 1, Currency: "IDR", Cents: -4, Day: day(40)}, {Key: "d", Account: 2, Currency: "IDR", Cents: -5, Day: day(40)}}
	said := []link{{Payment: "b", Row: "whole", Is: true, Was: "WAITING"}, {Payment: "c", Row: "part", Is: true, Was: "WAITING"}}
	s, err := newStatement(rows, paid, said, func() (parts, error) { return nil, nil })
	require.NoError(t, err)
	var got []string
	for _, r := range s.candidates(paid[3]) {
		got = append(got, r.ID)
	}
	require.Equal(t, "near hand first last fee part dollars", strings.Join(got, " "))
	left := map[string]int64{}
	for _, r := range s.unbooked() {
		left[r.ID] = r.rest()
	}
	require.EqualValues(t, []int64{0, -5, -1}, []int64{left["whole"], left["part"], left["fee"]})
}

// TestALinkEndsWithItsPayment: a payment that was undone is not there any more.
func TestALinkEndsWithItsPayment(t *testing.T) {
	s, err := newStatement(nil, nil, []link{{Payment: "payroll:1", Row: "0", Is: true}, {Payment: "payroll:1", Row: "1"}}, nil)
	require.NoError(t, err)
	require.Len(t, s.ended, 1)
	require.Equal(t, "UNDONE", s.ended[0].Ended)
}

// TestAmountsInHundredths: what has more digits is compared with nothing.
func TestAmountsInHundredths(t *testing.T) {
	for text, want := range map[string]int64{"0.5000": 50, "-0.05": -5, "-1234.5": -123450, "999999999999999.99": 99999999999999999} {
		cents, exact := centsOf(text)
		require.True(t, exact, text)
		require.Equal(t, want, cents, text)
	}
	_, exact := centsOf("1.005")
	require.False(t, exact)
	require.Equal(t, []string{"-0.05", "0.00", "12.30"}, []string{amountOf(-5), amountOf(0), amountOf(1230)})
}
