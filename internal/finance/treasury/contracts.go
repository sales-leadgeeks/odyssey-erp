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
	Holder             string     `json:"holder"` // the supplier, if it is empty
	Note               string     `json:"note,omitempty"`
	HoldPayments       bool       `json:"hold_payments"`
	CreatedBy          int64      `json:"created_by"`
	ApprovedBy         *int64     `json:"approved_by,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

type PaymentPolicy struct {
	// CalendarID is set when the bank takes payments on working days only. Holidays are those of the calendar.
	CalendarID     *int64      `json:"calendar_id,omitempty"`
	Holidays       []time.Time `json:"holidays,omitempty"`
	MaxBatchAmount Amount      `json:"max_batch_amount,omitempty"`
	MaxItemAmount  Amount      `json:"max_item_amount,omitempty"`
	// CutOffTime is counted from midnight where the business is.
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
	Note                string     `json:"note,omitempty"` // why it was sent back or cancelled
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

	// What the bank has to know, in the items of a batch.
	Supplier      string     `json:"supplier,omitempty"`
	Holder        string     `json:"holder,omitempty"`
	BankName      string     `json:"bank_name,omitempty"`
	RoutingNumber string     `json:"routing_number,omitempty"`
	AccountNumber string     `json:"account_number,omitempty"`
	Invoice       string     `json:"invoice,omitempty"`
	DueAt         *time.Time `json:"due_at,omitempty"`
	AddedBy       int64      `json:"added_by,omitempty"` // zero where nobody wrote it down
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
	Holder        string
	CreatedBy     int64
}

// SupplierBankAccountChange moves an account on from the state that was read. One that somebody has changed since, or
// that is closed, is not changed, ErrAccountChanged.
type SupplierBankAccountChange struct {
	Was                SupplierBankAccount
	VerificationStatus string
	HoldPayments       bool
	ApprovedBy         *int64
	EffectiveTo        *time.Time
	Note               string
	ActorID            int64
	Action             string // for the audit trail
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
	Note       *string // instead of the one it has
	ActorID    int64
	Action     string // for the audit trail, empty for steps that nobody takes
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
	ExportedFile     []byte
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
	ActorID       int64
}
