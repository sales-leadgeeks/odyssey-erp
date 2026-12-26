package companies

import (
	"strings"

	"golang.org/x/text/currency"

	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

func (s *Service) validate(c Company) error {
	bad := internalShared.NewValidationError
	if c.Currency != "" {
		if _, err := currency.ParseISO(c.Currency); err != nil {
			return bad("currency", "Mata uang ditulis dengan kode tiga huruf, seperti IDR / A currency is written with its code of three letters, such as IDR")
		}
	}
	switch {
	case strings.TrimSpace(c.Code) == "":
		return bad("code", "Isi kode perusahaan / Enter the code of the company")
	case strings.TrimSpace(c.Name) == "":
		return bad("name", "Isi nama perusahaan / Enter the name of the company")
	case c.ARReminderDays < 0 || c.ARReminderDays > 365:
		return bad("ar_reminder_days", "Pengingat piutang setiap 1 sampai 365 hari, atau kosong / Overdue reminders every 1 to 365 days, or empty")
	case c.ExpiryNoticeDays < 0 || c.ExpiryNoticeDays > 365:
		return bad("expiry_notice_days", "Pemberitahuan lot 1 sampai 365 hari sebelumnya, atau kosong / A notice 1 to 365 days before lots expire, or empty")
	case c.FiscalYearStart < 0 || c.FiscalYearStart > 12:
		return bad("fiscal_year_start", "Tahun buku mulai pada bulan 1 sampai 12 / The fiscal year starts in a month from 1 to 12")
	}
	return nil
}
