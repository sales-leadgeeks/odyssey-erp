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
	// ErrCompanyRequired indicates an entry that does not say whose it is, or a line of
	// another company.
	ErrCompanyRequired = errors.New("accounting: journal entry needs one company")
	// ErrForeignAccount indicates a line on an account that the company does not have.
	ErrForeignAccount = errors.New("accounting: account of another company")
	// ErrInvalidSource indicates the entry's source module does not allow the operation.
	ErrInvalidSource = errors.New("accounting: operation not allowed for this journal source")
)

func init() {
	for err, message := range map[error]string{
		ErrUnbalanced:      "Debit dan kredit tidak sama / Debit and credit are not equal",
		ErrTooFewLines:     "Jurnal perlu paling sedikit dua baris / A journal needs at least two lines",
		ErrInvalidPeriod:   "Tidak ada periode akuntansi yang terbuka untuk tanggal ini / No accounting period is open for this date",
		ErrPeriodLocked:    "Periode akuntansi untuk tanggal ini sudah ditutup / The accounting period of this date is closed",
		ErrDateOutOfRange:  "The date is outside its accounting period.",
		ErrCompanyRequired: "Dokumen ini tidak menyebut satu perusahaan, jadi tidak dapat dijurnal / This document does not lead to one company, so it cannot be posted",
		ErrForeignAccount:  "Salah satu akun jurnal ini milik perusahaan lain. Pemetaan akun memerlukan akun yang dipakai semua perusahaan / An account of this journal belongs to another company. The account mapping needs accounts that every company uses",
		ErrMappingNotFound: "An account for this posting is not set up yet. Ask your accountant to complete the account mapping, then try again.",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}
