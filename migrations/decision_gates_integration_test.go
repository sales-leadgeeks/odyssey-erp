//go:build integration

package migrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestDecisionGatesComeAndGo: administrators may set policies afterwards, and nothing that was decided is lost on the way
// back.
func TestDecisionGatesComeAndGo(t *testing.T) {
	const name = "000240_decision_gates"
	tx, run := rewind(t, "000307_decisions_on_goods", "000257_inspection_plans", "000241_production_cost", name) // inspections name a step of an order by its company
	ctx := context.Background()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	at := fmt.Sprint(time.Now().UnixNano())
	company := id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "DG"+at)
	user := id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, at+"@example.test")
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) SELECT $1,'x',(SELECT MIN(id) FROM categories),(SELECT MIN(id) FROM units),0,$2 RETURNING id`, "P"+at, company)
	order := id(`INSERT INTO mrp_work_orders(company_id,number,product_id,planned_qty,created_by) VALUES($1,'MO-1',$2,1,$3) RETURNING id`, company, product, user)
	granted := `SELECT COUNT(*) FROM role_permissions g JOIN permissions p ON p.id=g.permission_id JOIN roles r ON r.id=g.role_id WHERE p.name='mrp.policy.manage' AND LOWER(r.name)='admin'`
	require.Zero(t, id(granted))

	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(granted))
	require.Zero(t, id(`SELECT COUNT(*) FROM mrp_decision_policies`), "nothing waits until somebody says so")
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))

	decision := `INSERT INTO mrp_decisions(company_id,event,work_order_id,record_hash,rule,asked_by) VALUES($1,$2,$3,'x','{"steps":[{}]}',$4) RETURNING id`
	refused := func(query string, args ...any) {
		t.Helper()
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(ctx, query, args...)
		require.Error(t, err, query)
		exec(`ROLLBACK TO before`)
	}
	refused(decision, id(`SELECT MIN(id) FROM companies`), "ORDER_RELEASE", order, user) // an order of another company
	refused(decision, company, "BOM_APPROVE", order, user)
	// Without a step nobody would have to approve.
	for _, rule := range []string{`{}`, `{"steps":[]}`, `{"steps":null}`, `{"steps":{}}`, `{"steps":"one"}`, `{"steps":[1,2,3,4,5,6]}`, `[]`, `null`} {
		exec(`SAVEPOINT before`)
		_, err := tx.Exec(ctx, `INSERT INTO mrp_decisions(company_id,event,work_order_id,record_hash,rule,asked_by) VALUES($1,'ORDER_RELEASE',$2,'x',$3::jsonb,$4)`, company, order, rule, user)
		require.ErrorContains(t, err, "mrp_decisions_rule_check", rule)
		exec(`ROLLBACK TO before`)
	}
	id(decision, company, "ORDER_RELEASE", order, user)
	refused(decision, company, "ORDER_RELEASE", order, user)
	exec(`SAVEPOINT before`)
	require.ErrorContains(t, run(name+".down.sql"), "decisions about production were asked for")
	exec(`ROLLBACK TO before`)
	exec(`TRUNCATE mrp_decisions CASCADE`)
	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM mrp_work_orders WHERE id=$1`, order))
}
