package fx

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var isoCurrency = regexp.MustCompile(`^[A-Z]{3}$`)

var (
	ErrRateNotFound    = errors.New("fx: rate not found")
	ErrRateStale       = errors.New("fx: rate is stale")
	ErrInvalidCurrency = errors.New("fx: invalid currency")
	ErrInvalidRate     = errors.New("fx: invalid rate")
)

func init() {
	shared.RegisterUserSafeMessage(ErrRateNotFound, "There is no exchange rate for this currency yet. Enter one under Exchange rates or wait for the daily rates, then try again.")
	shared.RegisterUserSafeMessage(ErrRateStale, "The last exchange rate for this currency is too old. Enter one for the date of the document under Exchange rates, then try again.")
}

// Decimal is an exact decimal value. It is intentionally backed by a string
// at API boundaries so NUMERIC values never pass through float64.
type Decimal struct{ value *big.Rat }

func ParseDecimal(s string) (Decimal, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Decimal{}, fmt.Errorf("empty decimal")
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok {
		return Decimal{}, fmt.Errorf("invalid decimal %q", s)
	}
	return Decimal{value: r}, nil
}

func MustDecimal(s string) Decimal {
	d, err := ParseDecimal(s)
	if err != nil {
		panic(err)
	}
	return d
}
func (d Decimal) String() string {
	if d.value == nil {
		return "0"
	}
	return d.value.FloatString(10)
}

// MarshalJSON writes the exact number.
func (d Decimal) MarshalJSON() ([]byte, error) { return []byte(d.String()), nil }

// UnmarshalJSON reads a number, or a text with one.
func (d *Decimal) UnmarshalJSON(data []byte) error {
	value, err := ParseDecimal(strings.Trim(string(data), `"`))
	if err == nil {
		*d = value
	}
	return err
}

func (d Decimal) IsZero() bool              { return d.value == nil || d.value.Sign() == 0 }
func (d Decimal) Cmp(other Decimal) int     { return d.rat().Cmp(other.rat()) }
func (d Decimal) Add(other Decimal) Decimal { return Decimal{new(big.Rat).Add(d.rat(), other.rat())} }
func (d Decimal) Sub(other Decimal) Decimal { return Decimal{new(big.Rat).Sub(d.rat(), other.rat())} }
func (d Decimal) Mul(other Decimal) Decimal { return Decimal{new(big.Rat).Mul(d.rat(), other.rat())} }
func (d Decimal) Div(other Decimal) Decimal { return Decimal{new(big.Rat).Quo(d.rat(), other.rat())} }

// Float64 is for what still computes in it; two decimals survive the round trip.
func (d Decimal) Float64() float64 {
	value, _ := d.rat().Float64()
	return value
}

func (d Decimal) Round(scale int) Decimal {
	if scale < 0 {
		scale = 0
	}
	den := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
	n := new(big.Int).Mul(d.rat().Num(), den)
	q := new(big.Int).Quo(n, d.rat().Denom())
	rem := new(big.Int).Rem(n, d.rat().Denom())
	if new(big.Int).Abs(rem).Mul(new(big.Int).Abs(rem), big.NewInt(2)).Cmp(d.rat().Denom()) >= 0 {
		q.Add(q, big.NewInt(int64(d.rat().Sign())))
	}
	return Decimal{new(big.Rat).SetFrac(q, den)}
}
func (d Decimal) rat() *big.Rat {
	if d.value == nil {
		return new(big.Rat)
	}
	return new(big.Rat).Set(d.value)
}

func Currency(code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !isoCurrency.MatchString(code) {
		return "", fmt.Errorf("%w: %q", ErrInvalidCurrency, code)
	}
	return code, nil
}

// FXQuote says that one unit of QuoteCurrency is worth Rate units of
// BaseCurrency: 16,300 for the dollar in rupiah. Stored rates and
// CalculateBaseAmount follow it.
type FXQuote struct {
	BaseCurrency, QuoteCurrency string
	Rate                        Decimal
	RateDate                    time.Time
	Source                      string
	SourceReference             string
	ProviderUpdatedAt           time.Time
	RawPayloadHash              string
}
type FXQuoteSet struct {
	BaseCurrency      string
	RateDate          time.Time
	Source            string
	SourceReference   string
	ProviderUpdatedAt time.Time
	RawPayloadHash    string
	Rates             map[string]Decimal
}

// Quote returns a direct or inverse quote from a provider response without
// introducing floating-point arithmetic.
func (s FXQuoteSet) Quote(quoteCurrency string) (FXQuote, error) {
	quote, err := Currency(quoteCurrency)
	if err != nil {
		return FXQuote{}, err
	}
	if quote == s.BaseCurrency {
		return FXQuote{BaseCurrency: s.BaseCurrency, QuoteCurrency: quote, Rate: MustDecimal("1"), RateDate: s.RateDate, Source: s.Source, SourceReference: s.SourceReference, ProviderUpdatedAt: s.ProviderUpdatedAt, RawPayloadHash: s.RawPayloadHash}, nil
	}
	rate, ok := s.Rates[quote]
	if !ok || rate.Cmp(MustDecimal("0")) <= 0 {
		return FXQuote{}, fmt.Errorf("%w: %s/%s", ErrRateNotFound, s.BaseCurrency, quote)
	}
	return FXQuote{BaseCurrency: s.BaseCurrency, QuoteCurrency: quote, Rate: rate, RateDate: s.RateDate, Source: s.Source, SourceReference: s.SourceReference, ProviderUpdatedAt: s.ProviderUpdatedAt, RawPayloadHash: s.RawPayloadHash}, nil
}

type FXProvider interface {
	DailyRates(context.Context, string, time.Time) (FXQuoteSet, error)
}

type RateRepository interface {
	UpsertDailyRates(context.Context, FXQuoteSet) error
	RecordFetchRun(context.Context, FetchRun) error
	DailyRate(context.Context, string, string, time.Time, time.Duration) (FXQuote, error)
}
type FetchRun struct {
	RateDate                                   time.Time
	Source, Status, ResponseHash, ErrorMessage string
}

type Resolver struct {
	Repo   RateRepository
	MaxAge time.Duration
	Now    func() time.Time
}

func (r Resolver) Resolve(ctx context.Context, base, quote string, date time.Time) (FXQuote, error) {
	base, err := Currency(base)
	if err != nil {
		return FXQuote{}, err
	}
	quote, err = Currency(quote)
	if err != nil {
		return FXQuote{}, err
	}
	if base == quote {
		return FXQuote{BaseCurrency: base, QuoteCurrency: quote, Rate: MustDecimal("1"), RateDate: date, Source: "INTERNAL"}, nil
	}
	if r.Repo == nil {
		return FXQuote{}, ErrRateNotFound
	}
	if r.MaxAge <= 0 {
		r.MaxAge = 48 * time.Hour
	}
	return r.Repo.DailyRate(ctx, base, quote, date, r.MaxAge)
}

func CalculateBaseAmount(original, rate Decimal) (Decimal, error) {
	if original.Cmp(MustDecimal("0")) < 0 || rate.Cmp(MustDecimal("0")) <= 0 {
		return Decimal{}, ErrInvalidRate
	}
	return original.Mul(rate).Round(2), nil
}

// Share is the value of a part of an invoice: what the whole is worth, in proportion.
func Share(part, total, base Decimal) Decimal {
	if total.IsZero() {
		return part.Round(2)
	}
	return part.Mul(base).Div(total).Round(2)
}

type PaymentValuation struct{ CarryingBaseAmount, SettlementBaseAmount, RealizedDifference Decimal }

func CalculatePaymentValuation(allocated, invoiceRate, paymentRate Decimal) (PaymentValuation, error) {
	if allocated.Cmp(MustDecimal("0")) < 0 {
		return PaymentValuation{}, fmt.Errorf("allocated amount must not be negative")
	}
	carrying, err := CalculateBaseAmount(allocated, invoiceRate)
	if err != nil {
		return PaymentValuation{}, err
	}
	settlement, err := CalculateBaseAmount(allocated, paymentRate)
	if err != nil {
		return PaymentValuation{}, err
	}
	return PaymentValuation{carrying, settlement, settlement.Sub(carrying).Round(2)}, nil
}

// FXRateResolver finds the rate of a currency on a day.
type FXRateResolver interface {
	Resolve(ctx context.Context, base, currency string, day time.Time) (FXQuote, error)
}

// PaymentFXSourceKey names the journal of the exchange difference that a payment brought on an invoice, so that it is
// posted once.
func PaymentFXSourceKey(module string, paymentID, invoiceID int64) string {
	return module + "_PAYMENT_FX:" + strconv.FormatInt(paymentID, 10) + ":" + strconv.FormatInt(invoiceID, 10)
}
