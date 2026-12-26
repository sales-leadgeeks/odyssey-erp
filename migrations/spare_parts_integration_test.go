//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSparePartsOfWorkOrdersKeepTheirNumbers(t *testing.T) {
	const name = "000230_spare_parts_move_stock"
	tx, run := rewind(t, name)
	ctx := context.Background()
	exec := func(query string) {
		t.Helper()
		_, err := tx.Exec(ctx, query)
		require.NoError(t, err)
	}
	usages := func() (text string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, `SELECT STRING_AGG(u.quantity||'*'||u.unit_cost||'='||u.total_cost||CASE WHEN u.issued_at IS NULL THEN '' ELSE '!' END,' ' ORDER BY u.id) FROM work_order_spare_parts u JOIN spare_parts p ON p.id=u.spare_part_id WHERE p.code='M230'`).Scan(&text))
		return text
	}
	exec(`WITH c AS (INSERT INTO companies(code,name) VALUES('M230','x') RETURNING id), u AS (INSERT INTO users(email,password_hash) VALUES('m230@example.test','x') RETURNING id),
		o AS (INSERT INTO work_orders(company_id,number,title,requester_id,created_by) SELECT c.id,'M230','x',u.id,u.id FROM c,u RETURNING id),
		p AS (INSERT INTO spare_parts(company_id,code,name) SELECT id,'M230','x' FROM c RETURNING id)
		INSERT INTO work_order_spare_parts(work_order_id,spare_part_id,quantity,unit_cost,total_cost,issued_at) SELECT o.id,p.id,v.q,v.c,v.t,v.at FROM o,p,(VALUES (0.1,12.345,1.2345,NOW()),(3,2.5,7.5,NOW()),(1e15,0,0,NULL),(0,1,0,NOW())) v(q,c,t,at)`)
	before := usages()
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "0.1*12.345=1.2345! 3*2.5=7.5! 1000000000000000*0=0 0*1=0!", usages())

	// What came back is taken off, and what came back as a whole is as if it had not been issued.
	exec(`UPDATE work_order_spare_parts u SET returned_quantity=CASE quantity WHEN 3 THEN 1 ELSE quantity END,total_cost=5 FROM spare_parts p WHERE p.id=u.spare_part_id AND p.code='M230' AND u.quantity IN (3,0.1)`)
	exec(`SAVEPOINT s`)
	_, err := tx.Exec(ctx, `UPDATE work_order_spare_parts SET returned_quantity=4 WHERE quantity=3`)
	require.ErrorContains(t, err, "returned_check")
	exec(`ROLLBACK TO SAVEPOINT s`)
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "0.1*12.345=5 2*2.5=5! 1e+15*0=0 0*1=0!", usages())
	require.NotEqual(t, before, usages())

	// Up again, what had come back as a whole can be issued, and what is issued has no stock to go back to.
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "0.1*12.345=5 2*2.5=5! 1000000000000000*0=0 0*1=0!", usages())
	var linked int
	require.NoError(t, tx.QueryRow(ctx, `SELECT COUNT(*) FROM work_order_spare_parts u JOIN spare_parts p ON p.id=u.spare_part_id WHERE p.code='M230' AND (u.returned_quantity>0 OR u.movement IS NOT NULL OR u.product_id IS NOT NULL)`).Scan(&linked))
	require.Zero(t, linked)
}
