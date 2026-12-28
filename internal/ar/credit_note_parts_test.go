package ar

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// TestACartonIsCreditedByThePiece: a dozen was invoiced for 0.18, and no piece of it is credited for more than two cents or
// for less than one.
func TestACartonIsCreditedByThePiece(t *testing.T) {
	d := fx.MustDecimal
	whole, value := d("12"), d("0.18")
	left := creditedLine{quantity: whole, subtotal: value, tax: d("0"), wholeQuantity: &whole, wholeSubtotal: &value}
	for i := range 12 {
		part, err := credited(CreateARCreditNoteLineInput{Quantity: 1, UnitPrice: 0.015}, left, true)
		require.NoError(t, err)
		require.Zero(t, part.subtotal.Cmp(d([]string{"0.02", "0.01"}[i%2])), "%s for piece %d", part.subtotal, i+1)
		left.quantity, left.subtotal = left.quantity.Sub(part.quantity), left.subtotal.Sub(part.subtotal)
	}
	require.True(t, left.subtotal.IsZero())
}
