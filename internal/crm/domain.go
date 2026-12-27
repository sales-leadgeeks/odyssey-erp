package crm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

var (
	ErrInvalidInput     = errors.New("crm: invalid input")
	ErrNotFound         = errors.New("crm: record not found")
	ErrForbidden        = errors.New("crm: record not visible")
	ErrInvalidStage     = errors.New("crm: invalid stage transition")
	ErrDuplicateContact = errors.New("crm: contact email already exists")
	ErrNotWon           = errors.New("crm: opportunity must be won before conversion")
	// ErrNotNew: only a lead that nobody has qualified or given up can be changed.
	ErrNotNew = errors.New("crm: the lead is not new any more")
	// ErrOwner refuses to give a record to somebody who does not work in the company.
	ErrOwner = errors.New("crm: the owner does not work in the company")
)

func init() {
	for err, message := range map[error]string{
		ErrInvalidInput:     "Isian belum lengkap atau tidak masuk akal / Something is missing or makes no sense",
		ErrNotFound:         "Data ini tidak ada, atau bukan milik Anda / This record does not exist, or is not yours",
		ErrForbidden:        "Ini milik orang lain / This belongs to somebody else",
		ErrInvalidStage:     "Tahap hanya dapat maju, dan peluang yang sudah selesai tidak berubah lagi / Stages only go forward, and an opportunity that is closed does not change any more",
		ErrDuplicateContact: "Sudah ada kontak dengan email ini. Pakai kontak itu, atau perbaiki emailnya / There is a contact with this email already. Use that contact, or correct the email",
		ErrNotWon:           "Hanya peluang yang dimenangkan dapat menjadi pelanggan / Only an opportunity that was won becomes a customer",
		ErrNotNew:           "Prospek ini sudah diproses / This lead was dealt with already",
		ErrOwner:            "Pilih orang yang bekerja di perusahaan ini / Choose somebody who works in this company",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

type Scope struct {
	CompanyID, UserID int64
	ViewAll           bool
}
type Stage struct {
	ID, CompanyID         int64
	Name, Type            string
	Position, Probability int
}
type Lead struct {
	ID, CompanyID, OwnerID, CreatedBy                       int64
	Source, Name, Organization, Email, Phone, Status, Notes string
	CustomerID, ContactID                                   *int64
	CreatedAt, UpdatedAt                                    time.Time
	OwnerName                                               string
}

// Contact is a person of a customer or a lead. Their email is unique in a company.
type Contact struct {
	ID, CompanyID             int64
	CustomerID, LeadID        *int64
	Name, Email, Phone, Title string
	Customer                  string
	CreatedAt                 time.Time
}
type Opportunity struct {
	ID, CompanyID, OwnerID, StageID, CreatedBy int64
	LeadID, ContactID, CustomerID, QuotationID *int64
	Name, Source, Status, Reason               string
	ExpectedValue                              float64
	CloseDate                                  *time.Time
	StageName, OwnerName                       string
	CreatedAt, UpdatedAt                       time.Time
}
type Activity struct {
	ID, CompanyID, OwnerID, CreatedBy, EscalationRecipientID    int64
	LeadID, OpportunityID, ContactID                            *int64
	Type, Subject, Body                                         string
	DueAt, CompletedAt, ReminderAt, ReminderSentAt, EscalatedAt *time.Time
	CreatedAt                                                   time.Time
}
type Event struct {
	ID                    int64
	EntityType, EventType string
	EntityID, ActorID     int64
	Details               string
	CreatedAt             time.Time
}

// Note is what the history says about an event besides what happened.
func (e Event) Note() string {
	var details struct{ Stage, Reason string }
	if json.Unmarshal([]byte(e.Details), &details) != nil {
		return ""
	}
	return strings.Trim(details.Stage+" · "+details.Reason, " ·")
}

type Pipeline struct {
	Stages        []Stage
	Opportunities []Opportunity
	Leads         []Lead
}
type WinLoss struct {
	WonCount, LostCount int64
	WonValue, LostValue float64
	Reasons             []ReasonTotal
}
type ReasonTotal struct {
	Reason string
	Count  int64
	Value  float64
}

type CreateLeadInput struct {
	CompanyID, OwnerID, CreatedBy                   int64
	Source, Name, Organization, Email, Phone, Notes string
}

// LeadChange is what the owner of a new lead corrects.
type LeadChange struct {
	Source, Name, Organization, Email, Phone, Notes string
}

// OpportunityChange is what the owner of an open opportunity corrects.
type OpportunityChange struct {
	Name          string
	ExpectedValue float64
	CloseDate     *time.Time
}
type QualifyInput struct {
	LeadID, ActorID int64
	UseContact      bool // the contact with the email of the lead, if there is one
	OpportunityName string
	ExpectedValue   float64
	CloseDate       *time.Time
}
type ActivityInput struct {
	CompanyID, OwnerID, CreatedBy    int64
	LeadID, OpportunityID, ContactID *int64
	Type, Subject, Body              string
	DueAt, ReminderAt                *time.Time
}
type ConvertInput struct {
	OpportunityID, ActorID, ExistingCustomerID int64
	CustomerName, Country                      string
	QuoteDate, ValidUntil                      time.Time
	Currency                                   string
	Lines                                      []quotations.CreateQuotationLineReq
	MayPrice                                   bool // may type prices
}
type Conversion struct {
	CustomerID, QuotationID int64
	Existing                bool
}

type Store interface {
	Stages(context.Context, Scope) ([]Stage, error)
	Pipeline(context.Context, Scope) (Pipeline, error)
	CreateLead(context.Context, CreateLeadInput) (Lead, error)
	Lead(context.Context, Scope, int64) (Lead, error)
	Qualify(context.Context, Scope, QualifyInput) (Opportunity, error)
	Opportunity(context.Context, Scope, int64) (Opportunity, error)
	Move(context.Context, Scope, int64, Stage, string, int64) (Opportunity, error)
	AddActivity(context.Context, Scope, ActivityInput) (Activity, error)
	CompleteActivity(context.Context, Scope, int64, int64, time.Time) error
	Timeline(context.Context, Scope, string, int64) ([]Activity, []Event, error)
	Reassign(context.Context, Scope, string, int64, int64, int64) error
	DueActivities(context.Context, time.Time, int) ([]Activity, error)
	MarkReminder(ctx context.Context, companyID, id int64, escalated bool, at time.Time) error
	CustomerByEmail(context.Context, int64, string) (int64, error)
	// CustomerOfContact returns 0 for a contact without a customer.
	CustomerOfContact(ctx context.Context, companyID, contactID int64) (int64, error)
	LinkConversion(context.Context, Scope, int64, int64, int64, int64) error
	WinLoss(context.Context, Scope) (WinLoss, error)
	RetryReminder(ctx context.Context, companyID, id int64, at time.Time) error
	ChangeLead(ctx context.Context, scope Scope, id int64, change LeadChange) error
	SetLeadStatus(ctx context.Context, scope Scope, id int64, from, to, reason string) error
	ChangeOpportunity(ctx context.Context, scope Scope, id int64, change OpportunityChange) error
	Contacts(ctx context.Context, scope Scope, search string, limit, offset int) ([]Contact, error)
	Contact(ctx context.Context, scope Scope, id int64) (Contact, []Opportunity, error)
	SaveContact(ctx context.Context, scope Scope, contact Contact) (int64, error)
}

type CustomerGateway interface {
	Create(context.Context, customers.CreateCustomerRequest, int64) (*customers.Customer, error)
	Get(ctx context.Context, companyID, id int64) (*customers.Customer, error)
	GetByCode(context.Context, int64, string) (*customers.Customer, error)
}
type QuotationGateway interface {
	Create(context.Context, quotations.CreateQuotationRequest, int64) (*quotations.Quotation, error)
	CheckPrices(context.Context, quotations.CreateQuotationRequest) error
	GetByCRMOpportunity(ctx context.Context, companyID, opportunityID int64) (*quotations.Quotation, error)
}
type Notifier interface {
	Reminder(context.Context, Activity, bool) error
	Reassigned(context.Context, int64, string, int64) error
}
