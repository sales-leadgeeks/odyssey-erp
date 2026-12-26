package procurement

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// ContractService handles business logic for supplier contracts
type ContractService struct {
	repo *ContractRepository
}

// NewContractService creates a new contract service
func NewContractService(db *pgxpool.Pool) *ContractService {
	return &ContractService{
		repo: NewContractRepository(db),
	}
}

// CreateContractDraft creates a new draft supplier contract
func (s *ContractService) CreateContractDraft(ctx context.Context, input CreateContractInput) (*SupplierContract, error) {
	contractID, err := s.repo.CreateContract(ctx, input)
	if err != nil {
		return nil, err
	}

	// Fetch and return the created contract
	return s.repo.GetContract(ctx, input.CompanyID, contractID)
}

// ListContracts returns the company-scoped contract headers used by the
// procurement workbench. Price lines are intentionally loaded only when a
// single contract is requested.
func (s *ContractService) ListContracts(ctx context.Context, companyID, supplierID int64, status string, limit, offset int) ([]SupplierContract, error) {
	return s.repo.ListContracts(ctx, companyID, supplierID, status, limit, offset)
}

// ListPendingVariances returns unresolved PO contract exceptions for the
// current company.
func (s *ContractService) ListPendingVariances(ctx context.Context, companyID int64, limit, offset int) ([]POContractVariance, error) {
	return s.repo.ListPendingPOVariances(ctx, companyID, limit, offset)
}

// ApproveContract transitions contract to ACTIVE status
func (s *ContractService) ApproveContract(ctx context.Context, companyID, contractID int64, approvedBy int64) error {
	contract, err := s.repo.GetContract(ctx, companyID, contractID)
	if err != nil {
		return err
	}

	if contract.Status != ContractStatusApproval {
		return fmt.Errorf("can only approve contracts in APPROVAL status, current status: %s", contract.Status)
	}

	return s.repo.ApproveContract(ctx, companyID, contractID, approvedBy)
}

// RejectContract transitions contract back to DRAFT status
func (s *ContractService) RejectContract(ctx context.Context, companyID, contractID int64) error {
	contract, err := s.repo.GetContract(ctx, companyID, contractID)
	if err != nil {
		return err
	}

	if contract.Status != ContractStatusApproval {
		return fmt.Errorf("can only reject contracts in APPROVAL status, current status: %s", contract.Status)
	}

	return s.repo.UpdateContractStatus(ctx, companyID, contractID, ContractStatusApproval, ContractStatusDraft)
}

// TerminateContract transitions contract from ACTIVE to TERMINATED
func (s *ContractService) TerminateContract(ctx context.Context, companyID, contractID int64) error {
	contract, err := s.repo.GetContract(ctx, companyID, contractID)
	if err != nil {
		return err
	}

	if contract.Status != ContractStatusActive {
		return fmt.Errorf("can only terminate ACTIVE contracts, current status: %s", contract.Status)
	}

	return s.repo.TerminateContract(ctx, companyID, contractID)
}
