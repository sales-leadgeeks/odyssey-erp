package shared

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type validateLine struct {
	Quantity float64 `json:"quantity" validate:"required,gt=0"`
	Price    float64 `json:"unit_price" validate:"gte=0"`
}

type validateRequest struct {
	Currency string         `json:"currency" validate:"required,len=3"`
	Lines    []validateLine `json:"lines" validate:"required,min=1,dive"`
}

func TestStructNamesFieldsAndRules(t *testing.T) {
	require.NoError(t, Struct(validateRequest{Currency: "IDR", Lines: []validateLine{{Quantity: 1}}}))

	err := Struct(validateRequest{Currency: "RUPIAH", Lines: []validateLine{{Quantity: 1}, {Quantity: -1, Price: -2}}})
	require.ErrorIs(t, err, appshared.ErrValidation)
	require.Equal(t, "currency must be exactly 3 characters; lines[1].quantity must be greater than 0; lines[1].unit_price must be at least 0", err.Error())
	require.NotContains(t, err.Error(), "RUPIAH", "the submitted value is not echoed")

	err = Struct(validateRequest{Currency: "IDR", Lines: []validateLine{}})
	require.Equal(t, "lines must have at least 1 item", err.Error())
}

func TestUserMessage(t *testing.T) {
	require.Equal(t, "line 2: unit_price is not a number", UserMessage(appshared.NewValidationError("line 2", "unit_price is not a number")))
	require.Equal(t, appshared.UserSafeMessage(errors.New("pq: secret")), UserMessage(errors.New("pq: secret")))
	_, err := ParseFormNumber("discount_percent", 1, " ", true)
	require.NoError(t, err)
	_, err = ParseFormNumber("discount_percent", 1, "abc", true)
	require.EqualError(t, err, "line 1: discount_percent is not a number")
}

func TestParseFormNumberRejectsUnstorableValues(t *testing.T) {
	tests := []struct {
		name, field, raw, want string
	}{
		{"inf", "quantity", "Inf", "line 1: quantity is not a number"},
		{"plus inf", "unit_price", "+Inf", "line 1: unit_price is not a number"},
		{"minus inf", "unit_price", "-Inf", "line 1: unit_price is not a number"},
		{"infinity", "unit_price", "Infinity", "line 1: unit_price is not a number"},
		{"nan", "quantity", "NaN", "line 1: quantity is not a number"},
		{"exponent overflow", "unit_price", "1e999", "line 1: unit_price is not a number"},
		{"quantity beyond NUMERIC(14,4)", "quantity", "10000000000", "line 1: quantity is too large"},
		{"price beyond NUMERIC(18,2)", "unit_price", "1000000000000000", "line 1: unit_price is too large"},
		{"negative beyond the column", "unit_price", "-1000000000000000", "line 1: unit_price is too large"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseFormNumber(tt.field, 1, tt.raw, false)
			require.ErrorIs(t, err, appshared.ErrValidation)
			require.EqualError(t, err, tt.want)
		})
	}

	for _, ok := range []struct {
		field, raw string
		want       float64
	}{
		{"quantity", "9999999999.9999", MaxQuantity},
		{"unit_price", "999999999999999", MaxAmount},
		{"unit_price", " 12.50 ", 12.5},
	} {
		got, err := ParseFormNumber(ok.field, 1, ok.raw, false)
		require.NoError(t, err)
		require.Equal(t, ok.want, got)
	}
}

func TestStructRejectsNonFiniteAndOversizedNumbers(t *testing.T) {
	type line struct {
		Quantity float64 `json:"quantity" validate:"required,gt=0,finite,lte=9999999999.9999"`
		Price    float64 `json:"unit_price" validate:"gte=0,finite,lte=999999999999999"`
		Percent  float64 `json:"tax_percent" validate:"gte=0,lte=100"`
	}
	tests := []struct {
		name string
		in   line
		want string
	}{
		{"valid", line{Quantity: 1, Price: 2, Percent: 3}, ""},
		{"inf quantity", line{Quantity: math.Inf(1), Price: 2}, "quantity must be a finite number"},
		{"nan quantity", line{Quantity: math.NaN(), Price: 2}, "quantity must be greater than 0"},
		{"inf price", line{Quantity: 1, Price: math.Inf(1)}, "unit_price must be a finite number"},
		{"minus inf price", line{Quantity: 1, Price: math.Inf(-1)}, "unit_price must be at least 0"},
		{"nan price", line{Quantity: 1, Price: math.NaN()}, "unit_price must be at least 0"},
		{"nan percent", line{Quantity: 1, Percent: math.NaN()}, "tax_percent must be at least 0"},
		{"huge quantity", line{Quantity: 1e10}, "quantity must be at most 9999999999.9999"},
		{"huge price", line{Quantity: 1, Price: 1e16}, "unit_price must be at most 999999999999999"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Struct(tt.in)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, appshared.ErrValidation)
			require.Contains(t, err.Error(), tt.want)
		})
	}
}
