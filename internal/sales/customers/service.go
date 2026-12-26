package customers

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgconn"

	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

type Service struct {
	repo Repository
}

func NewService(repo Repository) *Service {
	return &Service{repo: repo}
}

// Create creates an active customer of req.CompanyID. The request must pass
// its field tags (a *shared.ValidationError otherwise) and the code must be
// unused in the company (ErrAlreadyExists).
func (s *Service) Create(ctx context.Context, req CreateCustomerRequest, createdBy int64) (*Customer, error) {
	if err := salesshared.Struct(req); err != nil {
		return nil, err
	}
	// Check if code already exists
	existing, err := s.repo.GetByCode(ctx, req.CompanyID, req.Code)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf("check existing customer: %w", err)
	}
	if existing != nil {
		return nil, fmt.Errorf("%w: customer code already exists", ErrAlreadyExists)
	}

	customer := Customer{
		Code:             req.Code,
		Name:             req.Name,
		CompanyID:        req.CompanyID,
		Email:            req.Email,
		Phone:            req.Phone,
		TaxID:            req.TaxID,
		CreditLimit:      req.CreditLimit,
		PaymentTermsDays: req.PaymentTermsDays,
		AddressLine1:     req.AddressLine1,
		AddressLine2:     req.AddressLine2,
		City:             req.City,
		State:            req.State,
		PostalCode:       req.PostalCode,
		Country:          req.Country,
		IsActive:         true,
		Notes:            req.Notes,
		CreatedBy:        createdBy,
	}

	var id int64
	err = s.repo.WithTx(ctx, func(ctx context.Context, repo Repository) error {
		var err error
		id, err = repo.Create(ctx, customer)
		return err
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == customerCodeConstraint {
			return nil, fmt.Errorf("%w: customer code already exists", ErrAlreadyExists)
		}
		return nil, fmt.Errorf("create customer: %w", err)
	}

	customer.ID = id
	return &customer, nil
}

// Update changes a customer of the company; a customer of another company
// (or a companyID <= 0) answers ErrNotFound.
func (s *Service) Update(ctx context.Context, companyID, id int64, req UpdateCustomerRequest) (*Customer, error) {
	if err := shared.StillAsSeen(ctx); err != nil {
		return nil, err
	}
	if err := salesshared.Struct(req); err != nil {
		return nil, err
	}
	existing, err := ForCompany(ctx, s.repo, companyID, id)
	if err != nil {
		return nil, fmt.Errorf("get customer: %w", err)
	}

	updates := make(map[string]interface{})
	if req.Name != nil {
		updates["name"] = *req.Name
	}
	if req.Email != nil {
		updates["email"] = *req.Email
	}
	if req.Phone != nil {
		updates["phone"] = *req.Phone
	}
	if req.TaxID != nil {
		updates["tax_id"] = *req.TaxID
	}
	if req.CreditLimit != nil {
		updates["credit_limit"] = *req.CreditLimit
	}
	if req.PaymentTermsDays != nil {
		updates["payment_terms_days"] = *req.PaymentTermsDays
	}
	if req.AddressLine1 != nil {
		updates["address_line1"] = *req.AddressLine1
	}
	if req.AddressLine2 != nil {
		updates["address_line2"] = *req.AddressLine2
	}
	if req.City != nil {
		updates["city"] = *req.City
	}
	if req.State != nil {
		updates["state"] = *req.State
	}
	if req.PostalCode != nil {
		updates["postal_code"] = *req.PostalCode
	}
	if req.Country != nil {
		updates["country"] = *req.Country
	}
	if req.IsActive != nil {
		updates["is_active"] = *req.IsActive
	}
	if req.Notes != nil {
		updates["notes"] = *req.Notes
	}

	if len(updates) == 0 {
		return existing, nil
	}

	err = s.repo.WithTx(ctx, func(ctx context.Context, repo Repository) error {
		return repo.Update(ctx, companyID, id, updates)
	})
	if err != nil {
		return nil, fmt.Errorf("update customer: %w", err)
	}

	return ForCompany(ctx, s.repo, companyID, id)
}

// Deactivate marks a customer of the company inactive; a customer of another
// company (or a companyID <= 0) answers ErrNotFound. It goes through the
// company-scoped Update.
func (s *Service) Deactivate(ctx context.Context, companyID, id int64) (*Customer, error) {
	return s.setActive(ctx, companyID, id, false)
}

// Reactivate marks a customer of the company active again; scoped as
// Deactivate.
func (s *Service) Reactivate(ctx context.Context, companyID, id int64) (*Customer, error) {
	return s.setActive(ctx, companyID, id, true)
}

func (s *Service) setActive(ctx context.Context, companyID, id int64, active bool) (*Customer, error) {
	return s.Update(ctx, companyID, id, UpdateCustomerRequest{IsActive: &active})
}

// Get returns a customer of the company; a customer of another company (or a
// companyID <= 0) answers ErrNotFound.
func (s *Service) Get(ctx context.Context, companyID, id int64) (*Customer, error) {
	return ForCompany(ctx, s.repo, companyID, id)
}

// ForCompany loads a customer through the company-scoped repository and
// hides one of another company: a customer whose company is not companyID,
// or a companyID <= 0 (a session without a company), answers ErrNotFound as
// an unknown id does (the delivery orderForCompany pattern). The quotation
// and order services use it to verify a document's customer.
func ForCompany(ctx context.Context, repo Repository, companyID, id int64) (*Customer, error) {
	if companyID <= 0 {
		return nil, ErrNotFound
	}
	c, err := repo.Get(ctx, companyID, id)
	if err != nil {
		return nil, err
	}
	if c.CompanyID != companyID {
		return nil, ErrNotFound
	}
	return c, nil
}

// Buying is ForCompany for a new document: a customer who is not active gets none (ErrInactive).
func Buying(ctx context.Context, repo Repository, companyID, id int64) (*Customer, error) {
	c, err := ForCompany(ctx, repo, companyID, id)
	if err == nil && !c.IsActive {
		return nil, ErrInactive
	}
	return c, err
}

func (s *Service) GetByCode(ctx context.Context, companyID int64, code string) (*Customer, error) {
	return s.repo.GetByCode(ctx, companyID, code)
}

func (s *Service) List(ctx context.Context, req ListCustomersRequest) ([]Customer, int, error) {
	return s.repo.List(ctx, req)
}

func (s *Service) GenerateCode(ctx context.Context, companyID int64) (string, error) {
	return s.repo.GenerateCode(ctx, companyID)
}
