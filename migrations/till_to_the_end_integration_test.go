//go:build integration

package migrations

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// TestTheTillBeforeAndAfter000208: refunds that exist keep the name that their tax records know, with their goods and
// money, and going back stops while there is something that the release before cannot know.
func TestTheTillBeforeAndAfter000208(t *testing.T) {
	const name = "000208_till_to_the_end"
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
		require.NoError(t, tx.QueryRow(t.Context(), query, append([]any{pgx.QueryExecModeExec}, args...)...).Scan(&out), query)
		return out
	}
	// refuses tries the way back, which has to stop and change nothing.
	refuses := func(why string) {
		t.Helper()
		exec(`SAVEPOINT back`)
		require.ErrorContains(t, run(name+".down.sql"), why)
		exec(`ROLLBACK TO SAVEPOINT back`)
	}
	company := id(`INSERT INTO companies(code,name) VALUES('TL208','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('tl208@example.test','x') RETURNING id`)
	unit, kind := id(`INSERT INTO units(code,name) VALUES('TL208','x') RETURNING id`), id(`INSERT INTO categories(code,name,company_id) VALUES('TL208','x',$1) RETURNING id`, company)
	product := id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES('TL208','x',$1,$2,100,$3) RETURNING id`, kind, unit, company)
	terminal := id(`INSERT INTO pos_terminals(company_id,code,name) VALUES($1,'T','T') RETURNING id`, company)
	session := id(`INSERT INTO pos_sessions(company_id,terminal_id,cashier_id) VALUES($1,$2,$3) RETURNING id`, company, terminal, user)
	ticket := func(number, status string) int64 {
		k := id(`INSERT INTO pos_tickets(company_id,session_id,number,currency,subtotal,tax_amount,total,status,created_by,completed_at) VALUES($1,$2,$3,'IDR',190,21,211,$4,$5,NOW()) RETURNING id`, company, session, number, status, user)
		exec(`INSERT INTO pos_ticket_lines(ticket_id,product_id,quantity,unit_price,discount,tax_amount) VALUES($1,$2,2,100,10,21)`, k, product)
		return k
	}
	refunded, part, sold := ticket("R", "REFUNDED"), ticket("V", "VOID"), ticket("S", "COMPLETED")
	exec(`INSERT INTO pos_payments(ticket_id,method,amount,idempotency_key) VALUES($1,'CASH',100,'a'),($1,'CARD',50,'b'),($1,'CARD',61,'c'),($2,'CASH',5,'a'),($3,'CARD',211,'a')`, refunded, part, sold)
	exec(`INSERT INTO pos_refunds(ticket_id,session_id,cash_amount,reason,created_by) VALUES($1,$3,100,'x',$4),($2,$3,5,'x',$4)`, refunded, part, session, user)
	exec(`INSERT INTO company_tax_identities(company_id,legal_name,npwp,nitku,registered_address,effective_from,created_by,retail_in_total) VALUES($1,'x','0123456789012345','0123456789012345000000','x','2020-01-01',$2,TRUE)`, company, user)
	waiting := func() string {
		return text(`SELECT COALESCE(STRING_AGG(source_type||' '||source_id,',' ORDER BY id),'') FROM tax_capture_outbox WHERE actor_id=$1`, user)
	}

	require.NoError(t, run(name+".up.sql"))
	require.Empty(t, waiting(), "what exists is not recorded again")
	require.Equal(t, "2", text(`SELECT COUNT(*)::text FROM pos_refunds WHERE id=ticket_id AND ticket_id=ANY($1)`, []int64{refunded, part}))
	require.Equal(t, "2 190 21", text(`SELECT TRIM_SCALE(SUM(b.quantity))||' '||TRIM_SCALE(SUM(b.amount))||' '||TRIM_SCALE(SUM(b.tax_amount)) FROM pos_refund_lines b WHERE refund_id=ANY($1)`, []int64{refunded, part}), "nothing came back with a ticket that was never complete")
	require.Equal(t, "CARD 111,CASH 100,CASH 5", text(`SELECT STRING_AGG(method||' '||TRIM_SCALE(amount),',' ORDER BY refund_id,method) FROM pos_refund_payments WHERE refund_id=ANY($1)`, []int64{refunded, part}))

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "100,5", text(`SELECT STRING_AGG(TRIM_SCALE(cash_amount)::text,',' ORDER BY ticket_id) FROM pos_refunds WHERE ticket_id=ANY($1)`, []int64{refunded, part}))
	require.NoError(t, run(name+".up.sql"))

	// A line comes back: its refund has a number that no ticket had, and a tax record to come.
	refund := id(`INSERT INTO pos_refunds(ticket_id,session_id,cash_amount,reason,created_by) VALUES($1,$2,0,'x',$3) RETURNING id`, sold, session, user)
	require.Greater(t, refund, sold)
	exec(`INSERT INTO pos_refund_lines(refund_id,ticket_line_id,quantity,amount,tax_amount) SELECT $1,id,1,95,10.5 FROM pos_ticket_lines WHERE ticket_id=$2`, refund, sold)
	require.Contains(t, waiting(), "POS_REFUND ")
	refuses("returns of single lines")
	exec(`UPDATE pos_tickets SET status='REFUNDED' WHERE id=$1`, sold)
	exec(`INSERT INTO pos_settlements(company_id,request,day,gross,received,note,created_by) VALUES($1,GEN_RANDOM_UUID(),CURRENT_DATE,1,0,'x',$2)`, company, user)
	refuses("money of the till was settled")
	exec(`UPDATE pos_settlements SET undone_at=NOW() WHERE company_id=$1`, company)
	// Two whole refunds whose numbers are those of each other's ticket.
	id(`SELECT SETVAL('pos_tickets_id_seq',$1::bigint)`, refund)
	one, two := ticket("X1", "REFUNDED"), ticket("X2", "REFUNDED")
	for _, pair := range [][2]int64{{one, two}, {two, one}} {
		exec(`INSERT INTO pos_refunds(id,ticket_id,session_id,cash_amount,reason,created_by) VALUES($1,$2,$3,0,'x',$4)`, pair[0], pair[1], session, user)
		exec(`INSERT INTO pos_refund_lines(refund_id,ticket_line_id,quantity,amount,tax_amount) SELECT $1,id,2,190,21 FROM pos_ticket_lines WHERE ticket_id=$2`, pair[0], pair[1])
	}
	require.NoError(t, run(name+".down.sql"))
	require.Contains(t, waiting(), "POS_REFUND "+text(`SELECT $1::bigint::text`, sold), "by ticket, as the release before looks for it")
	require.Contains(t, waiting(), text(`SELECT 'POS_REFUND '||$1::bigint||',POS_REFUND '||$2::bigint`, two, one))
}
