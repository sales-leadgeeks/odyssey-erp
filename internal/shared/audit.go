package shared

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// NoCompany marks an audit event about something that every company uses.
const NoCompany int64 = -1

// AuditLog represents a record stored in audit_logs.
type AuditLog struct {
	// CompanyID is whose event it is. Without one it is the company_id of Meta, or the
	// company in which the user of the request works.
	CompanyID int64
	ActorID   int64
	Action    string
	Entity    string
	EntityID  string
	Meta      map[string]any
	At        time.Time
}

type auditCompanyKey struct{}

// WithAuditCompany names the company that the records made with the context concern, where
// it is not the one in which the user works: an approval may be decided from another one,
// and a job has no user. NoCompany is what concerns the whole installation.
func WithAuditCompany(ctx context.Context, companyID int64) context.Context {
	return context.WithValue(ctx, auditCompanyKey{}, companyID)
}

// company returns the company to store, or nil for none.
func (log AuditLog) company(ctx context.Context) any {
	id := log.CompanyID
	if id == 0 {
		switch named := log.Meta["company_id"].(type) {
		case int64:
			id = named
		case int:
			id = int64(named)
		}
	}
	if id == 0 {
		id, _ = ctx.Value(auditCompanyKey{}).(int64)
	}
	if id == 0 {
		id, _ = CompanyIDFromContext(ctx)
	}
	if id <= 0 {
		return nil
	}
	return id
}

// AuditLogger writes records into audit_logs.
type AuditLogger struct {
	pool *pgxpool.Pool
}

// NewAuditLogger returns a new AuditLogger.
func NewAuditLogger(pool *pgxpool.Pool) *AuditLogger {
	return &AuditLogger{pool: pool}
}

// Record persists the log entry.
func (l *AuditLogger) Record(ctx context.Context, log AuditLog) error {
	if l == nil {
		return errors.New("audit logger not initialised")
	}
	return RecordAudit(ctx, l.pool, log)
}

// RecordTx writes an audit event using a caller-owned transaction. It is used
// by workflows where the audit event must commit with the business mutation.
func (l *AuditLogger) RecordTx(ctx context.Context, tx pgx.Tx, log AuditLog) error {
	if l == nil {
		return errors.New("audit logger not initialised")
	}
	return RecordAudit(ctx, tx, log)
}

// RecordAudit writes an audit event on a connection or transaction.
func RecordAudit(ctx context.Context, db interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}, log AuditLog) error {
	if log.Action == "" || log.Entity == "" || log.EntityID == "" {
		return errors.New("audit log requires action/entity/entity_id")
	}
	meta, err := json.Marshal(log.Meta)
	if err != nil {
		return err
	}
	// What happens to the sign-in of an account concerns the company in which its user
	// works, if it is a single one, or whose portal it is if they work in none.
	_, err = db.Exec(ctx, `INSERT INTO audit_logs (actor_id, action, entity, entity_id, meta, occurred_at, company_id)
		VALUES ($1, $2, $3, $4, $5, COALESCE($6, NOW()), CASE WHEN $3::text = 'account_security'
			THEN (SELECT MIN(w.company_id) FROM (SELECT user_id, company_id FROM rbac_user_role_assignments UNION SELECT p.user_id, p.company_id FROM portal_users p WHERE NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments r WHERE r.user_id = p.user_id)) w WHERE w.user_id = $1::bigint HAVING COUNT(DISTINCT w.company_id) = 1)
			ELSE $7::bigint END)`, log.ActorID, log.Action, log.Entity, log.EntityID, meta, auditTimeArg(log.At), log.company(ctx))
	return err
}

// auditTimeArg returns nil for a zero time so COALESCE($n, NOW()) applies the
// database clock; a zero time.Time would otherwise be sent as 0001-01-01.
func auditTimeArg(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
