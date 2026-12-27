package distribution

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestAMinuteOfAFormEndsWithIt: goods that left in the last second of a minute have not arrived before that.
func TestAMinuteOfAFormEndsWithIt(t *testing.T) {
	left := time.Date(2026, 3, 2, 8, 30, 59, 999_999_000, shared.BusinessLocation) // the database keeps microseconds
	at, err := momentOf("2026-03-02T08:30")
	require.NoError(t, err)
	require.False(t, at.Before(left), at)
	require.True(t, at.Before(left.Add(time.Microsecond)), at)

	now := time.Now()
	at, err = momentOf(now.In(shared.BusinessLocation).Format("2006-01-02T15:04"))
	require.NoError(t, err)
	require.False(t, at.After(time.Now()), "not in the future")
}
