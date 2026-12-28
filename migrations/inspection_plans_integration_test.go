//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPlansGetVersions000257: plans of earlier releases keep their steps as the first version, and are not in use until
// somebody has completed them. Going back, what was on hold stays on hold, and a plan has the criteria that count now.
func TestPlansGetVersions000257(t *testing.T) {
	const name = "000257_inspection_plans"
	tx, run := rewind(t, "000307_decisions_on_goods", name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	text := func(query string, args ...any) (out string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company, other := id(`INSERT INTO companies(code,name) VALUES('IP257','x') RETURNING id`), id(`INSERT INTO companies(code,name) VALUES('IP257B','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('ip257@example.test','x') RETURNING id`)
	category, unit := id(`INSERT INTO categories(code,name) VALUES('IP257','x') RETURNING id`), id(`INSERT INTO units(code,name) VALUES('IP257','x') RETURNING id`)
	product := func(sku string, company int64) int64 {
		return id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'x',$2,$3,1,$4) RETURNING id`, sku, category, unit, company)
	}
	ours, theirs := product("IP-1", company), product("IP-2", other)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'IP257','x') RETURNING id`, company)
	warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'IP257','x') RETURNING id`, branch)
	plan := func(module string, reference any) int64 {
		return id(`INSERT INTO qms_inspection_plans(company_id,name,reference_module,reference_id,created_by) VALUES($1,'x',$2,$3,$4) RETURNING id`, company, module, reference, user)
	}
	bare, foreign, gone, steps := plan("PRODUCT", ours), plan("PRODUCT", theirs), plan("PRODUCT", -5), plan("GRN", nil)
	id(`INSERT INTO qms_inspection_plan_steps(plan_id,step_sequence,name,is_required) VALUES($1,1,'Dokumen',TRUE),($1,2,'Visual',FALSE) RETURNING id`, steps)
	inspection := id(`INSERT INTO qms_inspections(company_id,name,reference_module,status,created_by,updated_by) VALUES($1,'x','INVENTORY','PLANNED',$2,$2) RETURNING id`, company, user)
	// Whoever inspected a document that failed does not let it go; the hold says of which inspection it is.
	failed := id(`INSERT INTO qms_inspections(company_id,name,reference_module,reference_id,status,created_by,updated_by) VALUES($1,'x','GRN',-7,'HOLD',$2,$2) RETURNING id`, company, user)
	of := id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'GRN',-7,'Inspection '||$2::bigint||' failed',$3) RETURNING id`, company, failed, user)
	held := func() string {
		return text(`SELECT COALESCE(STRING_AGG(COALESCE(lot,'all')||' '||COALESCE(TRIM_SCALE(qty)::text,'all'),', ' ORDER BY hold_id),'nothing') FROM held_goods($1,$2)`, warehouse, ours)
	}

	require.NoError(t, run(name+".up.sql"))
	state := `SELECT CONCAT_WS(' ',version,product_id,occasion,is_active) FROM qms_inspection_plans WHERE id=$1`
	require.Equal(t, text(`SELECT '0 '||$1::bigint||' t'`, ours), text(state, bare))
	require.Equal(t, "0 t", text(state, foreign), "a product of another company")
	require.Equal(t, "0 t", text(state, gone))
	require.Equal(t, "1 t", text(state, steps))
	require.Equal(t, "1 Dokumen YES_NO t, 1 Visual YES_NO f", text(`SELECT STRING_AGG(CONCAT_WS(' ',version,name,kind,is_required),', ' ORDER BY step_sequence) FROM qms_inspection_plan_steps WHERE plan_id=$1`, steps))
	require.Equal(t, "nothing", held())
	require.Equal(t, of, id(`SELECT hold_id FROM qms_inspections WHERE id=$1`, failed))
	withdrawn := id(`INSERT INTO qms_inspections(company_id,name,status,withdrawn_because,created_by,updated_by) VALUES($1,'x','CANCELLED','y',$2,$2) RETURNING id`, company, user)

	// What the new release writes: another version, and so much on hold.
	id(`INSERT INTO qms_inspection_plan_versions(company_id,plan_id,version,sample_kind,sample_number,written_by) VALUES($1,$2,2,'COUNT',3,$3) RETURNING plan_id`, company, steps, user)
	id(`INSERT INTO qms_inspection_plan_steps(company_id,plan_id,version,step_sequence,name,kind,upper_limit,unit) VALUES($1,$2,2,1,'Tebal','MEASURE',3,'mm') RETURNING id`, company, steps)
	id(`UPDATE qms_inspection_plans SET version=2,occasion='RECEIPT',product_id=$2 WHERE id=$1 RETURNING id`, steps, ours)
	hold := id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,product_id,warehouse_id,qty) VALUES($1,'INSPECTION',$2,'x',$3,$4,$5,7) RETURNING id`, company, inspection, user, ours, warehouse)
	id(`UPDATE qms_inspections SET product_id=$2,warehouse_id=$3,quantity=7,sample=3,plan_id=$4,plan_version=2,hold_id=$5 WHERE id=$1 RETURNING id`, inspection, ours, warehouse, steps, hold)
	require.Equal(t, " 7", held())

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "all all", held(), "not less than before")
	require.Equal(t, "Tebal", text(`SELECT STRING_AGG(name,',') FROM qms_inspection_plan_steps WHERE plan_id=$1`, steps))
	require.Equal(t, "PLANNED", text(`SELECT status FROM qms_inspections WHERE id=$1`, inspection))
	require.Equal(t, "CLOSED", text(`SELECT status FROM qms_inspections WHERE id=$1`, withdrawn), "a status that an earlier release knows")

	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "1 t", text(state, steps), "somebody has to say again what it is for")
	require.Equal(t, "all all", held())
}
