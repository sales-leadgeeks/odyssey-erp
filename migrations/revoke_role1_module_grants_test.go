package migrations_test

import (
	"strings"
	"testing"
)

// TestRevokeRoleOneModuleGrantsMigration pins 000142: the cmms/qms/documents
// grant that 000083 gave role_id = 1 is deleted unless role 1 is an admin
// role, with the same predicate as baseRevokeRoleOneSQL in
// scripts/seed/staging/base_seed_prereqs.go, and down is a documented no-op.
func TestRevokeRoleOneModuleGrantsMigration(t *testing.T) {
	raw := strings.ToLower(readMigration(t, "000142_revoke_role1_cmms_qms_documents.up.sql"))
	up := strings.Join(strings.Fields(stripSQLComments(raw)), " ")
	for _, want := range []string{
		"p.name like 'cmms.%'",
		"p.name like 'qms.%'",
		"p.name like 'documents.%'",
		"lower(trim(r.name)) not in ('admin', 'administrator')",
		"rp.role_id = 1",
		"delete from role_permissions rp",
		"raise notice",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("000142 up missing %q", want)
		}
	}
	if got := strings.Count(up, "delete "); got != 1 {
		t.Errorf("000142 up has %d DELETE statements, want 1", got)
	}
	if got := strings.Count(up, "not in ('admin', 'administrator')"); got != 2 {
		t.Errorf("000142 up applies the admin predicate %d times, want 2 (count and delete)", got)
	}
	for _, banned := range []string{"insert ", "drop ", "update ", "alter "} {
		if strings.Contains(up, banned) {
			t.Errorf("000142 up must only revoke grants; found %q", banned)
		}
	}

	rawDown := strings.ToLower(readMigration(t, "000142_revoke_role1_cmms_qms_documents.down.sql"))
	if got := strings.Join(strings.Fields(stripSQLComments(rawDown)), " "); got != "select 1;" {
		t.Errorf("000142 down must be a no-op; statements = %q", got)
	}
	for _, want := range []string{"no-op", "environment data", "seeders"} {
		if !strings.Contains(rawDown, want) {
			t.Errorf("000142 down must document why it is a no-op; missing %q", want)
		}
	}
}
