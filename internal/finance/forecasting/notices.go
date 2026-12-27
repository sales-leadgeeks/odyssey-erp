package forecasting

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/language"
	"golang.org/x/text/message"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Dispatcher sends a notice to a user.
type Dispatcher interface {
	Dispatch(context.Context, notifications.Message) error
}

// Notices tells those who look after the forecast of a company that it falls below what a scenario allows: once, until
// a forecast is above that again. What could not be sent is sent with the next forecast.
func Notices(pool *pgxpool.Pool, dispatcher Dispatcher) func(ctx context.Context, companyID, scenarioID int64) error {
	q := sqlc.New(pool)
	return func(ctx context.Context, companyID, scenarioID int64) error {
		low, err := q.ForecastToWarnOf(ctx, sqlc.ForecastToWarnOfParams{ID: scenarioID, CompanyID: companyID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		people, err := q.ForecastManagers(ctx, companyID)
		if err != nil {
			return err
		}
		name := notifications.Plain(low.Name)
		day, least, limit := low.LowestOn.Time.Format("02-01-2006"), money(low.BaseCurrency, low.Lowest), money(low.BaseCurrency, low.WarnBelow)
		var failures []error
		for _, person := range people {
			failures = append(failures, dispatcher.Dispatch(ctx, notifications.Message{RecipientID: person, Type: notifications.TypeCashForecastLow, DedupeKey: fmt.Sprintf("cash-forecast:%d:%d", scenarioID, low.RunID),
				Title: "Kas diperkirakan di bawah batas / Cash is expected to fall below the limit", URL: shared.InCompany(fmt.Sprintf("%s?scenario=%d", Path, scenarioID), companyID),
				Body: name + notifications.Text(fmt.Sprintf(": %s pada %s, batasnya %s / ", least, day, limit)) + name + notifications.Text(fmt.Sprintf(": %s on %s, the limit is %s", least, day, limit))}))
		}
		if err := errors.Join(failures...); err != nil || len(people) == 0 { // somebody may get the right tomorrow
			return err
		}
		return q.ForecastWarned(ctx, sqlc.ForecastWarnedParams{ID: scenarioID, CompanyID: companyID, RunID: low.RunID})
	}
}

// money writes an amount as the pages do.
func money(currency, amount string) string {
	value, _ := fx.ParseDecimal(amount)
	return message.NewPrinter(language.Indonesian).Sprintf("%s %.2f", currency, value.Float64())
}
