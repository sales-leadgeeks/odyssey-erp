package migrations_test

import (
	"strings"
	"testing"
)

// TestQMSConstraintsDataFixBeforePreCheck pins 000143: the logged data fix
// (MRP-raised NCRs stored a blank severity and category) runs before the
// pre-check DO block that raises on rows violating the new CHECKs, and the
// down migration documents that the fix is not reverted.
func TestQMSConstraintsDataFixBeforePreCheck(t *testing.T) {
	raw := strings.ToLower(readMigration(t, "000143_qms_constraints.up.sql"))
	up := strings.Join(strings.Fields(stripSQLComments(raw)), " ")

	preCheck := strings.Index(up, "rows violate the 000143 constraints")
	if preCheck < 0 {
		t.Fatal("000143 up: pre-check RAISE EXCEPTION not found")
	}
	firstAlter := strings.Index(up, "alter table")
	if firstAlter < 0 || firstAlter < preCheck {
		t.Fatalf("000143 up: pre-check (at %d) must precede the first ALTER TABLE (at %d)", preCheck, firstAlter)
	}

	for _, want := range []string{
		"update ncrs set severity = 'major' where severity = '';",
		"update ncrs set category = 'material' where category = '';",
		"update ncrs set source_type = 'internal' where source_type = '';",
		"update capas set source_type = 'internal' where source_type = '';",
		"update qms_inspections set status = 'planned' where status = 'pending';",
		"update qms_inspections set status = 'closed' where status = 'released';",
	} {
		i := strings.Index(up, want)
		if i < 0 {
			t.Errorf("000143 up missing data fix %q", want)
			continue
		}
		if i > preCheck {
			t.Errorf("000143 up: data fix %q must run before the pre-check", want)
		}
	}
	if got := strings.Count(up[:preCheck], "get diagnostics n = row_count;"); got != 6 {
		t.Errorf("000143 up: %d GET DIAGNOSTICS before the pre-check, want 6 (one per UPDATE)", got)
	}
	if got := strings.Count(up[:preCheck], "raise notice"); got != 6 {
		t.Errorf("000143 up: %d RAISE NOTICE before the pre-check, want 6 (one per UPDATE)", got)
	}
	if strings.Contains(up[preCheck:], "update ") {
		t.Error("000143 up: no UPDATE may follow the pre-check")
	}

	rawDown := strings.ToLower(readMigration(t, "000143_qms_constraints.down.sql"))
	if !strings.Contains(rawDown, "not reverted") {
		t.Error("000143 down must state that the data fix is not reverted")
	}
	if strings.Contains(stripSQLComments(rawDown), "update ") {
		t.Error("000143 down must not rewrite data")
	}
}
