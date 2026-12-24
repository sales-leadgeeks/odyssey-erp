package auth

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Repository defines persistence operations for auth module.
type Repository interface {
	FindByEmail(ctx context.Context, email string) (*User, error)
	// FindByID reads on tx, or without a transaction when it is nil.
	FindByID(ctx context.Context, tx pgx.Tx, id int64) (*User, error)
	InTx(ctx context.Context, do func(tx pgx.Tx) error) error
	// RecordSignIn lists the session with the hash of its id, and writes the
	// audit row of how the user signed in.
	RecordSignIn(ctx context.Context, tx pgx.Tx, in SignIn) error
	DeleteSession(ctx context.Context, sessionID string) error
	// RenameSession keeps the entry of a session that gets a new id.
	RenameSession(ctx context.Context, from, to string) error
	Audit(ctx context.Context, tx pgx.Tx, userID int64, action string) error
	RecoveryCodesLeft(ctx context.Context, userID int64) (int, error)
}

// SignIn is a session that begins.
type SignIn struct {
	SessionID string
	UserID    int64
	Method    string
	ExpiresAt time.Time
	IP, Agent string
}

// PGRepository implements Repository using PostgreSQL.
type PGRepository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
	audit   *shared.AuditLogger
}

// NewRepository constructs a PostgreSQL repository.
func NewRepository(pool *pgxpool.Pool) *PGRepository {
	return &PGRepository{pool: pool, queries: sqlc.New(pool), audit: shared.NewAuditLogger(pool)}
}

// FindByEmail fetches a user by email.
func (r *PGRepository) FindByEmail(ctx context.Context, email string) (*User, error) {
	record, err := r.queries.AuthGetUserByEmail(ctx, email)
	return found(sqlc.AuthGetUserByIDRow(record), err)
}

// FindByID fetches a user by ID.
func (r *PGRepository) FindByID(ctx context.Context, tx pgx.Tx, id int64) (*User, error) {
	if tx != nil {
		return found(r.queries.WithTx(tx).AuthGetUserByID(ctx, id))
	}
	return found(r.queries.AuthGetUserByID(ctx, id))
}

func found(record sqlc.AuthGetUserByIDRow, err error) (*User, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, shared.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &User{
		ID:           record.ID,
		Email:        record.Email,
		PasswordHash: record.PasswordHash,
		IsActive:     record.IsActive,
		MFAEnabled:   record.MfaEnabled,
		SessionEpoch: record.SessionEpoch,
		CreatedAt:    record.CreatedAt.Time,
		UpdatedAt:    record.UpdatedAt.Time,
	}, nil
}

// InTx runs do in one transaction.
func (r *PGRepository) InTx(ctx context.Context, do func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, do)
}

// RecordSignIn implements Repository.
func (r *PGRepository) RecordSignIn(ctx context.Context, tx pgx.Tx, in SignIn) error {
	if err := r.queries.WithTx(tx).CreateSession(ctx, sqlc.CreateSessionParams{
		ID:        shared.Digest(in.SessionID),
		UserID:    in.UserID,
		CreatedAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
		ExpiresAt: pgtype.Timestamptz{Time: in.ExpiresAt.UTC(), Valid: true},
		Ip:        pgtype.Text{String: in.IP, Valid: in.IP != ""},
		Ua:        pgtype.Text{String: in.Agent, Valid: in.Agent != ""},
	}); err != nil {
		return err
	}
	return r.Audit(ctx, tx, in.UserID, "sign_in."+in.Method)
}

// Audit writes what happened to an account. The audit pages show these rows only
// to the company in which the user works, if it is a single one.
func (r *PGRepository) Audit(ctx context.Context, tx pgx.Tx, userID int64, action string) error {
	return r.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: userID, Action: action, Entity: signin.AuditEntity, EntityID: strconv.FormatInt(userID, 10)})
}

// DeleteSession removes a session from the list.
func (r *PGRepository) DeleteSession(ctx context.Context, sessionID string) error {
	return r.queries.DeleteSession(ctx, shared.Digest(sessionID))
}

// RenameSession implements Repository.
func (r *PGRepository) RenameSession(ctx context.Context, from, to string) error {
	return RenameSession(ctx, r.pool, from, to)
}

// RenameSession keeps the entry of a session that gets a new id.
func RenameSession(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, from, to string) error {
	_, err := db.Exec(ctx, `UPDATE sessions SET id=$2 WHERE id=$1`, shared.Digest(from), shared.Digest(to))
	return err
}

// RecoveryCodesLeft counts the codes that have not been used.
func (r *PGRepository) RecoveryCodesLeft(ctx context.Context, userID int64) (int, error) {
	var left int
	err := r.pool.QueryRow(ctx, `SELECT COUNT(*) FROM user_recovery_codes WHERE user_id=$1 AND used_at IS NULL`, userID).Scan(&left)
	return left, err
}

var _ Repository = (*PGRepository)(nil)
