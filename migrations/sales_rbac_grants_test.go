package migrations_test

import (
	"strings"
	"testing"
)

// TestSalesRBACGrantsMigration pins 000137: each newly enforced sales
// permission is granted to the roles holding the permission that guarded its
// route before, idempotently, and down is a documented no-op.
func TestSalesRBACGrantsMigration(t *testing.T) {
	up := strings.ToLower(stripSQLComments(readMigration(t, "000137_sales_rbac_grants.up.sql")))
	compact := strings.Join(strings.Fields(up), " ")
	for _, want := range []string{
		// confirm + cancel for roles holding sales.order.edit
		"np.name in ('sales.order.confirm', 'sales.order.cancel')",
		"sp.name = 'sales.order.edit'",
		// reject for roles holding sales.quotation.approve
		"np.name = 'sales.quotation.reject'",
		"sp.name = 'sales.quotation.approve'",
		// convert for roles holding sales.order.create
		"np.name = 'sales.quotation.convert'",
		"sp.name = 'sales.order.create'",
	} {
		if !strings.Contains(compact, want) {
			t.Errorf("000137 up missing %q", want)
		}
	}
	if got := strings.Count(compact, "insert into role_permissions (role_id, permission_id)"); got != 3 {
		t.Errorf("000137 up has %d grant statements, want 3", got)
	}
	if got := strings.Count(compact, "on conflict do nothing"); got != 3 {
		t.Errorf("000137 up has %d ON CONFLICT DO NOTHING clauses, want 3 (one per grant)", got)
	}
	for _, banned := range []string{"delete ", "drop ", "update "} {
		if strings.Contains(compact, banned) {
			t.Errorf("000137 up must only insert grants; found %q", banned)
		}
	}

	rawDown := strings.ToLower(readMigration(t, "000137_sales_rbac_grants.down.sql"))
	if got := strings.Join(strings.Fields(stripSQLComments(rawDown)), " "); got != "select 1;" {
		t.Errorf("000137 down must be a no-op (the grants may predate it: 000013 Sales Manager, seeds); statements = %q", got)
	}
	down := rawDown
	for _, want := range []string{"no-op", "000013"} {
		if !strings.Contains(down, want) {
			t.Errorf("000137 down must document why it is a no-op; missing %q", want)
		}
	}
}

// stripSQLComments drops "--" line comments so assertions see statements only.
func stripSQLComments(sql string) string {
	lines := strings.Split(sql, "\n")
	for i, line := range lines {
		if j := strings.Index(line, "--"); j >= 0 {
			lines[i] = line[:j]
		}
	}
	return strings.Join(lines, "\n")
}
