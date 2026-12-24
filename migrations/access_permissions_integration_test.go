//go:build integration

package migrations

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// rewind opens a transaction in which the given migrations are undone, newest
// first. The test applies them again on the data it prepares; nothing is kept.
func rewind(t *testing.T, names ...string) (pgx.Tx, func(file string) error) {
	t.Helper()
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(ctx) })
	run := func(file string) error {
		script, err := os.ReadFile(file)
		require.NoError(t, err)
		_, err = tx.Conn().PgConn().Exec(ctx, string(script)).ReadAll()
		return err
	}
	for _, name := range names {
		require.NoError(t, run(name+".down.sql"), name)
	}
	return tx, run
}

func TestAccessPermissionsReachExistingAdministrators(t *testing.T) {
	const name = "000147_operations_permissions"
	tx, run := rewind(t, "000148_portal_memberships", name)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err)
	}
	held := func(role, permission string) (n int) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT COUNT(*) FROM role_permissions rp JOIN roles r ON r.id=rp.role_id JOIN permissions p ON p.id=rp.permission_id WHERE r.name=$1 AND p.name=$2`, role, permission).Scan(&n))
		return n
	}
	// An administrator of an earlier release: the role without these grants,
	// one permission not defined at all, and one an operator defined by hand.
	exec(`DELETE FROM role_permissions WHERE role_id IN (SELECT id FROM roles WHERE LOWER(name)='admin')`)
	exec(`DELETE FROM permissions WHERE name IN ('finance.gl.edit')`)
	exec(`INSERT INTO permissions(name,description) VALUES('distribution.transfers.approve','ours')`)
	exec(`INSERT INTO roles(name,description) VALUES('suite-keeper','x')`)
	exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT r.id,p.id FROM roles r, permissions p WHERE r.name='suite-keeper' AND p.name='distribution.transfers.approve'`)

	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, run(name+".up.sql"), "applying it to its own result changes nothing")
	for _, permission := range []string{"finance.gl.edit", "logistics.fleet.view", "distribution.loads.dispatch", "distribution.transfers.approve", "system.operations.view", "pos.view", "documents.view"} {
		require.Equal(t, 1, held("admin", permission), permission)
	}
	require.Equal(t, 0, held("viewer", "finance.gl.edit"))

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, 0, held("admin", "system.operations.view"))
	require.Equal(t, 1, held("suite-keeper", "distribution.transfers.approve"), "a permission that was there before survives")

	exec(`DELETE FROM roles`)
	require.NoError(t, run(name+".up.sql"), "no roles yet")
}

func TestPortalMembershipsPerCompany(t *testing.T) {
	const name = "000148_portal_memberships"
	tx, run := rewind(t, name)
	ctx := context.Background()
	exec := func(query string) error {
		_, err := tx.Exec(ctx, query)
		return err
	}
	require.NoError(t, exec(`INSERT INTO companies(code,name) VALUES('PM1','x'),('PM2','x')`))
	require.NoError(t, exec(`INSERT INTO users(email,password_hash) VALUES('pm@example.test','x')`))
	membership := func(code string) string {
		return `INSERT INTO portal_users(company_id,user_id,portal_type) SELECT c.id,u.id,'EMPLOYEE' FROM companies c, users u WHERE c.code='` + code + `' AND u.email='pm@example.test'`
	}
	require.NoError(t, exec(membership("PM1")))
	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, exec(membership("PM2")), "a second company")

	require.NoError(t, exec(`SAVEPOINT before_down`))
	require.ErrorContains(t, run(name+".down.sql"), "memberships in several companies")
	require.NoError(t, exec(`ROLLBACK TO SAVEPOINT before_down`))
	require.NoError(t, exec(`DELETE FROM portal_users USING companies c WHERE c.id=company_id AND c.code='PM2'`))
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
