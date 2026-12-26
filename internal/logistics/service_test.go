package logistics

import (
	"context"
	"strings"
	"testing"
)

func TestServiceRejectsInvalidSetupInputsWithoutRepository(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()

	tests := []struct {
		name string
		call func() error
		want string
	}{
		{"shipment number", func() error { _, err := svc.CreateShipment(ctx, CreateShipmentInput{}); return err }, "shipment number is required"},
		{"shipment type", func() error {
			_, err := svc.CreateShipment(ctx, CreateShipmentInput{ShipmentNumber: "SHP-1", ShipmentType: ShipmentType("INVALID")})
			return err
		}, "invalid shipment type"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error=%v want %q", err, tt.want)
			}
		})
	}
}
