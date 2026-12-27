//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSupplierAuditsBecomeAudits000258: what the table of its own had is an audit with its supplier and score, going back it is
// there again, and applied once more nothing is there twice.
func TestSupplierAuditsBecomeAudits000258(t *testing.T) {
	const name = "000258_audits_of_suppliers"
	tx, run := rewind(t, name)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(t.Context(), query, args...)
		require.NoError(t, err, query)
	}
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
	company, user := id(`INSERT INTO companies(code,name) VALUES('SA258','x') RETURNING id`), id(`INSERT INTO users(email,password_hash) VALUES('sa258@example.test','x') RETURNING id`)
	supplier := id(`INSERT INTO suppliers(code,name) VALUES('SA258','Kawat') RETURNING id`)
	own := id(`INSERT INTO audits(company_id,number,title,audit_type,status,lead_auditor_id,created_by) VALUES($1,'AUD-1','Gudang','INTERNAL','PLANNED',$2,$2) RETURNING id`, company, user)
	audit := func(number any, status string, score float64, on any) int64 {
		return id(`INSERT INTO supplier_audits(company_id,supplier_id,audit_number,audit_type,status,standard,planned_date,actual_date,score,lead_auditor_id,report_number,created_by) VALUES($1,$2,$3,'SURVEILLANCE',$4,'ISO9001','2026-05-18',$5,$6,$7,'LAP',$7) RETURNING id`, company, supplier, number, status, on, score, user)
	}
	audit("SA-1", "COMPLETED", 82.5, "2026-05-19")
	audit("SA-1", "planned", 0, nil) // the same number once more
	audit(nil, "DONE", 140, "2026-05-19")
	audit("AUD-1", "OPEN", 0, nil) // that of another audit
	other := id(`INSERT INTO audits(company_id,number,title,audit_type,status,planned_start,lead_auditor_id,created_by) VALUES($1,'AUD-2','Lain','SUPPLIER','PLANNED','2025-01-01',$2,$2) RETURNING id`, company, user)
	audit("AUD-2", "PLANNED", 70, nil) // of a supplier as well, but on another day
	objective := id(`INSERT INTO quality_objectives(company_id,name,metric_type,target_value,current_value,frequency,owner_id,status,start_date) VALUES($1,'x','DPPM',200,9,'MONTHLY',$2,'active',CURRENT_DATE) RETURNING id`, company, user)
	yield := id(`INSERT INTO quality_objectives(company_id,name,metric_type,target_value,frequency,owner_id,start_date) VALUES($1,'x','FPY',98,'MONTHLY',$2,CURRENT_DATE) RETURNING id`, company, user)
	exec(`INSERT INTO quality_objective_measurements(objective_id,value,measurement_date,recorded_by) VALUES($1,280,'2026-03-31',$2),($1,145,'2026-04-30',$2)`, objective, user)

	audits := `SELECT STRING_AGG(CONCAT_WS(' ',CASE WHEN number LIKE 'SA-%-%' THEN 'new' ELSE number END,status,actual_end,score),', ' ORDER BY id) FROM audits WHERE company_id=$1 AND supplier_id=$2 AND audit_type='SUPPLIER' AND planned_start='2026-05-18' AND report_number='LAP'`
	want := "SA-1 COMPLETED 2026-05-19 82.50, new PLANNED, new COMPLETED 2026-05-19, new PLANNED, new PLANNED 70.00"
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, want, text(audits, company, supplier))
	require.Equal(t, "Lain", text(`SELECT title FROM audits WHERE id=$1 AND supplier_id IS NULL AND score IS NULL`, other))
	require.Equal(t, "Gudang", text(`SELECT title FROM audits WHERE id=$1 AND supplier_id IS NULL`, own))
	require.Equal(t, "ACTIVE true, ACTIVE false", text(`SELECT STRING_AGG(status||' '||lower_is_better,', ' ORDER BY id) FROM quality_objectives WHERE id IN ($1,$2)`, objective, yield))

	// The new release has a finding of such an audit, and goes back.
	exec(`INSERT INTO audit_findings(audit_id,category,description,risk_level) SELECT id,'MAJOR','x','HIGH' FROM audits WHERE company_id=$1 AND number='SA-1'`, company)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "5 1 82.5 SURVEILLANCE", text(`SELECT CONCAT_WS(' ',COUNT(*),COUNT(*) FILTER (WHERE audit_number='SA-1' AND status='COMPLETED' AND actual_date='2026-05-19'),MAX(score),MIN(audit_type)) FROM supplier_audits WHERE company_id=$1`, company))
	require.Equal(t, "145", text(`SELECT current_value::text FROM quality_objectives WHERE id=$1`, objective))
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, want, text(audits, company, supplier))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM audit_findings f JOIN audits a ON a.id=f.audit_id WHERE a.company_id=$1 AND a.supplier_id=$2`, company, supplier))
}
