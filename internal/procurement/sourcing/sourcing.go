// Package sourcing is about suppliers before anything is ordered: contracts with them and how orders keep to these,
// requests for quotation with the answers and the award, and what each supplier did in a month.
package sourcing

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/procurement"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

var (
	// ErrNotFound means that the company has no such record.
	ErrNotFound = errors.New("sourcing: not found")
	// ErrMovedOn refuses to change what somebody else has dealt with meanwhile.
	ErrMovedOn = errors.New("sourcing: changed meanwhile")
	// ErrOwnWork refuses somebody who decides about what they have written into themselves.
	ErrOwnWork = errors.New("sourcing: own work")
)

func init() {
	shared.RegisterUserSafeMessage(ErrMovedOn, "Isinya sudah diubah atau diputuskan orang lain; periksa lagi / Somebody else has changed or decided this meanwhile; look again")
	shared.RegisterUserSafeMessage(ErrOwnWork, "Orang lain harus memutuskannya: Anda ikut menulis atau mengajukannya / Somebody else has to decide: you have written or submitted it")
}

// Actor is who does something, and for which company.
type Actor struct{ UserID, CompanyID int64 }

// Service keeps contracts, requests for quotation and scorecards.
type Service struct {
	pool   *pgxpool.Pool
	q      *sqlc.Queries
	rates  procurement.RateResolver
	orders Orders
}

// NewService returns a service. Without rates nothing in a foreign currency can be compared.
func NewService(pool *pgxpool.Pool, rates procurement.RateResolver) *Service {
	return &Service{pool: pool, q: sqlc.New(pool), rates: rates}
}

func refuse(message string) error { return shared.NewValidationError("", message) }

func date(day time.Time) pgtype.Date { return pgtype.Date{Time: day, Valid: !day.IsZero()} }

// decimal reads a number of the database.
func decimal(text string) fx.Decimal {
	value, err := fx.ParseDecimal(text)
	if err != nil {
		return fx.Decimal{}
	}
	return value
}

var nothing = fx.MustDecimal("0")

// largest is more than the columns of an order hold.
var largest = fx.MustDecimal("10000000000")

// audit records on the transaction of what was done.
func audit(ctx context.Context, tx pgx.Tx, by Actor, action, entity string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: by.CompanyID, ActorID: by.UserID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// seen names the state of a record that a page showed, so that nobody decides about something else than they saw.
func seen(at pgtype.Timestamptz) string { return strconv.FormatInt(at.Time.UnixMicro(), 10) }

// reasonOf cleans a reason and insists on one.
func reasonOf(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", refuse("Isi alasannya / Enter the reason")
	}
	if len(text) > 1000 {
		return "", refuse("Alasannya terlalu panjang / The reason is too long")
	}
	return text, nil
}

func noRow(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// rateOf is what a unit of a currency is worth in that of the company on a day.
func (s *Service) rateOf(ctx context.Context, base, currency string, day time.Time) (fx.Decimal, error) {
	if base == currency {
		return fx.MustDecimal("1"), nil
	}
	if s.rates == nil {
		return fx.Decimal{}, fx.ErrRateNotFound
	}
	quote, err := s.rates.Resolve(ctx, base, currency, day)
	return quote.Rate, err
}

// rateFinder says what a unit of a currency is worth today in that of the company.
type rateFinder func(ctx context.Context, base, currency string) (fx.Decimal, error)

func (s *Service) today(ctx context.Context, base, currency string) (fx.Decimal, error) {
	return s.rateOf(ctx, base, currency, shared.BusinessToday())
}

// remembering returns a finder that looks rates up and one that knows only what the first has found. A transaction gets
// the second: it has a connection already, and if all of them wait for another one nobody goes on.
func (s *Service) remembering() (find, known rateFinder) {
	type answer struct {
		rate fx.Decimal
		err  error
	}
	found := map[string]answer{}
	find = func(ctx context.Context, base, currency string) (fx.Decimal, error) {
		rate, err := s.today(ctx, base, currency)
		found[base+currency] = answer{rate, err}
		return rate, err
	}
	known = func(_ context.Context, base, currency string) (fx.Decimal, error) {
		if one, ok := found[base+currency]; ok {
			return one.rate, one.err
		}
		return fx.Decimal{}, ErrMovedOn // another currency has come in since
	}
	return find, known
}
