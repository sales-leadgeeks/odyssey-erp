package crm

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/quotations"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
)

type Service struct {
	store      Store
	customers  CustomerGateway
	quotations QuotationGateway
	notifier   Notifier
	now        func() time.Time
}

func NewService(store Store, customers CustomerGateway, quotations QuotationGateway, notifier Notifier) *Service {
	return &Service{store: store, customers: customers, quotations: quotations, notifier: notifier, now: time.Now}
}
func validScope(s Scope) bool { return s.CompanyID > 0 && s.UserID > 0 }
func (s *Service) Pipeline(ctx context.Context, scope Scope) (Pipeline, error) {
	if !validScope(scope) {
		return Pipeline{}, ErrInvalidInput
	}
	return s.store.Pipeline(ctx, scope)
}
func (s *Service) Stages(ctx context.Context, scope Scope) ([]Stage, error) {
	if !validScope(scope) {
		return nil, ErrInvalidInput
	}
	return s.store.Stages(ctx, scope)
}
func (s *Service) CreateLead(ctx context.Context, scope Scope, in CreateLeadInput) (Lead, error) {
	if !validScope(scope) || strings.TrimSpace(in.Name) == "" {
		return Lead{}, ErrInvalidInput
	}
	in.CompanyID = scope.CompanyID
	in.CreatedBy = scope.UserID
	if in.OwnerID == 0 {
		in.OwnerID = scope.UserID
	}
	if !scope.ViewAll && in.OwnerID != scope.UserID {
		return Lead{}, ErrForbidden
	}
	if in.Source == "" {
		in.Source = "OTHER"
	}
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	return s.store.CreateLead(ctx, in)
}

// ChangeLead corrects a lead that is still new.
func (s *Service) ChangeLead(ctx context.Context, scope Scope, id int64, change LeadChange) error {
	if change.Name = strings.TrimSpace(change.Name); !validScope(scope) || change.Name == "" {
		return ErrInvalidInput
	}
	if change.Source == "" {
		change.Source = "OTHER"
	}
	change.Email = strings.ToLower(strings.TrimSpace(change.Email))
	return s.store.ChangeLead(ctx, scope, id, change)
}

// Disqualify gives a lead up, with a reason.
func (s *Service) Disqualify(ctx context.Context, scope Scope, id int64, reason string) error {
	if reason = strings.TrimSpace(reason); !validScope(scope) || reason == "" {
		return ErrInvalidInput
	}
	return s.store.SetLeadStatus(ctx, scope, id, "NEW", "DISQUALIFIED", reason)
}

// Reopen takes a lead up again that was given up.
func (s *Service) Reopen(ctx context.Context, scope Scope, id int64) error {
	if !validScope(scope) {
		return ErrInvalidInput
	}
	return s.store.SetLeadStatus(ctx, scope, id, "DISQUALIFIED", "NEW", "")
}

// ChangeOpportunity corrects an opportunity that is still open.
func (s *Service) ChangeOpportunity(ctx context.Context, scope Scope, id int64, change OpportunityChange) error {
	if change.Name = strings.TrimSpace(change.Name); !validScope(scope) || change.Name == "" || change.ExpectedValue < 0 {
		return ErrInvalidInput
	}
	return s.store.ChangeOpportunity(ctx, scope, id, change)
}

// Contacts lists the people that somebody may see, by name.
func (s *Service) Contacts(ctx context.Context, scope Scope, search string, limit, offset int) ([]Contact, error) {
	if !validScope(scope) {
		return nil, ErrInvalidInput
	}
	return s.store.Contacts(ctx, scope, strings.TrimSpace(search), limit, offset)
}

// Contact returns somebody with their opportunities.
func (s *Service) Contact(ctx context.Context, scope Scope, id int64) (Contact, []Opportunity, error) {
	if !validScope(scope) || id <= 0 {
		return Contact{}, nil, ErrInvalidInput
	}
	return s.store.Contact(ctx, scope, id)
}

// SaveContact adds somebody, or corrects them if they have an id.
func (s *Service) SaveContact(ctx context.Context, scope Scope, contact Contact) (int64, error) {
	contact.Name, contact.Email = strings.TrimSpace(contact.Name), strings.ToLower(strings.TrimSpace(contact.Email))
	contact.Phone, contact.Title = strings.TrimSpace(contact.Phone), strings.TrimSpace(contact.Title)
	if !validScope(scope) || contact.Name == "" || contact.Email != "" && salesshared.Validate.Var(contact.Email, "email") != nil {
		return 0, ErrInvalidInput
	}
	return s.store.SaveContact(ctx, scope, contact)
}
func (s *Service) Lead(ctx context.Context, scope Scope, id int64) (Lead, []Activity, []Event, error) {
	if !validScope(scope) || id <= 0 {
		return Lead{}, nil, nil, ErrInvalidInput
	}
	lead, err := s.store.Lead(ctx, scope, id)
	if err != nil {
		return Lead{}, nil, nil, err
	}
	activities, events, err := s.store.Timeline(ctx, scope, "LEAD", id)
	return lead, activities, events, err
}
func (s *Service) Qualify(ctx context.Context, scope Scope, in QualifyInput) (Opportunity, error) {
	if !validScope(scope) || in.LeadID <= 0 || in.ExpectedValue < 0 {
		return Opportunity{}, ErrInvalidInput
	}
	in.ActorID = scope.UserID
	return s.store.Qualify(ctx, scope, in)
}
func (s *Service) Opportunity(ctx context.Context, scope Scope, id int64) (Opportunity, []Activity, []Event, error) {
	if !validScope(scope) || id <= 0 {
		return Opportunity{}, nil, nil, ErrInvalidInput
	}
	opp, err := s.store.Opportunity(ctx, scope, id)
	if err != nil {
		return Opportunity{}, nil, nil, err
	}
	activities, events, err := s.store.Timeline(ctx, scope, "OPPORTUNITY", id)
	return opp, activities, events, err
}
func (s *Service) Move(ctx context.Context, scope Scope, id, stageID int64, reason string) (Opportunity, error) {
	if !validScope(scope) || id <= 0 || stageID <= 0 {
		return Opportunity{}, ErrInvalidInput
	}
	opp, err := s.store.Opportunity(ctx, scope, id)
	if err != nil {
		return Opportunity{}, err
	}
	if opp.Status != "OPEN" {
		return Opportunity{}, ErrInvalidStage
	}
	stages, err := s.store.Stages(ctx, scope)
	if err != nil {
		return Opportunity{}, err
	}
	var current, target Stage
	for _, stage := range stages {
		if stage.ID == opp.StageID {
			current = stage
		}
		if stage.ID == stageID {
			target = stage
		}
	}
	if target.ID == 0 || current.ID == 0 {
		return Opportunity{}, ErrInvalidStage
	}
	if target.Type == "OPEN" && target.Position <= current.Position {
		return Opportunity{}, ErrInvalidStage
	}
	if target.Type == "LOST" && strings.TrimSpace(reason) == "" {
		return Opportunity{}, ErrInvalidInput
	}
	return s.store.Move(ctx, scope, id, target, strings.TrimSpace(reason), scope.UserID)
}

// ActivityTypes are the kinds of activities.
var ActivityTypes = []string{"CALL", "EMAIL", "MEETING", "TASK", "NOTE"}

func (s *Service) AddActivity(ctx context.Context, scope Scope, in ActivityInput) (Activity, error) {
	if !validScope(scope) || strings.TrimSpace(in.Subject) == "" || in.Type == "" || (in.LeadID == nil && in.OpportunityID == nil) {
		return Activity{}, ErrInvalidInput
	}
	if !slices.Contains(ActivityTypes, in.Type) || in.ReminderAt != nil && in.DueAt != nil && in.ReminderAt.After(*in.DueAt) {
		return Activity{}, ErrInvalidInput
	}
	in.CompanyID = scope.CompanyID
	in.CreatedBy = scope.UserID
	if in.OwnerID == 0 {
		in.OwnerID = scope.UserID
	}
	if !scope.ViewAll && in.OwnerID != scope.UserID {
		return Activity{}, ErrForbidden
	}
	if in.OpportunityID != nil {
		if _, err := s.store.Opportunity(ctx, scope, *in.OpportunityID); err != nil {
			return Activity{}, err
		}
	}
	if in.LeadID != nil {
		if _, err := s.store.Lead(ctx, scope, *in.LeadID); err != nil {
			return Activity{}, err
		}
	}
	return s.store.AddActivity(ctx, scope, in)
}
func (s *Service) CompleteActivity(ctx context.Context, scope Scope, id int64) error {
	if !validScope(scope) || id <= 0 {
		return ErrInvalidInput
	}
	return s.store.CompleteActivity(ctx, scope, id, scope.UserID, s.now())
}
func (s *Service) Reassign(ctx context.Context, scope Scope, entity string, id, ownerID int64) error {
	if !validScope(scope) || !scope.ViewAll || id <= 0 || ownerID <= 0 {
		return ErrForbidden
	}
	if err := s.store.Reassign(ctx, scope, entity, id, ownerID, scope.UserID); err != nil {
		return err
	}
	if s.notifier != nil {
		return s.notifier.Reassigned(ctx, ownerID, entity, id)
	}
	return nil
}

func (s *Service) Convert(ctx context.Context, scope Scope, in ConvertInput) (Conversion, error) {
	if !validScope(scope) || in.OpportunityID <= 0 {
		return Conversion{}, ErrInvalidInput
	}
	opp, err := s.store.Opportunity(ctx, scope, in.OpportunityID)
	if err != nil {
		return Conversion{}, err
	}
	if opp.Status != "WON" {
		return Conversion{}, ErrNotWon
	}
	if opp.CustomerID != nil && opp.QuotationID != nil {
		return Conversion{CustomerID: *opp.CustomerID, QuotationID: *opp.QuotationID, Existing: true}, nil
	}
	if opp.CustomerID != nil && len(in.Lines) == 0 {
		return Conversion{CustomerID: *opp.CustomerID, Existing: true}, nil
	}
	quoteDate := in.QuoteDate
	if quoteDate.IsZero() {
		quoteDate = s.now()
	}
	validUntil := in.ValidUntil
	if validUntil.IsZero() {
		validUntil = quoteDate.AddDate(0, 0, 30)
	}
	// What the quotation would refuse is refused before a customer is made for it.
	if len(in.Lines) > 0 {
		if err := quotations.CheckDates(quoteDate, validUntil); err != nil {
			return Conversion{}, err
		}
	}
	customerID := in.ExistingCustomerID
	if opp.CustomerID != nil {
		customerID = *opp.CustomerID
	}
	if customerID == 0 && strings.TrimSpace(in.CustomerName) == "" { // who types a name wants a new one
		if customerID, err = s.KnownCustomer(ctx, scope, opp); err != nil {
			return Conversion{}, err
		}
	}
	if customerID != 0 && opp.CustomerID == nil {
		if s.customers == nil {
			return Conversion{}, ErrInvalidInput
		}
		customer, lookupErr := s.customers.Get(ctx, scope.CompanyID, customerID)
		if lookupErr != nil || customer.CompanyID != scope.CompanyID {
			return Conversion{}, ErrInvalidInput
		}
	}
	currency := cmp.Or(in.Currency, "IDR")
	if len(in.Lines) > 0 && s.quotations != nil && opp.QuotationID == nil {
		if err := s.quotations.CheckPrices(ctx, quotations.CreateQuotationRequest{CompanyID: scope.CompanyID, CustomerID: customerID, QuoteDate: quoteDate, Currency: currency, Lines: in.Lines, MayPrice: in.MayPrice}); err != nil {
			return Conversion{}, err
		}
	}
	if customerID == 0 {
		if s.customers == nil || opp.LeadID == nil {
			return Conversion{}, ErrInvalidInput
		}
		lead, leadErr := s.store.Lead(ctx, scope, *opp.LeadID)
		if leadErr != nil {
			return Conversion{}, leadErr
		}
		code := fmt.Sprintf("CRM-L%06d", lead.ID)
		if existing, getErr := s.customers.GetByCode(ctx, scope.CompanyID, code); getErr == nil {
			customerID = existing.ID
		} else if errors.Is(getErr, customers.ErrNotFound) {
			name := strings.TrimSpace(in.CustomerName)
			if name == "" {
				name = lead.Organization
			}
			if name == "" {
				name = lead.Name
			}
			country := in.Country
			if country == "" {
				country = "ID"
			}
			// Lead capture does not validate the email; the customer request
			// does, so an address it would refuse is left off the customer.
			email := lead.Email
			if salesshared.Validate.Var(email, "email") != nil {
				email = ""
			}
			phone := lead.Phone
			created, createErr := s.customers.Create(ctx, customers.CreateCustomerRequest{Code: code, Name: name, CompanyID: scope.CompanyID, Email: stringPtr(email), Phone: stringPtr(phone), Country: country}, scope.UserID)
			if createErr != nil {
				return Conversion{}, createErr
			}
			customerID = created.ID
		} else {
			return Conversion{}, getErr
		}
	}
	if opp.QuotationID != nil {
		if err = s.store.LinkConversion(ctx, scope, opp.ID, customerID, *opp.QuotationID, scope.UserID); err != nil {
			return Conversion{}, err
		}
		return Conversion{CustomerID: customerID, QuotationID: *opp.QuotationID, Existing: true}, nil
	}
	if len(in.Lines) == 0 {
		if err = s.store.LinkConversion(ctx, scope, opp.ID, customerID, 0, scope.UserID); err != nil {
			return Conversion{}, err
		}
		return Conversion{CustomerID: customerID}, nil
	}
	if s.quotations == nil {
		return Conversion{}, ErrInvalidInput
	}
	note := fmt.Sprintf("CRM opportunity #%d", opp.ID)
	quote, err := s.quotations.Create(ctx, quotations.CreateQuotationRequest{CompanyID: scope.CompanyID, CustomerID: customerID, CRMOpportunityID: &opp.ID, QuoteDate: quoteDate, ValidUntil: validUntil, Currency: currency, Notes: &note, Lines: in.Lines, MayPrice: in.MayPrice}, scope.UserID)
	if err != nil {
		return Conversion{CustomerID: customerID}, err
	}
	if err = s.store.LinkConversion(ctx, scope, opp.ID, customerID, quote.ID, scope.UserID); err != nil {
		return Conversion{CustomerID: customerID}, err
	}
	return Conversion{CustomerID: customerID, QuotationID: quote.ID}, nil
}

// KnownCustomer returns the customer that an opportunity comes from already: the one its contact belongs
// to, or the one with the email of its lead. It is 0 if there is none.
func (s *Service) KnownCustomer(ctx context.Context, scope Scope, opp Opportunity) (int64, error) {
	if opp.ContactID != nil {
		customer, err := s.store.CustomerOfContact(ctx, scope.CompanyID, *opp.ContactID)
		if err != nil || customer != 0 {
			return customer, err
		}
	}
	if opp.LeadID == nil {
		return 0, nil
	}
	lead, err := s.store.Lead(ctx, scope, *opp.LeadID)
	if errors.Is(err, ErrNotFound) || err == nil && lead.Email == "" {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	customer, err := s.store.CustomerByEmail(ctx, scope.CompanyID, lead.Email)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	return customer, err
}

func stringPtr(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return &v
}
func (s *Service) WinLoss(ctx context.Context, scope Scope) (WinLoss, error) {
	if !validScope(scope) {
		return WinLoss{}, ErrInvalidInput
	}
	return s.store.WinLoss(ctx, scope)
}

// retryReminder is how long a reminder waits that could not be sent.
const retryReminder = 15 * time.Minute

// DispatchReminders reminds of what is due, and tells the manager of what is late. One that fails is tried
// again later, so that it does not take the place of others.
func (s *Service) DispatchReminders(ctx context.Context, limit int) error {
	if limit <= 0 {
		limit = 100
	}
	now := s.now()
	items, err := s.store.DueActivities(ctx, now, limit)
	if err != nil {
		return err
	}
	var failures []error
	for _, activity := range items {
		late := activity.DueAt != nil && activity.DueAt.Before(now) && activity.EscalatedAt == nil
		var err error
		if s.notifier != nil {
			err = s.notifier.Reminder(ctx, activity, late)
		}
		if err == nil {
			err = s.store.MarkReminder(ctx, activity.CompanyID, activity.ID, late, now)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("activity %d: %w", activity.ID, err), s.store.RetryReminder(ctx, activity.CompanyID, activity.ID, now.Add(retryReminder)))
		}
	}
	return errors.Join(failures...)
}
