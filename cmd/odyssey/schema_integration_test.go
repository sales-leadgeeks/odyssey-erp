//go:build integration

package main

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// TestEveryNumberIsOne: NaN is above every limit and makes none of every sum. A migration that adds a numeric column calls
// keep_numbers_finite for its table.
func TestEveryNumberIsOne(t *testing.T) {
	f := newHTTPSuite(t)
	require.Empty(t, f.text(`SELECT COALESCE(STRING_AGG(c.relname||'.'||a.attname,', ' ORDER BY 1),'') FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace AND n.nspname='public'
		JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped AND a.atttypid IN ('numeric'::regtype,'float8'::regtype,'float4'::regtype)
		WHERE c.relkind IN ('r','p') AND NOT EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conrelid=c.oid AND k.conname='finite_numbers' AND a.attnum=ANY(k.conkey))`), "columns that may hold NaN")
	company, _, supplier := f.company("A")
	refused := func(sql string, args ...any) {
		t.Helper()
		_, err := f.pool.Exec(t.Context(), sql, args...)
		var pg *pgconn.PgError
		require.ErrorAs(t, err, &pg)
		require.Equal(t, "finite_numbers", pg.ConstraintName, pg.Message)
	}
	order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'DRAFT',$3) RETURNING id`, "N"+f.suffix, supplier, company)
	refused(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,1,'NaN')`, order, f.product(company, "P"))
	part := f.id(`INSERT INTO spare_parts(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, company, "S"+f.suffix)
	for _, value := range []string{"NaN", "Infinity", "-Infinity"} { // a column without a precision
		refused(`UPDATE spare_parts SET unit_cost=$2::text::float8 WHERE id=$1`, part, value)
	}
}

// TestAnEmailIsTheSameInCapitals, for who is stored and for who signs in.
func TestAnEmailIsTheSameInCapitals(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	user := f.user("ann", company)
	f.exec(`UPDATE users SET email=$2 WHERE id=$1`, user, " "+strings.ToUpper(f.email("ann")))
	require.Equal(t, strings.ToLower(f.email("ann")), f.text(`SELECT email FROM users WHERE id=$1`, user))
	_, err := f.pool.Exec(t.Context(), `INSERT INTO users(email,password_hash) VALUES($1,'x')`, strings.ToUpper(f.email("ann")))
	require.ErrorContains(t, err, "users_email_key")
	c := &sweepClient{handler: f.router, peer: &f.peer}
	c.open(t)
	require.Equal(t, "/", c.do(http.MethodPost, "/auth/login", url.Values{"email": {" " + strings.ToUpper(f.email("ann"))}, "password": {suitePassword}}, nil).Header().Get("Location"))
}
