package shared

import (
	"errors"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	// ErrUnbalanced indicates debit != credit.
	ErrUnbalanced = errors.New("accounting: journal lines must balance")
	// ErrTooFewLines indicates less than two lines.
	ErrTooFewLines = errors.New("accounting: journal requires at least two lines")
	// ErrInvalidPeriod indicates missing or locked period.
	ErrInvalidPeriod = errors.New("accounting: period is not open")
	// ErrSourceAlreadyLinked indicates idempotency conflict.
	ErrSourceAlreadyLinked = errors.New("accounting: source already linked")
	// ErrJournalNotFound indicates missing entry.
	ErrJournalNotFound = errors.New("accounting: journal entry not found")
	// ErrPeriodLocked indicates locked period.
	ErrPeriodLocked = errors.New("accounting: period locked")
	// ErrInvalidStatus indicates action can't proceed.
	ErrInvalidStatus = errors.New("accounting: invalid status transition")
	// ErrDateOutOfRange indicates journal date mismatch.
	ErrDateOutOfRange = errors.New("accounting: date outside period")
	// ErrMappingNotFound indicates account mapping missing.
	ErrMappingNotFound = errors.New("accounting: account mapping not found")
	// ErrSourceConflict indicates the source link already exists.
	ErrSourceConflict = errors.New("accounting: source link conflict")
	// ErrAlreadyReversed indicates the journal entry already has a reversal.
	ErrAlreadyReversed = errors.New("accounting: journal entry already reversed")
	// ErrConcurrentUpdate indicates a concurrent change won the race; retry.
	ErrConcurrentUpdate = errors.New("accounting: journal entry changed concurrently, retry")
	// ErrInvalidSource indicates the entry's source module does not allow the operation.
	ErrInvalidSource = errors.New("accounting: operation not allowed for this journal source")
)

func init() {
	for err, message := range map[error]string{
		ErrInvalidPeriod:   "No accounting period is open for this date. Nothing was saved.",
		ErrPeriodLocked:    "The accounting period of this date is closed. Nothing was saved.",
		ErrDateOutOfRange:  "The date is outside its accounting period. Nothing was saved.",
		ErrMappingNotFound: "An account for this posting is not set up yet. Nothing was saved; ask your accountant to complete the account mapping.",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}
