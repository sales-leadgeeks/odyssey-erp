package shared

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"

	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Validate checks the `validate:` tags of the sales request DTOs. Field
// names in its errors are the json tag names ("lines[0].quantity").
var Validate = newValidator()

func newValidator() *validator.Validate {
	v := validator.New()
	v.RegisterTagNameFunc(func(f reflect.StructField) string {
		name := strings.SplitN(f.Tag.Get("json"), ",", 2)[0]
		if name == "-" || name == "" {
			return f.Name
		}
		return name
	})
	// finite rejects NaN and +/-Inf, which pass gt/gte/lte comparisons yet
	// cannot be stored (toDecimal turns them into 0).
	if err := v.RegisterValidation("finite", func(fl validator.FieldLevel) bool {
		f := fl.Field()
		return f.Kind() != reflect.Float32 && f.Kind() != reflect.Float64 || isFinite(f.Float())
	}); err != nil {
		panic(err)
	}
	return v
}

// Largest magnitudes the sales NUMERIC columns hold (migration 000011):
// quantity is NUMERIC(14,4); money (unit_price, credit_limit) is NUMERIC(18,2),
// capped at 15 digits so the float64 carries it exactly. The request DTO tags
// repeat these literals.
const (
	MaxQuantity = 9999999999.9999
	MaxAmount   = 999999999999999
)

func isFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// Struct validates req against its `validate:` tags. A violation is returned
// as a *shared.ValidationError (errors.Is shared.ErrValidation) whose message
// names every offending field and rule and never echoes the submitted value,
// so handlers can show it to the user as is (see UserMessage).
func Struct(req any) error {
	err := Validate.Struct(req)
	if err == nil {
		return nil
	}
	var fieldErrs validator.ValidationErrors
	if !errors.As(err, &fieldErrs) {
		return fmt.Errorf("validate request: %w", err)
	}
	msgs := make([]string, 0, len(fieldErrs))
	for _, fe := range fieldErrs {
		msgs = append(msgs, fieldName(fe)+" "+ruleMessage(fe))
	}
	return appshared.NewValidationError("", strings.Join(msgs, "; "))
}

// fieldName is the field path without the top-level struct name:
// "CreateQuotationRequest.lines[0].quantity" -> "lines[0].quantity".
func fieldName(fe validator.FieldError) string {
	ns := fe.Namespace()
	if i := strings.Index(ns, "."); i >= 0 {
		return ns[i+1:]
	}
	return fe.Field()
}

func ruleMessage(fe validator.FieldError) string {
	isCollection := fe.Kind() == reflect.Slice || fe.Kind() == reflect.Array || fe.Kind() == reflect.Map
	switch fe.Tag() {
	case "required":
		return "is required"
	case "gt":
		return "must be greater than " + fe.Param()
	case "gte":
		return "must be at least " + fe.Param()
	case "lt":
		return "must be less than " + fe.Param()
	case "lte":
		return "must be at most " + fe.Param()
	case "len":
		if fe.Kind() == reflect.String {
			return "must be exactly " + fe.Param() + " characters"
		}
		return "must have exactly " + fe.Param() + " items"
	case "min":
		if isCollection {
			return "must have at least " + fe.Param() + " " + plural(fe.Param(), "item")
		}
		if fe.Kind() == reflect.String {
			return "must be at least " + fe.Param() + " characters"
		}
		return "must be at least " + fe.Param()
	case "max":
		if isCollection {
			return "must have at most " + fe.Param() + " " + plural(fe.Param(), "item")
		}
		if fe.Kind() == reflect.String {
			return "must be at most " + fe.Param() + " characters"
		}
		return "must be at most " + fe.Param()
	case "email":
		return "must be a valid email address"
	case "finite":
		return "must be a finite number"
	default:
		return "is invalid"
	}
}

func plural(n, word string) string {
	if n == "1" {
		return word
	}
	return word + "s"
}

// UserMessage is the text a handler shows for err: the message of a
// *shared.ValidationError (written for users by Struct and the form
// parsers) or shared.UserSafeMessage for anything else.
func UserMessage(err error) string {
	var ve *appshared.ValidationError
	if errors.As(err, &ve) {
		return ve.Error()
	}
	return appshared.UserSafeMessage(err)
}

// LineIncomplete reports a form line whose fields were not all posted.
func LineIncomplete(line int) error {
	return appshared.NewValidationError("", fmt.Sprintf("line %d is incomplete", line))
}

// NoLines reports a document submitted without lines.
func NoLines() error {
	return appshared.NewValidationError("", "at least one line is required")
}

// ParseFormID parses a positive id posted in field on form line line (1-based).
func ParseFormID(field string, line int, raw string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v <= 0 {
		return 0, appshared.NewValidationError(fmt.Sprintf("line %d", line), field+" is not a valid id")
	}
	return v, nil
}

// ParseFormNumber parses a number posted in field on form line line
// (1-based). With blankZero a blank value means 0. NaN, infinities and
// values beyond what the column holds (MaxQuantity for quantity, MaxAmount
// otherwise) are rejected.
func ParseFormNumber(field string, line int, raw string, blankZero bool) (float64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" && blankZero {
		return 0, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || !isFinite(v) {
		return 0, appshared.NewValidationError(fmt.Sprintf("line %d", line), field+" is not a number")
	}
	if _, err := appshared.ParseMoneyText(raw); field == "unit_price" && errors.Is(err, appshared.ErrUnclearAmount) {
		return 0, appshared.NewValidationError(fmt.Sprintf("line %d", line), appshared.UserSafeMessage(err))
	}
	limit := float64(MaxAmount)
	if field == "quantity" {
		limit = MaxQuantity
	}
	if math.Abs(v) > limit {
		return 0, appshared.NewValidationError(fmt.Sprintf("line %d", line), field+" is too large")
	}
	return v, nil
}

// ParseHeaderID parses a positive id posted in a header field.
func ParseHeaderID(field, raw string) (int64, error) {
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || v <= 0 {
		return 0, appshared.NewValidationError(field, "is not a valid id")
	}
	return v, nil
}

// DateLayout is the form date layout (HTML date inputs).
const DateLayout = "2006-01-02"

// ParseHeaderDate parses a required date posted in a header field.
func ParseHeaderDate(field, raw string) (time.Time, error) {
	t, err := time.Parse(DateLayout, strings.TrimSpace(raw))
	if err != nil {
		return time.Time{}, appshared.NewValidationError(field, "must be a date (YYYY-MM-DD)")
	}
	return t, nil
}

// ParseOptionalDate parses an optional date header field: blank is nil, any
// other unparsable value is an error naming the field.
func ParseOptionalDate(field, raw string) (*time.Time, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	t, err := ParseHeaderDate(field, raw)
	if err != nil {
		return nil, err
	}
	return &t, nil
}
