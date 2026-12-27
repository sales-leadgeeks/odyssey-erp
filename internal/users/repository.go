package users

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository provides PostgreSQL backed persistence.
type Repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	audit   txAuditor
	rights  RightsReader
}

// RightsReader makes a creation wait for other changes of access and returns what its
// creator can pass on then. *access.Service is one.
type RightsReader interface {
	RightsToCreate(ctx context.Context, tx pgx.Tx, actorID, companyID int64) ([]string, error)
	NewDuties(ctx context.Context, tx pgx.Tx, actorID, companyID, userID int64, reason string, do func() error) error
}

// SetRights connects the rules about access, without which nobody is created.
func (r *Repository) SetRights(rights RightsReader) { r.rights = rights }

// NewRepository constructs a repository. Audit rows for user creation are
// written through shared.AuditLogger.RecordTx on the same pool.
func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{
		pool:    pool,
		queries: sqlc.New(pool),
		audit:   shared.NewAuditLogger(pool),
	}
}

// WithCreateTx runs fn in one transaction over sqlc queries bound to it.
func (r *Repository) WithCreateTx(ctx context.Context, fn func(context.Context, CreateUserTx) error) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := fn(ctx, &createTx{q: r.queries.WithTx(tx), tx: tx, audit: r.audit, rights: r.rights}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

// createQueries is the subset of sqlc.Queries used inside the create tx.
type createQueries interface {
	GetRole(ctx context.Context, id int64) (sqlc.Role, error)
	ListRolePermissions(ctx context.Context, roleID int64) ([]sqlc.Permission, error)
	CreateUser(ctx context.Context, arg sqlc.CreateUserParams) (int64, error)
	AssignRoleOfCompany(ctx context.Context, arg sqlc.AssignRoleOfCompanyParams) error
	GrantCompanyAssignment(ctx context.Context, arg sqlc.GrantCompanyAssignmentParams) error
}

// txAuditor is satisfied by *shared.AuditLogger.
type txAuditor interface {
	RecordTx(ctx context.Context, tx pgx.Tx, log shared.AuditLog) error
}

type createTx struct {
	q      createQueries
	tx     pgx.Tx
	audit  txAuditor
	rights RightsReader
}

func (c *createTx) Rights(ctx context.Context, in CreateUserInput) ([]string, error) {
	if c.rights == nil {
		return nil, errors.New("users: rules about access are not connected")
	}
	return c.rights.RightsToCreate(ctx, c.tx, in.ActorID, in.CompanyID)
}

func (c *createTx) GetRole(ctx context.Context, roleID int64) (RoleInfo, error) {
	role, err := c.q.GetRole(ctx, roleID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return RoleInfo{}, ErrRoleNotFound
		}
		return RoleInfo{}, err
	}
	perms, err := c.q.ListRolePermissions(ctx, roleID)
	if err != nil {
		return RoleInfo{}, err
	}
	names := make([]string, len(perms))
	for i, p := range perms {
		names[i] = p.Name
	}
	return RoleInfo{ID: role.ID, Name: role.Name, Permissions: names}, nil
}

// InsertUser maps the no-row result of `ON CONFLICT (email) DO NOTHING
// RETURNING id` to ErrEmailTaken.
func (c *createTx) InsertUser(ctx context.Context, rec NewUserRecord) (int64, error) {
	id, err := c.q.CreateUser(ctx, sqlc.CreateUserParams{
		Email:        rec.Email,
		Name:         rec.Name,
		PasswordHash: rec.PasswordHash,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, ErrEmailTaken
		}
		return 0, err
	}
	return id, nil
}

func (c *createTx) AssignRole(ctx context.Context, userID, roleID int64) error {
	return c.q.AssignRoleOfCompany(ctx, sqlc.AssignRoleOfCompanyParams{UserID: userID, RoleID: roleID})
}

func (c *createTx) GrantCompanyAccess(ctx context.Context, in CreateUserInput, userID, roleID int64) error {
	if c.rights == nil {
		return errors.New("users: rules about access are not connected")
	}
	return c.rights.NewDuties(ctx, c.tx, in.ActorID, in.CompanyID, userID, in.Reason, func() error {
		return c.q.GrantCompanyAssignment(ctx, sqlc.GrantCompanyAssignmentParams{
			CompanyID: in.CompanyID,
			UserID:    userID,
			RoleID:    roleID,
		})
	})
}

func (c *createTx) RecordAudit(ctx context.Context, log shared.AuditLog) error {
	if c.audit == nil {
		return errors.New("audit logger not configured")
	}
	return c.audit.RecordTx(ctx, c.tx, log)
}
