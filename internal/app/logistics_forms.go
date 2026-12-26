package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	accountingmoney "github.com/odyssey-erp/odyssey-erp/internal/accounting/money"
	"github.com/odyssey-erp/odyssey-erp/internal/freight"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

var errRateCardForm = errors.New("logistics: rate card form")

func init() {
	shared.RegisterUserSafeMessage(errRateCardForm, "Periksa rute, tarif, dan tanggal: tarif harus angka biasa dan masa berlaku harus berurutan / Check the route, rates and dates: rates are plain numbers and the validity has to run forward")
}

var rateCardServiceLevels = []freight.ServiceLevel{freight.ServiceLevelStandard, freight.ServiceLevelExpress, freight.ServiceLevelOvernight, freight.ServiceLevelEconomy}

// names returns what records of a company are called, by id.
func (p RouterParams) names(ctx context.Context, sql string, companyID int64) map[int64]string {
	names := map[int64]string{}
	rows, err := p.Pool.Query(ctx, sql, companyID)
	if err == nil {
		var id int64
		var name string
		_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error { names[id] = name; return nil })
	}
	if err != nil {
		p.Logger.ErrorContext(ctx, "names for freight", slog.Any("error", err))
	}
	return names
}

const (
	carrierNames    = `SELECT id,carrier_name FROM carriers WHERE company_id=$1 ORDER BY carrier_name`
	loadNumbers     = `SELECT id,load_number FROM loads WHERE company_id=$1`
	shipmentNumbers = `SELECT id,shipment_number FROM shipments WHERE company_id=$1`
)

func named(names map[int64]string, id *int64) string {
	if id == nil {
		return ""
	}
	return names[*id]
}

// rateCardRow is a rate card with the name of its carrier, empty for all of them.
type rateCardRow struct {
	*freight.RateCard
	Carrier string
}

func (p RouterParams) rateCardRows(ctx context.Context, companyID int64, cards []*freight.RateCard) []rateCardRow {
	carriers := p.names(ctx, carrierNames, companyID)
	rows := make([]rateCardRow, len(cards))
	for i, card := range cards {
		rows[i] = rateCardRow{card, named(carriers, card.CarrierID)}
	}
	return rows
}

// chargeRow is a freight charge with the names of what it is for.
type chargeRow struct {
	*freight.FreightCharge
	Carrier, Shipment, Load string
}

func (p RouterParams) chargeRows(ctx context.Context, companyID int64, charges []*freight.FreightCharge) []chargeRow {
	carriers, shipments, loads := p.names(ctx, carrierNames, companyID), p.names(ctx, shipmentNumbers, companyID), p.names(ctx, loadNumbers, companyID)
	rows := make([]chargeRow, len(charges))
	for i, charge := range charges {
		rows[i] = chargeRow{charge, named(carriers, charge.CarrierID), named(shipments, charge.ShipmentID), named(loads, charge.LoadID)}
	}
	return rows
}

func (p RouterParams) renderRateCardForm(w http.ResponseWriter, r *http.Request, token, message string, status int) {
	id, _ := shared.IdentityFromContext(r.Context())
	err := p.Templates.RenderStatus(w, "pages/logistics/new_rate_card.html", view.TemplateData{
		Title: "New Rate Card", CurrentPath: "/logistics/rate-cards", CSRFToken: token,
		Data: map[string]any{"Carriers": p.names(r.Context(), carrierNames, id.CompanyID), "ServiceLevels": rateCardServiceLevels, "Error": message, "Form": r.Form, "Today": time.Now().Format("2006-01-02")},
	}, status)
	if err != nil {
		p.Logger.Error("render rate card form", slog.Any("error", err))
	}
}

func (p RouterParams) createRateCard(w http.ResponseWriter, r *http.Request, id shared.RequestIdentity, token string) {
	input, err := rateCardInput(r)
	if err == nil && input.CarrierID != nil && p.names(r.Context(), carrierNames, id.CompanyID)[*input.CarrierID] == "" {
		err = errRateCardForm
	}
	if err == nil {
		input.CompanyID, input.CreatedBy = id.CompanyID, id.UserID
		_, err = p.FreightService.CreateRateCard(r.Context(), input)
	}
	if err != nil {
		p.Logger.Warn("create rate card", slog.Any("error", err))
		p.renderRateCardForm(w, r, token, shared.UserSafeMessage(err), http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/logistics/rate-cards", http.StatusSeeOther)
}

func rateCardInput(r *http.Request) (freight.CreateRateCardInput, error) {
	if err := r.ParseForm(); err != nil {
		return freight.CreateRateCardInput{}, errRateCardForm
	}
	text := func(field string) string { return strings.TrimSpace(r.PostFormValue(field)) }
	in := freight.CreateRateCardInput{
		OriginCity: text("origin_city"), OriginCountry: text("origin_country"),
		DestinationCity: text("destination_city"), DestinationCountry: text("destination_country"),
		ServiceLevel: freight.ServiceLevel(text("service_level")), Currency: strings.ToUpper(text("currency")),
	}
	if carrier := shared.FormID(r.PostFormValue("carrier_id")); carrier > 0 {
		in.CarrierID = &carrier
	}
	valid := in.OriginCity != "" && in.OriginCountry != "" && in.DestinationCity != "" && in.DestinationCountry != "" && len(in.Currency) == 3
	known := false
	for _, level := range rateCardServiceLevels {
		known = known || level == in.ServiceLevel
	}
	amount := func(field string, scale int) *accountingmoney.Money {
		if text(field) == "" {
			return nil
		}
		raw, err := shared.ParseAmountText(text(field))
		if err != nil || strings.HasPrefix(raw, "-") {
			valid = false
			return nil
		}
		m, err := accountingmoney.Parse(raw, scale)
		if err != nil {
			valid = false
			return nil
		}
		return &m
	}
	base := amount("base_rate", 2)
	in.PerKgRate, in.PerCbmRate = amount("per_kg_rate", 2), amount("per_cbm_rate", 2)
	in.MinWeightKg, in.MaxWeightKg = amount("min_weight_kg", 4), amount("max_weight_kg", 4)
	var err error
	if in.EffectiveDate, err = time.Parse("2006-01-02", text("effective_date")); err != nil {
		valid = false
	}
	if text("expiration_date") != "" {
		until, err := time.Parse("2006-01-02", text("expiration_date"))
		if err != nil || until.Before(in.EffectiveDate) {
			valid = false
		}
		in.ExpirationDate = &until
	}
	if in.MinWeightKg != nil && in.MaxWeightKg != nil && in.MaxWeightKg.Cmp(*in.MinWeightKg) < 0 {
		valid = false
	}
	if !valid || !known || base == nil {
		return freight.CreateRateCardInput{}, errRateCardForm
	}
	in.BaseRate = *base
	return in, nil
}
