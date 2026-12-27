package users

import (
	"context"
	"errors"
	"fmt"
	"net/mail"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// Password bounds. The floor matches cmd/bootstrap-admin; the ceiling is the
// bcrypt input limit (bytes, not characters): longer input is rejected instead
// of being silently truncated by bcrypt.
const (
	minPasswordChars = 12
	maxPasswordBytes = 72
	maxEmailBytes    = 254
	maxNameChars     = 200
)

// AuditActionCreate is the audit action written when a user is created.
const AuditActionCreate = "users.create"

var (
	// ErrInvalidInput is wrapped by *ValidationError.
	ErrInvalidInput = errors.New("users: invalid input")
	// ErrEmailTaken is returned when a user with the same email already exists.
	ErrEmailTaken = errors.New("users: email already registered")
	// ErrRoleNotFound is returned when the chosen role does not exist.
	ErrRoleNotFound = errors.New("users: role not found")
	// ErrRoleNotAssignable is returned when the chosen role carries a
	// permission the acting user does not hold (anti-escalation rule).
	ErrRoleNotAssignable = errors.New("users: role grants permissions the actor does not hold")
)

// ValidationError lists field-level problems with a CreateUserInput. Field
// keys are "name", "email", "password", "role_id", "company_id", "actor_id".
type ValidationError struct {
	Fields map[string]string
}

func (e *ValidationError) Error() string {
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+e.Fields[k])
	}
	return "users: invalid input: " + strings.Join(parts, "; ")
}

// Unwrap lets callers test with errors.Is(err, ErrInvalidInput).
func (e *ValidationError) Unwrap() error { return ErrInvalidInput }

// CreateUserInput is the data needed to provision a user from the web UI.
// CompanyID is the creator's active company; the new user gets access to that
// company only. ActorPermissions are what the form offered roles by; the transaction
// reads them again.
type CreateUserInput struct {
	Name             string
	Email            string
	Password         string
	RoleID           int64
	CompanyID        int64
	ActorID          int64
	ActorPermissions []string
	Reason           string // why duties that check each other may meet in this person
}

// RoleInfo is a role and the names of the permissions it grants.
type RoleInfo struct {
	ID          int64
	Name        string
	Permissions []string
}

// NewUserRecord is the row inserted for a new user.
type NewUserRecord struct {
	Email        string
	Name         string
	PasswordHash string
}

// CreateUserTx is the set of writes performed inside the create transaction.
type CreateUserTx interface {
	// Rights waits for other changes of access and returns the permissions that the
	// creator can pass on then.
	Rights(ctx context.Context, in CreateUserInput) ([]string, error)
	// GetRole returns the role with its permission names, or ErrRoleNotFound.
	GetRole(ctx context.Context, roleID int64) (RoleInfo, error)
	// InsertUser inserts an active user and returns its id, or ErrEmailTaken.
	InsertUser(ctx context.Context, rec NewUserRecord) (int64, error)
	// AssignRole writes the user_roles row read by permission evaluation.
	AssignRole(ctx context.Context, userID, roleID int64) error
	// GrantCompanyAccess writes one company-wide role assignment from now. Duties that check each other need the
	// reason of the input.
	GrantCompanyAccess(ctx context.Context, in CreateUserInput, userID, roleID int64) error
	// RecordAudit writes an audit row in the same transaction.
	RecordAudit(ctx context.Context, log shared.AuditLog) error
}

// RepositoryPort defines data access methods for users.
type RepositoryPort interface {
	// WithCreateTx runs fn in one database transaction; it commits when fn
	// returns nil and rolls back otherwise.
	WithCreateTx(ctx context.Context, fn func(ctx context.Context, tx CreateUserTx) error) error
}

// Service handles user business logic.
type Service struct {
	repo RepositoryPort
	// globalRoles holds normalized names of roles whose holders see every
	// company; they are never assignable through user creation.
	globalRoles roleNameSet
	now         func() time.Time
	hash        func(password []byte) ([]byte, error)
}

// roleNameSet is a set of normalized (trimmed, lower-cased) role names.
type roleNameSet map[string]struct{}

func newRoleNameSet(names []string) roleNameSet {
	set := make(roleNameSet, len(names))
	for _, n := range names {
		if n = strings.ToLower(strings.TrimSpace(n)); n != "" {
			set[n] = struct{}{}
		}
	}
	return set
}

func (s roleNameSet) has(name string) bool {
	_, ok := s[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// NewService builds Service instance. globalRoles are the configured
// RBAC_GLOBAL_ROLES names (matched case-insensitively); roles with those
// names are refused by CreateUser because they grant visibility of every
// company regardless of permissions.
func NewService(repo RepositoryPort, globalRoles ...string) *Service {
	return &Service{
		repo:        repo,
		globalRoles: newRoleNameSet(globalRoles),
		now:         time.Now,
		hash:        func(p []byte) ([]byte, error) { return bcrypt.GenerateFromPassword(p, bcrypt.DefaultCost) },
	}
}

// CreateUser validates the input, refuses roles that would escalate the
// actor's privileges, and in one transaction inserts the user, assigns the
// role, grants access to the actor's company only and writes an audit row.
// The password and its hash are never logged or audited.
func (s *Service) CreateUser(ctx context.Context, in CreateUserInput) (User, error) {
	name, email, err := validateCreateUser(in)
	if err != nil {
		return User{}, err
	}

	hash, err := s.hash([]byte(in.Password))
	if err != nil {
		return User{}, fmt.Errorf("hash password: %w", err)
	}

	var created User
	err = s.repo.WithCreateTx(ctx, func(ctx context.Context, tx CreateUserTx) error {
		rights, err := tx.Rights(ctx, in)
		if err != nil {
			return err
		}
		role, err := tx.GetRole(ctx, in.RoleID)
		if err != nil {
			if errors.Is(err, ErrRoleNotFound) {
				return ErrRoleNotFound
			}
			return fmt.Errorf("load role: %w", err)
		}
		if s.globalRoles.has(role.Name) || !canAssignRole(rights, role.Permissions) {
			return ErrRoleNotAssignable
		}

		userID, err := tx.InsertUser(ctx, NewUserRecord{Email: email, Name: name, PasswordHash: string(hash)})
		if err != nil {
			if errors.Is(err, ErrEmailTaken) {
				return ErrEmailTaken
			}
			return fmt.Errorf("insert user: %w", err)
		}
		if err := tx.AssignRole(ctx, userID, role.ID); err != nil {
			return fmt.Errorf("assign role: %w", err)
		}
		if err := tx.GrantCompanyAccess(ctx, in, userID, role.ID); err != nil {
			return fmt.Errorf("grant company access: %w", err)
		}
		if err := tx.RecordAudit(ctx, shared.AuditLog{
			ActorID:  in.ActorID,
			Action:   AuditActionCreate,
			Entity:   "user",
			EntityID: strconv.FormatInt(userID, 10),
			Meta: map[string]any{
				"role_id":    role.ID,
				"role_name":  role.Name,
				"company_id": in.CompanyID,
			},
		}); err != nil {
			return fmt.Errorf("record audit: %w", err)
		}

		now := s.now()
		created = User{ID: userID, Email: email, Name: name, IsActive: true, CreatedAt: now, UpdatedAt: now}
		return nil
	})
	if err != nil {
		return User{}, err
	}
	return created, nil
}

// validateCreateUser returns the normalised name and email or a
// *ValidationError listing every invalid field.
//
// Email normalisation: login looks the user up with an exact, case-sensitive
// match on the submitted value (internal/auth/handler.go -> AuthGetUserByEmail,
// `WHERE email = $1`). To keep a newly created user able to log in with what
// the administrator typed, the email is only trimmed of surrounding
// whitespace and stored as typed; it is NOT lowercased.
func validateCreateUser(in CreateUserInput) (string, string, error) {
	fields := map[string]string{}

	name := strings.TrimSpace(in.Name)
	switch {
	case name == "":
		fields["name"] = "Name is required."
	case utf8.RuneCountInString(name) > maxNameChars:
		fields["name"] = fmt.Sprintf("Name must be at most %d characters.", maxNameChars)
	}

	email := strings.TrimSpace(in.Email)
	switch {
	case email == "":
		fields["email"] = "Email is required."
	case len(email) > maxEmailBytes:
		fields["email"] = "Email is too long."
	default:
		addr, err := mail.ParseAddress(email)
		// Reject display-name forms such as "Bob <bob@example.com>": only a
		// bare address is accepted, stored exactly as typed.
		if err != nil || addr.Address != email {
			fields["email"] = "Enter a valid email address."
		}
	}

	switch {
	case utf8.RuneCountInString(in.Password) < minPasswordChars:
		fields["password"] = fmt.Sprintf("Password must contain at least %d characters.", minPasswordChars)
	case len(in.Password) > maxPasswordBytes:
		fields["password"] = fmt.Sprintf("Password must be at most %d bytes.", maxPasswordBytes)
	case signin.Published(in.Password):
		fields["password"] = signin.PublishedText
	}

	if in.RoleID <= 0 {
		fields["role_id"] = "Choose a role."
	}
	if in.CompanyID <= 0 {
		fields["company_id"] = "An active company is required."
	}
	if in.ActorID <= 0 {
		fields["actor_id"] = "An authenticated user is required."
	}

	if len(fields) > 0 {
		return "", "", &ValidationError{Fields: fields}
	}
	return name, email, nil
}

// canAssignRole reports whether every permission of the role is held by the
// actor. Comparison is case-insensitive, as in rbac permission checks. A role
// without permissions is always assignable.
func canAssignRole(actor, role []string) bool {
	held := make(map[string]struct{}, len(actor))
	for _, p := range actor {
		held[strings.ToLower(strings.TrimSpace(p))] = struct{}{}
	}
	for _, p := range role {
		if _, ok := held[strings.ToLower(strings.TrimSpace(p))]; !ok {
			return false
		}
	}
	return true
}

// CanAssignRole is the exported form of the anti-escalation rule so callers
// (the create form) can offer only assignable roles.
func CanAssignRole(actorPermissions, rolePermissions []string) bool {
	return canAssignRole(actorPermissions, rolePermissions)
}
