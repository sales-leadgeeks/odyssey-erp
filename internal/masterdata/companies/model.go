package companies

import (
	"time"
)

// Company represents a company entity
type Company struct {
	ID      int64  `json:"id"`
	Code    string `json:"code"`
	Name    string `json:"name"`
	Address string `json:"address"`
	TaxID   string `json:"tax_id"`
	// Currency is that of the books, chosen when the company is made. Empty is IDR.
	Currency string `json:"base_currency"`
	// ARReminderDays is the number of days between overdue reminders for one
	// customer invoice. Zero sends none.
	ARReminderDays int `json:"ar_reminder_days"`
	// RefuseExpiredLots sells nothing out of a lot that has expired. Without it there is a warning.
	RefuseExpiredLots bool `json:"refuse_expired_lots"`
	// ExpiryNoticeDays is how long before lots expire those who manage the stock get a notice. Zero sends none.
	ExpiryNoticeDays int `json:"expiry_notice_days"`
	// FiscalYearStart is the month, 1 to 12, in which the fiscal year starts. Zero
	// leaves it as it is, January for a new company.
	FiscalYearStart int       `json:"fiscal_year_start"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}
