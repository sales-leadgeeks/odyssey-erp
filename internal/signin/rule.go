package signin

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// A company can have its people sign in with its identity provider only (internal/auth/required.go). Somebody has to be able
// to take that back on the day on which the provider does not answer.

const (
	wayIn = `(u.is_active AND u.mfa_enabled AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id JOIN permissions p ON p.id=rp.permission_id AND p.name='org.edit'
	WHERE a.user_id=u.id AND a.branch_id IS NULL AND a.valid_from<=clock_timestamp() AND (a.valid_to IS NULL OR a.valid_to>clock_timestamp()) AND a.company_id=`
	// WayIn is the condition that user u can do that for company $1, at this moment and not when the transaction began, as a
	// role may end in it: with a password, a second step, and the right to change connections.
	WayIn = wayIn + `$1))`
	// WayInOfRule is the same for the company of a rule s.
	WayInOfRule = wayIn + `s.company_id))`
)

// RuleHolds is the condition that a rule s is in force: the connection is on.
const RuleHolds = `EXISTS (SELECT 1 FROM connector_connections n WHERE n.id=s.connection_id AND n.company_id=s.company_id AND n.provider='oidc' AND n.status<>'disabled')`

const withoutWayIn = `SELECT s.company_id FROM company_sign_in s WHERE ($1::boolean OR ` + RuleHolds + `)
	AND NOT EXISTS (SELECT 1 FROM company_sign_in_exceptions e JOIN users u ON u.id=e.user_id WHERE e.company_id=s.company_id AND ` + WayInOfRule + `) ORDER BY 1`

// WithoutWayIn lists the companies in which nobody is left who could take the rule back if the provider did not answer.
// resting has it count rules whose connection is off as well: it may come on again at any time.
func WithoutWayIn(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, resting bool) (companies []int64, err error) {
	err = db.QueryRow(ctx, `SELECT ARRAY(`+withoutWayIn+`)`, resting).Scan(&companies)
	return companies, err
}

// LockAccess has everything that decides who gets in wait for each other: roles, accounts, and who keeps a password.
func LockAccess(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('access'))`)
	return err
}
