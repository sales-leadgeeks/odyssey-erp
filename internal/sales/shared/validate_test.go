package shared

import (
	"errors"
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
