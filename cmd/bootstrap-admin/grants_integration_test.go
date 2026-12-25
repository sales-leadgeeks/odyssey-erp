//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// TestBootstrapAdminHoldsEveryPermission provisions an administrator where the
// admin role does not exist yet, as on a database that was only migrated, so
// no migration's grant to that role took effect.
func TestBootstrapAdminHoldsEveryPermission(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer func() { _ = conn.Close(ctx) }()
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	suffix := fmt.Sprint(time.Now().UnixNano())
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err)
	}
	exec(`UPDATE roles SET name = name || $1 WHERE LOWER(TRIM(name)) = 'admin'`, "-"+suffix)
	exec(`DELETE FROM permissions WHERE name = ANY($1)`, shared.AllPermissionNames()[:40])
	exec(`INSERT INTO permissions(name, description) VALUES($1, 'only a migration knows this one')`, "suite.only."+suffix)

	email := "bootstrap-" + suffix + "@example.test"
	for range 2 { // provisioning again must change nothing
		require.NoError(t, bootstrapAdmin(ctx, sqlc.New(tx), email, "hash", true))
	}

	held := func(where string, args ...any) (n int) {
		require.NoError(t, tx.QueryRow(ctx, `SELECT COUNT(DISTINCT p.id) FROM users u JOIN user_roles ur ON ur.user_id=u.id
			JOIN role_permissions rp ON rp.role_id=ur.role_id JOIN permissions p ON p.id=rp.permission_id
			WHERE u.email=$1 `+where, append([]any{email}, args...)...).Scan(&n))
		return n
	}
	require.Equal(t, len(shared.AllPermissionNames()), held(`AND p.name = ANY($2)`, shared.AllPermissionNames()))
	require.Equal(t, 1, held(`AND p.name = $2`, "suite.only."+suffix))
}
