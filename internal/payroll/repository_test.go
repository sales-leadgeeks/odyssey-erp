package payroll

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRegularRunUUIDIsDeterministicByCompanyAndPeriod(t *testing.T) {
	require.Equal(t, regularRunUUID(1, 2, 0), regularRunUUID(1, 2, 0))
	require.NotEqual(t, regularRunUUID(1, 2, 0), regularRunUUID(1, 3, 0))
	require.NotEqual(t, regularRunUUID(1, 2, 0), regularRunUUID(2, 2, 0))
	require.NotEqual(t, regularRunUUID(1, 2, 0), regularRunUUID(1, 2, 1), "after a reversal")
}
