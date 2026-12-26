package treasury

import "time"

// SupplierBankAccount is the storage-neutral beneficiary account model.
type SupplierBankAccount struct {
	ID                 int64      `json:"id"`
	CompanyID          int64      `json:"company_id"`
	SupplierID         int64      `json:"supplier_id"`
	BankName           string     `json:"bank_name"`
	AccountNumber      string     `json:"account_number"`
	RoutingNumber      string     `json:"routing_number"`
	Currency           string     `json:"currency"`
	EffectiveFrom      time.Time  `json:"effective_from"`
	EffectiveTo        *time.Time `json:"effective_to,omitempty"`
	VerificationStatus string     `json:"verification_status"`
	EvidenceRef        string     `json:"evidence_ref"`
	HoldPayments       bool       `json:"hold_payments"`
	CreatedBy          int64      `json:"created_by"`
	ApprovedBy         *int64     `json:"approved_by,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

type PaymentPolicy struct {
	// CalendarID identifies the company-owned payment calendar selected by the
	// policy. Calendar date resolution remains an explicit scheduling concern;
	// keeping the reference here prevents a policy read from silently dropping
	// the configured calendar.
	CalendarID     *int64 `json:"calendar_id,omitempty"`
	MaxBatchAmount Amount `json:"max_batch_amount,omitempty"`
	MaxItemAmount  Amount `json:"max_item_amount,omitempty"`
	// CutOffTime is the number of elapsed hours since midnight represented by
	// the database TIME value. The company timezone is intentionally resolved
	// by the caller because this schema stores no timezone alongside the TIME.
	CutOffTime           *time.Duration `json:"cut_off_time,omitempty"`
	BankFormat           string         `json:"bank_format,omitempty"`
	RequiresMakerChecker bool           `json:"requires_maker_checker"`
}

type PaymentBatch struct {
	ID                  int64      `json:"id"`
	CompanyID           int64      `json:"company_id"`
	ReferenceCode       string     `json:"reference_code"`
	Status              string     `json:"status"`
	Currency            string     `json:"currency"`
	TotalAmount         Amount     `json:"total_amount"`
	RevisionNumber      int32      `json:"revision_number"`
	ProposedBy          int64      `json:"proposed_by"`
	ApprovedBy          *int64     `json:"approved_by,omitempty"`
	ApprovedAt          *time.Time `json:"approved_at,omitempty"`
	CreatedAt           time.Time  `json:"created_at"`
	UpdatedAt           time.Time  `json:"updated_at"`
	ExportedFileHash    string     `json:"exported_file_hash"`
	ExportedAt          *time.Time `json:"exported_at,omitempty"`
	ExportedBy          *int64     `json:"exported_by,omitempty"`
	SettledAt           *time.Time `json:"settled_at,omitempty"`
	SettledBy           *int64     `json:"settled_by,omitempty"`
	PaymentConnectionID *int64     `json:"payment_connection_id,omitempty"`
	SourceBankAccountID *int64     `json:"source_bank_account_id,omitempty"`
}

type PaymentBatchItem struct {
	ID            int64     `json:"id"`
	BatchID       int64     `json:"batch_id"`
	SupplierID    int64     `json:"supplier_id"`
	BankAccountID int64     `json:"bank_account_id"`
	Amount        Amount    `json:"amount"`
	APInvoiceID   *int64    `json:"ap_invoice_id,omitempty"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
}

type SupplierBankAccountCreate struct {
	CompanyID     int64
	SupplierID    int64
	BankName      string
	AccountNumber string
	RoutingNumber string
	Currency      string
	EffectiveFrom time.Time
	EffectiveTo   *time.Time
	EvidenceRef   string
	CreatedBy     int64
}

type SupplierBankAccountVerificationUpdate struct {
	CompanyID          int64
	ID                 int64
	VerificationStatus string
	HoldPayments       bool
	ApprovedBy         *int64
}

type SupplierBankAccountFilter struct {
	SupplierID int64
	CompanyID  int64
}

type PaymentBatchCreate struct {
	CompanyID           int64
	ReferenceCode       string
	Currency            string
	ProposedBy          int64
	PaymentConnectionID *int64
	SourceBankAccountID *int64
}

// PaymentBatchStatusUpdate moves a batch on from the status and revision that were read. A batch
// that somebody has changed since is not moved, ErrPaymentBatchRevisionConflict.
type PaymentBatchStatusUpdate struct {
	CompanyID  int64
	ID         int64
	Was        string
	Revision   int32
	Status     string
	ApprovedBy *int64
	ApprovedAt *time.Time
}

type PaymentBatchTotalUpdate struct {
	CompanyID   int64
	ID          int64
	TotalAmount Amount
}

type PaymentBatchExportUpdate struct {
	CompanyID        int64
	ID               int64
	ExportedFileHash string
	ExportedBy       *int64
	// ExpectedRevisionNumber is the revision observed during the export
	// validation read. The persistence adapter must compare-and-set this value
	// so a concurrent item edit cannot mark an older artifact as EXPORTED.
	ExpectedRevisionNumber int32
}

type PaymentBatchSettlementUpdate struct {
	CompanyID int64
	ID        int64
	SettledBy *int64
}

type PaymentBatchItemCreate struct {
	CompanyID     int64
	BatchID       int64
	SupplierID    int64
	BankAccountID int64
	Amount        Amount
	APInvoiceID   *int64
}
