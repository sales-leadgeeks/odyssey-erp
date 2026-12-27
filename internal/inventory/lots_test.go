package inventory

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func shown(shares []lotShare) string {
	var parts []string
	for _, share := range shares {
		part := fmt.Sprintf("%s:%d", share.lot.LotNumber, share.units)
		if share.assumed {
			part += "?"
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, " ")
}

func TestTakeFromLots(t *testing.T) {
	two := []InventoryLot{{LotNumber: "A", QtyOnHand: fromUnits(30)}, {LotNumber: "B", QtyOnHand: fromUnits(50)}}
	part := []InventoryLot{{LotNumber: "A", QtyOnHand: fromUnits(30), Held: fromUnits(20)}, {LotNumber: "B", QtyOnHand: fromUnits(50), Held: fromUnits(10)}}
	for name, c := range map[string]struct {
		lots        []InventoryLot
		stock, need int64
		number      string
		want        string
		keep        int64
	}{
		"no lots":                         {nil, 100, 40, "", ":40", 0},
		"no lots, more than there is":     {nil, 10, 40, "", ":40", 0},
		"no lots, below zero":             {nil, -10, 40, "", ":40", 0},
		"one lot is no assumption":        {two[:1], 30, 10, "", "A:10", 0},
		"in their order":                  {two, 80, 40, "", "A:30? B:10?", 0},
		"everything is no assumption":     {two, 80, 80, "", "A:30 B:50", 0},
		"stock without a lot goes first":  {two, 100, 40, "", ":20? A:20?", 0},
		"stock without a lot covers it":   {two, 100, 15, "", ":15?", 0},
		"more than there is":              {two, 100, 120, "", ":40 A:30 B:50", 0},
		"more than there is, all in lots": {two, 80, 90, "", "A:30 B:50 :10", 0},
		"named":                           {two, 80, 40, "B", "B:40", 0},
		"named, but the books have less":  {two, 100, 60, "B", "B:50 :10?", 0},
		"named, but unknown here":         {two, 80, 40, "C", "A:30? B:10?", 0},
		"on hold without a lot goes last": {two, 100, 95, "", "A:30? B:50? :15?", 20},
		"on hold, but the lot is named":   {two, 100, 40, "B", "B:40", 20},
		"lots on hold in part":            {part, 80, 45, "", "A:10? B:35?", 0},
		"their rest goes last":            {part, 100, 85, "", ":5? A:30? B:50?", 15},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, shown(takeFromLots(c.lots, c.stock, c.need, c.number, c.keep)))
		})
	}
}

func TestReturnToLots(t *testing.T) {
	left := func(parts ...lotShare) []lotShare { return parts }
	a, b := lotShare{lot: InventoryLot{LotNumber: "A"}, units: 30}, lotShare{lot: InventoryLot{LotNumber: "B"}, units: 10}
	none, back := lotShare{units: 5}, lotShare{lot: InventoryLot{LotNumber: "A"}, units: 0}
	require.Equal(t, "A:30 B:10", shown(returnToLots(left(a, b), 40)))
	require.Equal(t, "A:30? B:2?", shown(returnToLots(left(a, b), 32)))
	require.Equal(t, "B:7", shown(returnToLots(left(back, b), 7)), "all of A is back already")
	require.Equal(t, ":5? A:1?", shown(returnToLots(left(none, a), 6)))
	require.Equal(t, "B:10 :2", shown(returnToLots(left(b), 12)))
	require.Equal(t, ":8", shown(returnToLots(left(none), 8)), "one line for goods without lots")
	require.Equal(t, ":3", shown(returnToLots(nil, 3)), "a movement of an earlier release named no lot")
}
