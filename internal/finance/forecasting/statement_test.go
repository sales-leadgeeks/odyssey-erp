package forecasting

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRowsArePaymentsOnce pairs rows of statements with payments. Days count from the first of the month.
func TestRowsArePaymentsOnce(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 3, 1+n, 0, 0, 0, 0, time.UTC) }
	row := func(n int, cents int64) *bankRow {
		return &bankRow{Account: 1, Currency: "IDR", Cents: cents, Day: day(n), State: "WAITING"}
	}
	elsewhere := func(r *bankRow) *bankRow { r.State, r.Elsewhere = "STATED", true; return r }
	on := func(account int64, r *bankRow) *bankRow { r.Account = account; return r }
	pay := func(n int, cents int64) *payment {
		return &payment{Currency: "IDR", Cents: cents, Missing: cents, Day: day(n), Account: 1}
	}
	yes, no := true, false
	for _, c := range []struct {
		name     string
		rows     []*bankRow
		payments []*payment
		parts    parts // by the place of the payment
		want     string
	}{
		{"five days before, and 31 after", []*bankRow{row(0, -1), row(36, -1)}, []*payment{pay(5, -1), pay(5, -1)}, nil, "SEEN SEEN"},
		{"six days before, and 32 after", []*bankRow{row(0, -1), row(38, -1)}, []*payment{pay(6, -1), pay(6, -1)}, nil, "UNSEEN UNSEEN"},
		{"a row that only the first can have", []*bankRow{row(3, -1), row(20, -1)}, []*payment{pay(4, -1), pay(19, -1)}, nil, "SEEN SEEN"},
		{"an entry that was recorded before has its own row", []*bankRow{{Account: 1, Currency: "IDR", Cents: -1, Day: day(2), State: "RECORDED"}, row(3, -1)}, []*payment{pay(3, -1)}, nil, "UNSEEN"},
		{"another currency", []*bankRow{{Account: 1, Currency: "USD", Cents: -1, Day: day(1), State: "WAITING"}}, []*payment{pay(1, -1)}, nil, "UNSEEN"},
		{"money in is no payment", []*bankRow{row(1, 1)}, []*payment{pay(1, -1)}, nil, "UNSEEN"},
		{"another account", []*bankRow{on(2, row(1, -1))}, []*payment{pay(1, -1)}, nil, "ASSUMED"},
		{"the better row first", []*bankRow{elsewhere(row(1, -1)), row(2, -1)}, []*payment{pay(1, -1)}, nil, "SEEN"},
		{"the same transfers for two payments", []*bankRow{row(1, -3), row(1, -4), row(2, -3)}, []*payment{pay(1, -7), pay(2, -7)}, parts{"0": {1: {3, 4}}, "1": {1: {3, 4}}}, "SEEN UNSEEN"},
		{"most transfers", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -12)}, parts{"0": {1: {3, 4, 5}}}, "PARTLY -5"},
		{"most transfers, and a row that is something else", []*bankRow{row(1, -3), row(2, -4), elsewhere(row(2, -5))}, []*payment{pay(1, -12)}, parts{"0": {1: {3, 4, 5}}}, "PARTLY -5"},
		{"all transfers, booked as something else", []*bankRow{elsewhere(row(1, -3)), elsewhere(row(2, -4))}, []*payment{pay(1, -7)}, parts{"0": {1: {3, 4}}}, "ASSUMED"},
		{"half of them", []*bankRow{row(1, -3)}, []*payment{pay(1, -7)}, parts{"0": {1: {3, 4}}}, "UNSEEN"},
		{"the second way", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -7)}, parts{"0": {1: {7}, 2: {3, 4}}}, "SEEN"},
		{"parts that are not all of it", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -9)}, parts{"0": {1: {3, 4}}}, "UNSEEN"},
		{"all of a day", []*bankRow{row(1, -3), row(1, -4), row(1, 5)}, []*payment{pay(1, -7)}, nil, "SEEN"},
		{"what somebody booked is not of the day", []*bankRow{row(1, -3), row(1, -4), elsewhere(row(1, -9))}, []*payment{pay(1, -7)}, nil, "SEEN"},
		{"two days", []*bankRow{row(1, -3), row(2, -4)}, []*payment{pay(1, -7)}, nil, "UNSEEN"},
		{"equal rows among others", []*bankRow{row(1, -3), row(1, -8), row(1, -3)}, []*payment{pay(1, -6)}, nil, "SEEN"},
		{"what somebody said", []*bankRow{row(1, -1)}, []*payment{{Currency: "IDR", Cents: -1, Missing: -1, Day: day(1), Said: &no}, {Currency: "IDR", Cents: -2, Missing: -2, Day: day(1), Said: &yes}, pay(1, -1)}, nil, "NO YES SEEN"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for i, p := range c.payments {
				p.Key = fmt.Sprint(i)
			}
			s := &statement{payments: c.payments}
			require.NoError(t, s.match(c.rows, func() (parts, error) { return c.parts, nil }))
			var got []string
			for _, p := range c.payments {
				got = append(got, p.state())
				if p.state() == "PARTLY" {
					got = append(got, fmt.Sprint(p.Missing))
				}
			}
			require.Equal(t, c.want, strings.Join(got, " "))
		})
	}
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
