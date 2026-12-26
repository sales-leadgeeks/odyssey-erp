//go:build integration

package migrations

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestHoldsOfInspectionsFindTheirGoods000226: holds that inspections planned on the page raised were on nothing. They are
// on the document of the inspection afterwards, unless they are released or the inspection names none.
func TestHoldsOfInspectionsFindTheirGoods000226(t *testing.T) {
	const name = "000226_goods_on_hold"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('GH226','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('gh226@example.test','x') RETURNING id`)
	hold := func(module string, reference any, status string) (inspection, hold int64) {
		inspection = id(`INSERT INTO qms_inspections(company_id,name,reference_module,reference_id,status,created_by,updated_by) VALUES($1,'x',$2,$3,'HOLD',$4,$4) RETURNING id`, company, module, reference, user)
		return inspection, id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by,status) VALUES($1,'INSPECTION',$2,'x',$3,$4) RETURNING id`, company, inspection, user, status)
	}
	receiptOf, receipt := hold("PROCUREMENT", 41, "ACTIVE")
	orderOf, order := hold("MANUFACTURING", 42, "ACTIVE")
	noneOf, none := hold("PROCUREMENT", nil, "ACTIVE")
	doneOf, done := hold("MANUFACTURING", 43, "RELEASED")
	otherOf, other := hold("INVENTORY", nil, "ACTIVE")
	// Placed by a program: one names a receipt of the company, the other nothing that is there.
	supplier := id(`INSERT INTO suppliers(code,name,company_id) VALUES('GH226','x',$1) RETURNING id`, company)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'GH226','x') RETURNING id`, company)
	warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'GH226','x') RETURNING id`, branch)
	grn := id(`INSERT INTO grns(number,supplier_id,warehouse_id,status,company_id) VALUES('GH226',$1,$2,'POSTED',$3) RETURNING id`, supplier, warehouse, company)
	direct := id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'PROCUREMENT',$2,'x',$3) RETURNING id`, company, grn, user)
	unknown := id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,reason,created_by) VALUES($1,'PROCUREMENT',-1,'x',$2) RETURNING id`, company, user)

	on := func(hold int64) (out string) {
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT reference_module||' '||reference_id FROM qms_holds WHERE id=$1`, hold).Scan(&out))
		return out
	}
	of := func(inspection int64) (out string) {
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT reference_module FROM qms_inspections WHERE id=$1`, inspection).Scan(&out))
		return out
	}
	for range 2 { // and once more after going back
		require.NoError(t, run(name+".up.sql"))
		require.Equal(t, "GRN 41", on(receipt))
		require.Equal(t, "WORK_ORDER 42", on(order))
		require.Equal(t, fmt.Sprintf("GRN %d", grn), on(direct))
		require.Equal(t, "PROCUREMENT -1", on(unknown))
		require.Equal(t, fmt.Sprintf("INSPECTION %d", noneOf), on(none))
		require.Equal(t, fmt.Sprintf("INSPECTION %d", doneOf), on(done), "history stays as it was")
		require.Equal(t, fmt.Sprintf("INSPECTION %d", otherOf), on(other))
		require.Equal(t, []string{"GRN", "WORK_ORDER", "GRN", "WORK_ORDER", "INVENTORY"}, []string{of(receiptOf), of(orderOf), of(noneOf), of(doneOf), of(otherOf)})
		require.NoError(t, run(name+".down.sql"))
	}
	require.NoError(t, run(name+".up.sql"))
}
