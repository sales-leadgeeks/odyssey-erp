package received

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWhatCanBeClearedIsShown, however many others wait.
func TestWhatCanBeClearedIsShown(t *testing.T) {
	var all []Order
	for i := range shownOrders + 100 {
		all = append(all, Order{Number: fmt.Sprintf("PO-%04d", i), Supplier: "CV Lama", WaitsFor: "INVOICE"})
	}
	all[0].WaitsFor = "MOVED"
	all = append(all, Order{Number: "PO-9001", Supplier: "PT Baru"}, Order{Number: "PO-9002", Supplier: "PT Baru"})
	shown, more := arrange(all, "")
	require.Len(t, shown, shownOrders)
	require.Equal(t, 102, more)
	require.Equal(t, []string{"PO-9001", "PO-9002", "PO-0001"}, []string{shown[0].Number, shown[1].Number, shown[2].Number})
	require.Equal(t, "PO-0000", all[0].Number, "the sums are taken from the same list")
	for search, want := range map[string]int{"po-0000": 1, " pt baru ": 2, "nobody": 0} {
		shown, more = arrange(all, search)
		require.Len(t, shown, want, search)
		require.Zero(t, more)
	}
}
