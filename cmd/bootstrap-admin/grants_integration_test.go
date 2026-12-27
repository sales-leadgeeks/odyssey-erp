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
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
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

// TestTheFirstCompany begins an installation as an operator does: without demonstration data, so that nobody has a company in
// which they could make one.
func TestTheFirstCompany(t *testing.T) {
	if os.Getenv("PG_DSN") == "" {
		t.Skip("PG_DSN is required")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	_, err = tx.Exec(ctx, `TRUNCATE companies CASCADE`)
	require.NoError(t, err)
	q := sqlc.New(tx)
	text := func(query string, args ...any) (s string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&s))
		return s
	}
	run := func(settings map[string]string) error {
		if err := firstCompany(ctx, q, func(name string) string { return settings[name] }); err != nil {
			return err
		}
		return bootstrapAdmin(ctx, q, "first@example.test", "hash", false)
	}
	companies := `SELECT COALESCE(STRING_AGG(code||' '||name||' '||base_currency,', '),'none') FROM companies`

	require.NoError(t, run(nil))
	require.Equal(t, "none", text(companies))
	first := map[string]string{"BOOTSTRAP_COMPANY_CODE": "MAJU", "BOOTSTRAP_COMPANY_NAME": "PT Maju"}
	require.NoError(t, run(first))
	require.Equal(t, "MAJU PT Maju IDR", text(companies))
	works := `SELECT STRING_AGG(c.code||' '||r.name,', ') FROM rbac_user_role_assignments a JOIN companies c ON c.id=a.company_id JOIN roles r ON r.id=a.role_id JOIN users u ON u.id=a.user_id WHERE u.email='first@example.test'`
	require.Equal(t, "MAJU admin", text(works))

	require.NoError(t, run(map[string]string{"BOOTSTRAP_COMPANY_CODE": "OTHER", "BOOTSTRAP_COMPANY_NAME": "PT Other"}))
	require.Equal(t, "MAJU PT Maju IDR", text(companies), "the others are made in the application")

	// Its database is no place for the demonstration data, whatever the shell says about the environment.
	require.ErrorContains(t, signin.DemonstrationData(ctx, tx, "development"), "companies of its own")

	// A password from the operator leaves the roles of a clerk alone, and does not stay.
	_, err = tx.Exec(ctx, `INSERT INTO users(email,password_hash,is_active) VALUES('clerk@example.test','old',TRUE)`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT c.id,u.id,r.id FROM companies c,users u,roles r WHERE u.email='clerk@example.test' AND r.name='Sales Staff'`)
	require.NoError(t, err)
	require.NoError(t, signin.SetPassword(ctx, tx, " Clerk@example.test ", "new"))
	require.Equal(t, "new true Sales Staff", text(`SELECT u.password_hash||' '||u.password_change_required||' '||STRING_AGG(r.name,',') FROM users u JOIN rbac_user_role_assignments a ON a.user_id=u.id JOIN roles r ON r.id=a.role_id WHERE u.email='clerk@example.test' GROUP BY u.id`))
	require.Equal(t, "password.set_by_operator", text(`SELECT l.action FROM audit_logs l JOIN users u ON u.id=l.actor_id WHERE u.email='clerk@example.test'`))
	require.ErrorIs(t, signin.SetPassword(ctx, tx, "nobody@example.test", "new"), pgx.ErrNoRows)

	_, err = tx.Exec(ctx, `TRUNCATE companies CASCADE`)
	require.NoError(t, err)
	for _, unknown := range []string{"rupiah", "DEM", "XAU"} {
		first["BOOTSTRAP_COMPANY_CURRENCY"] = unknown
		require.ErrorContains(t, run(first), "BOOTSTRAP_COMPANY_CURRENCY")
	}
	first["BOOTSTRAP_COMPANY_CURRENCY"] = "usd"
	require.NoError(t, run(first))
	require.Equal(t, "MAJU PT Maju USD", text(companies))
}
