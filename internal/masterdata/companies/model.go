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
	// ARReminderDays is the number of days between overdue reminders for one
	// customer invoice. Zero sends none.
	ARReminderDays int `json:"ar_reminder_days"`
	// FiscalYearStart is the month, 1 to 12, in which the fiscal year starts. Zero
	// leaves it as it is, January for a new company.
	FiscalYearStart int       `json:"fiscal_year_start"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}
