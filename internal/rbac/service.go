package rbac

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ErrNotFound indicates that the requested record does not exist.
var ErrNotFound = errors.New("rbac: not found")

var (
	ErrScopedRepositoryUnavailable = errors.New("rbac: scoped repository unavailable")
	ErrInvalidScope                = errors.New("rbac: invalid access scope")
	ErrInvalidEffectiveTime        = errors.New("rbac: effective time required")
	ErrInvalidAccessReviewDecision = errors.New("rbac: invalid access review decision")
	ErrAccessReviewClosed          = errors.New("rbac: access review already completed")
)

// Repository is the database-neutral RBAC persistence boundary.
type Repository interface {
	ListRoles(ctx context.Context) ([]Role, error)
	GetRole(ctx context.Context, id int64) (Role, error)
	CreateRole(ctx context.Context, name, description string) (Role, error)
	UpdateRole(ctx context.Context, id int64, name, description string) (Role, error)
	DeleteRole(ctx context.Context, id int64) (bool, error)
	ListPermissions(ctx context.Context) ([]Permission, error)
	EnsurePermission(ctx context.Context, name, description string) (Permission, error)
	ListRolePermissions(ctx context.Context, roleID int64) ([]Permission, error)
	AttachPermissionToRole(ctx context.Context, roleID, permissionID int64) error
	DetachPermissionFromRole(ctx context.Context, roleID, permissionID int64) error
	AssignRoleToUser(ctx context.Context, userID, roleID int64) error
	RemoveRoleFromUser(ctx context.Context, userID, roleID int64) error
	EffectivePermissions(ctx context.Context, userID int64) ([]string, error)
}

// ScopedRepository is the tenant-safe extension of Repository. It is kept
// separate so existing repository fakes and global callers remain compatible.
type ScopedRepository interface {
	Repository
	ListScopedRoleAssignments(ctx context.Context, companyID, userID int64) ([]ScopedRoleAssignment, error)
	EffectivePermissionsInScope(ctx context.Context, userID int64, scope AccessScope, at time.Time) ([]string, error)
	GetAccessReview(ctx context.Context, companyID, reviewID int64) (AccessReview, error)
	ListOpenAccessReviews(ctx context.Context, companyID int64) ([]AccessReview, error)
}

// Service orchestrates RBAC operations and validation.
type Service struct {
	repo       Repository
	scopedRepo ScopedRepository
}

func NewService(repo Repository) *Service {
	scopedRepo, _ := repo.(ScopedRepository)
	return &Service{repo: repo, scopedRepo: scopedRepo}
}

func (s *Service) ListRoles(ctx context.Context) ([]Role, error) {
	return s.repo.ListRoles(ctx)
}

func (s *Service) GetRole(ctx context.Context, id int64) (Role, error) {
	return s.repo.GetRole(ctx, id)
}

func (s *Service) CreateRole(ctx context.Context, name, description string) (Role, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Role{}, errors.New("rbac: role name required")
	}
	return s.repo.CreateRole(ctx, name, strings.TrimSpace(description))
}

func (s *Service) UpdateRole(ctx context.Context, id int64, name, description string) (Role, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Role{}, errors.New("rbac: role name required")
	}
	return s.repo.UpdateRole(ctx, id, name, strings.TrimSpace(description))
}

func (s *Service) DeleteRole(ctx context.Context, id int64) error {
	deleted, err := s.repo.DeleteRole(ctx, id)
	if err != nil {
		return err
	}
	if !deleted {
		return ErrNotFound
	}
	return nil
}

func (s *Service) ListPermissions(ctx context.Context) ([]Permission, error) {
	return s.repo.ListPermissions(ctx)
}

// ListRolePermissions returns the permissions attached to a role.
func (s *Service) ListRolePermissions(ctx context.Context, roleID int64) ([]Permission, error) {
	return s.repo.ListRolePermissions(ctx, roleID)
}

func (s *Service) EnsurePermission(ctx context.Context, name, description string) (Permission, error) {
	return s.repo.EnsurePermission(ctx, strings.TrimSpace(name), strings.TrimSpace(description))
}

func (s *Service) SetRolePermissions(ctx context.Context, roleID int64, permissionIDs []int64) error {
	perms, err := s.repo.ListRolePermissions(ctx, roleID)
	if err != nil {
		return err
	}
	existing := make(map[int64]struct{}, len(perms))
	for _, permission := range perms {
		existing[permission.ID] = struct{}{}
	}
	keep := make(map[int64]struct{}, len(permissionIDs))
	for _, id := range permissionIDs {
		keep[id] = struct{}{}
		if _, ok := existing[id]; !ok {
			if err := s.repo.AttachPermissionToRole(ctx, roleID, id); err != nil {
				return err
			}
		}
	}
	for id := range existing {
		if _, ok := keep[id]; !ok {
			if err := s.repo.DetachPermissionFromRole(ctx, roleID, id); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) AssignRole(ctx context.Context, userID, roleID int64) error {
	return s.repo.AssignRoleToUser(ctx, userID, roleID)
}

func (s *Service) RemoveRole(ctx context.Context, userID, roleID int64) error {
	return s.repo.RemoveRoleFromUser(ctx, userID, roleID)
}

// EffectivePermissions returns the permissions of a user.
//
// On a route marked with ScopedRoute they are the ones held in the company the
// request works in, so that a handler asking for them directly gets the same
// answer as the route's own guard.
func (s *Service) EffectivePermissions(ctx context.Context, userID int64) ([]string, error) {
	if isScopedRoute(ctx) {
		identity, ok := shared.IdentityFromContext(ctx)
		if !ok {
			return nil, nil // no company, so no permission in one
		}
		scope, ok := scopeFromContext(ctx, identity.CompanyID)
		if !ok {
			return nil, nil
		}
		return s.EffectivePermissionsInScope(ctx, userID, scope, time.Now().UTC())
	}
	return s.repo.EffectivePermissions(ctx, userID)
}

// ListRoleAssignmentsInCompany never returns assignments from another company.
func (s *Service) ListRoleAssignmentsInCompany(ctx context.Context, companyID, userID int64) ([]ScopedRoleAssignment, error) {
	if err := validatePositive("company", companyID); err != nil {
		return nil, err
	}
	if err := validatePositive("user", userID); err != nil {
		return nil, err
	}
	if s.scopedRepo == nil {
		return nil, ErrScopedRepositoryUnavailable
	}
	return s.scopedRepo.ListScopedRoleAssignments(ctx, companyID, userID)
}

// EffectivePermissionsInScope evaluates only active scoped assignments. The
// interval is [valid_from, valid_to), and a company-level lookup excludes
// branch-only assignments. Legacy global permissions remain on EffectivePermissions.
func (s *Service) EffectivePermissionsInScope(ctx context.Context, userID int64, scope AccessScope, at time.Time) ([]string, error) {
	if err := validatePositive("user", userID); err != nil {
		return nil, err
	}
	if err := validateScope(scope); err != nil {
		return nil, err
	}
	if at.IsZero() {
		return nil, ErrInvalidEffectiveTime
	}
	if s.scopedRepo == nil {
		return nil, ErrScopedRepositoryUnavailable
	}
	return s.scopedRepo.EffectivePermissionsInScope(ctx, userID, scope, at.UTC())
}

func (s *Service) GetAccessReview(ctx context.Context, companyID, reviewID int64) (AccessReview, error) {
	if err := validatePositive("company", companyID); err != nil {
		return AccessReview{}, err
	}
	if err := validatePositive("review", reviewID); err != nil {
		return AccessReview{}, err
	}
	if s.scopedRepo == nil {
		return AccessReview{}, ErrScopedRepositoryUnavailable
	}
	return s.scopedRepo.GetAccessReview(ctx, companyID, reviewID)
}

func (s *Service) ListOpenAccessReviews(ctx context.Context, companyID int64) ([]AccessReview, error) {
	if err := validatePositive("company", companyID); err != nil {
		return nil, err
	}
	if s.scopedRepo == nil {
		return nil, ErrScopedRepositoryUnavailable
	}
	return s.scopedRepo.ListOpenAccessReviews(ctx, companyID)
}

func validateScope(scope AccessScope) error {
	if err := validatePositive("company", scope.CompanyID); err != nil {
		return ErrInvalidScope
	}
	if err := validateBranch(scope.BranchID); err != nil {
		return ErrInvalidScope
	}
	return nil
}

func validateBranch(branchID *int64) error {
	if branchID != nil && *branchID <= 0 {
		return ErrInvalidScope
	}
	return nil
}

func validatePositive(name string, value int64) error {
	if value <= 0 {
		return fmt.Errorf("rbac: %s id must be positive", name)
	}
	return nil
}
