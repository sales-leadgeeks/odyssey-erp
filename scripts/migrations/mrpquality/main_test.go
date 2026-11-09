package main

import (
	"strings"
	"testing"
)

// TestCutoverSQLText pins the status and module mapping and the rerun guard
// of every copy statement.
func TestCutoverSQLText(t *testing.T) {
	all := ""
	for _, step := range steps {
		if !strings.Contains(step.sql, "NOT EXISTS") {
			t.Errorf("step %q has no NOT EXISTS rerun guard", step.name)
		}
		for _, banned := range []string{"'MRP_WORK_ORDER'", "'MRP_PRODUCT'", "'MRP'"} {
			if strings.Contains(step.sql, banned) {
				t.Errorf("step %q contains %s", step.name, banned)
			}
		}
		all += step.sql
	}
	for _, want := range []string{"'ACTIVE'", "'RELEASED'", "'PLANNED'", "'CLOSED'", "'WORK_ORDER'", "'PRODUCT'"} {
		if !strings.Contains(all, want) {
			t.Errorf("cutover SQL does not contain %s", want)
		}
	}
	if !strings.Contains(copyHoldsSQL, "WHEN src.status = 'OPEN' THEN 'ACTIVE' ELSE 'RELEASED'") {
		t.Error("holds step does not map OPEN to ACTIVE and everything else to RELEASED")
	}
	if !strings.Contains(copyInspectionsSQL, "WHEN 'PENDING' THEN 'PLANNED' WHEN 'RELEASED' THEN 'CLOSED'") {
		t.Error("inspections step does not map PENDING to PLANNED and RELEASED to CLOSED")
	}
	if !strings.Contains(copyInspectionPlansSQL, "q.reference_id = src.product_id") {
		t.Error("inspection plan rerun key is not (company, module, product)")
	}
}
