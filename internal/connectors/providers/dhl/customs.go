package dhl

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// declaration is what customs are told about goods that were sold, and what they are worth.
func declaration(b connectors.CarrierBooking) (object, json.Number, error) {
	var lines []object
	var total fx.Decimal
	for i, good := range b.Goods {
		price, err := fx.ParseDecimal(good.Price.String())
		if err != nil {
			return nil, "", fmt.Errorf("%w: dhl: price of %s: %w", connectors.ErrRefused, good.Name, err)
		}
		price = price.Round(2) // so that the lines come to what is declared
		pieces, _ := fx.ParseDecimal(fmt.Sprint(good.Pieces))
		total = total.Add(price.Mul(pieces))
		line := object{"number": i + 1, "description": good.Name, "price": json.Number(price.String()), "quantity": object{"value": good.Pieces, "unitOfMeasurement": "PCS"},
			"manufacturerCountry": b.Origin, "exportReasonType": "permanent", "weight": object{"netValue": good.Weight, "grossValue": good.Weight}}
		if good.Code != "" {
			line["commodityCodes"] = []object{{"typeCode": "outbound", "value": good.Code}}
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil, "", fmt.Errorf("%w: dhl: customs have to know the goods", connectors.ErrRefused)
	}
	return object{"lineItems": lines, "invoice": object{"number": b.Invoice, "date": b.Ready.In(shared.BusinessLocation).Format(time.DateOnly)},
		"exportReason": "Sale", "exportReasonType": "commercial_purpose_or_sale", "shipmentType": "commercial"}, json.Number(total.Round(2).String()), nil
}
