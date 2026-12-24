package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestValidateBootstrapInput(t *testing.T) {
	require.NoError(t, validateBootstrapInput("postgres://db", "admin@example.com", "strong-password"))
	require.Error(t, validateBootstrapInput("", "admin@example.com", "strong-password"))
	require.Error(t, validateBootstrapInput("postgres://db", "invalid", "strong-password"))
	require.Error(t, validateBootstrapInput("postgres://db", "admin@example.com", "short"))
}
