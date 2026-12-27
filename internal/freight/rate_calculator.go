package freight

import (
	"context"
	"fmt"
	"math/big"
	"time"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ═══════════════════════════════════════════════════════════════════════════
// RATE CALCULATION SERVICE
// ═══════════════════════════════════════════════════════════════════════════

type RateCalculator interface {
	CalculateFreight(ctx context.Context, input CalculateFreightInput) (*CalculateFreightOutput, error)
	PriceOf(ctx context.Context, companyID, rateCardID int64, weight, volume *accountingmoney.Money) (*CalculateFreightOutput, error)
	ValidateRateCard(rateCard *RateCard, weight, volume *accountingmoney.Money) error
}

type rateCalculator struct {
	repo Repository
}

func NewRateCalculator(repo Repository) RateCalculator {
	return &rateCalculator{repo: repo}
}

// CalculateFreight computes total freight charge including surcharges
// Calculation: base_rate + (weight * per_kg_rate) + (volume * per_cbm_rate) + surcharges, and at least the minimum charge
func (rc *rateCalculator) CalculateFreight(ctx context.Context, input CalculateFreightInput) (*CalculateFreightOutput, error) {
	if input.CompanyID == 0 {
		return nil, fmt.Errorf("company_id is required")
	}
	if input.OriginCity == "" || input.DestinationCity == "" {
		return nil, fmt.Errorf("origin_city and destination_city are required")
	}

	// Find applicable rate card
	lookup := RateLookup{
		CarrierID:       input.CarrierID,
		OriginCity:      input.OriginCity,
		DestinationCity: input.DestinationCity,
		ServiceLevel:    input.ServiceLevel,
		WeightKg:        input.WeightKg,
		VolumeCbm:       input.VolumeCbm,
		AsOfDate:        time.Now(),
	}

	rateCard, err := rc.repo.GetApplicableRateCard(ctx, input.CompanyID, lookup)
	if err != nil {
		return nil, fmt.Errorf("rate card lookup failed: %w", err)
	}
	if rateCard == nil {
		return nil, fmt.Errorf("no applicable rate card found for route %s -> %s", input.OriginCity, input.DestinationCity)
	}

	return rc.price(ctx, rateCard, input.CarrierID, input.WeightKg, input.VolumeCbm)
}

// PriceOf computes the charge of one rate card.
func (rc *rateCalculator) PriceOf(ctx context.Context, companyID, rateCardID int64, weight, volume *accountingmoney.Money) (*CalculateFreightOutput, error) {
	rateCard, err := rc.repo.GetRateCard(ctx, companyID, rateCardID)
	if err != nil {
		return nil, fmt.Errorf("rate card: %w", err)
	}
	return rc.price(ctx, rateCard, nil, weight, volume)
}

func (rc *rateCalculator) price(ctx context.Context, rateCard *RateCard, carrierID *int64, weight, volume *accountingmoney.Money) (*CalculateFreightOutput, error) {
	// Validate rate card applies to weight/volume range
	if err := rc.ValidateRateCard(rateCard, weight, volume); err != nil {
		return nil, err
	}
	if carrierID == nil {
		carrierID = rateCard.CarrierID
	}

	// Calculate base charge (always applies)
	baseCharge := rateCard.BaseRate

	// Calculate weight charge (weight_kg * per_kg_rate)
	var weightCharge *accountingmoney.Money
	if weight != nil && rateCard.PerKgRate != nil {
		wc := multiplyMoney(*weight, *rateCard.PerKgRate)
		weightCharge = &wc
	}

	// Calculate volume charge (volume_cbm * per_cbm_rate)
	var volumeCharge *accountingmoney.Money
	if volume != nil && rateCard.PerCbmRate != nil {
		vc := multiplyMoney(*volume, *rateCard.PerCbmRate)
		volumeCharge = &vc
	}

	// Get applicable surcharges
	surcharges, err := rc.repo.ListRateSurcharges(ctx, rateCard.CompanyID, rateCard.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch surcharges: %w", err)
	}

	// What the transport itself costs. A percentage is of that.
	freightTotal := baseCharge
	if weightCharge != nil {
		freightTotal = freightTotal.Add(*weightCharge)
	}
	if volumeCharge != nil {
		freightTotal = freightTotal.Add(*volumeCharge)
	}
	transport := freightTotal

	// Calculate total surcharges
	var surchargeTotal accountingmoney.Money
	surchargeBreakdown := ""

	for _, surcharge := range surcharges {
		// Check if surcharge is still effective
		if surcharge.ExpirationDate != nil && surcharge.ExpirationDate.Before(shared.BusinessToday()) {
			continue
		}

		// Fixed surcharge amount
		if surcharge.SurchargeAmount != nil {
			surchargeTotal = surchargeTotal.Add(*surcharge.SurchargeAmount)
			surchargeBreakdown += fmt.Sprintf("%s: %s\n", surcharge.SurchargeName, surcharge.SurchargeAmount)
		}

		// Percentage-based surcharge
		if surcharge.SurchargePercent != nil && *surcharge.SurchargePercent > 0 {
			percentMoney := percentageOf(transport, *surcharge.SurchargePercent)
			surchargeTotal = surchargeTotal.Add(percentMoney)
			surchargeBreakdown += fmt.Sprintf("%s (%.2f%%): %s\n", surcharge.SurchargeName, *surcharge.SurchargePercent, percentMoney)
		}
	}

	// Calculate total freight
	if surchargeTotal.Amount != "" {
		freightTotal = freightTotal.Add(surchargeTotal)
	}
	if rateCard.MinimumCharge != nil && parseDecimal(freightTotal.Amount) < parseDecimal(rateCard.MinimumCharge.Amount) {
		freightTotal = *rateCard.MinimumCharge
	}

	// Build breakdown for audit trail
	breakdown := fmt.Sprintf("Base Rate: %s\n", baseCharge)
	if weightCharge != nil {
		breakdown += fmt.Sprintf("Weight (%.2f kg × %s/kg): %s\n", parseDecimal(weight.Amount), rateCard.PerKgRate, weightCharge)
	}
	if volumeCharge != nil {
		breakdown += fmt.Sprintf("Volume (%.2f cbm × %s/cbm): %s\n", parseDecimal(volume.Amount), rateCard.PerCbmRate, volumeCharge)
	}
	if surchargeTotal.Amount != "" {
		breakdown += fmt.Sprintf("Surcharges: %s\n%s", surchargeTotal, surchargeBreakdown)
	}
	breakdown += fmt.Sprintf("Total Freight: %s", freightTotal)

	zeroSurcharge := accountingmoney.Money{Amount: "0", Scale: baseCharge.Scale}
	if surchargeTotal.Amount == "" {
		surchargeTotal = zeroSurcharge
	}

	return &CalculateFreightOutput{
		RateCardID:     rateCard.ID,
		CarrierID:      carrierID,
		BaseCharge:     baseCharge,
		WeightCharge:   weightCharge,
		VolumeCharge:   volumeCharge,
		SurchargeTotal: &surchargeTotal,
		FreightTotal:   freightTotal,
		Currency:       rateCard.Currency,
		Breakdown:      breakdown,
	}, nil
}

// ValidateRateCard checks if rate card applies to given weight/volume
func (rc *rateCalculator) ValidateRateCard(rateCard *RateCard, weight, volume *accountingmoney.Money) error {
	if weight == nil || weight.Amount == "" {
		return nil
	}

	weightVal := parseDecimal(weight.Amount)

	// Check weight range if specified
	if rateCard.MinWeightKg != nil && rateCard.MinWeightKg.Amount != "" {
		minVal := parseDecimal(rateCard.MinWeightKg.Amount)
		if weightVal < minVal {
			return fmt.Errorf("weight %.2f kg below minimum %.2f kg", weightVal, minVal)
		}
	}

	if rateCard.MaxWeightKg != nil && rateCard.MaxWeightKg.Amount != "" {
		maxVal := parseDecimal(rateCard.MaxWeightKg.Amount)
		if weightVal > maxVal {
			return fmt.Errorf("weight %.2f kg exceeds maximum %.2f kg", weightVal, maxVal)
		}
	}

	return nil
}

// ═══════════════════════════════════════════════════════════════════════════
// HELPER FUNCTIONS FOR MONEY ARITHMETIC
// ═══════════════════════════════════════════════════════════════════════════

// multiplyMoney multiplies two Money values using big.Rat
func multiplyMoney(a, b accountingmoney.Money) accountingmoney.Money {
	aRat := new(big.Rat)
	aRat.SetString(a.Amount)
	bRat := new(big.Rat)
	bRat.SetString(b.Amount)
	result := new(big.Rat).Mul(aRat, bRat)

	scale := a.Scale
	if b.Scale > scale {
		scale = b.Scale
	}

	return accountingmoney.Money{
		Amount: result.FloatString(scale),
		Scale:  scale,
	}
}

// percentageOf calculates a percentage of a Money value
func percentageOf(m accountingmoney.Money, percent float64) accountingmoney.Money {
	mRat := new(big.Rat)
	mRat.SetString(m.Amount)
	percentRat := new(big.Rat).SetFloat64(percent / 100)
	result := new(big.Rat).Mul(mRat, percentRat)

	return accountingmoney.Money{
		Amount: result.FloatString(m.Scale),
		Scale:  m.Scale,
	}
}

// parseDecimal converts a Money amount string to float64
func parseDecimal(amount string) float64 {
	rat := new(big.Rat)
	_, ok := rat.SetString(amount)
	if !ok {
		return 0
	}
	f64, _ := rat.Float64()
	return f64
}
