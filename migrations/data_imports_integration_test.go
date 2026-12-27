//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestImportsBeforeAndAfter000285: administrators of an earlier release get the right, and a file is there either to be
// looked at or as a line of what was done.
func TestImportsBeforeAndAfter000285(t *testing.T) {
	const name = "000285_data_imports"
	tx, run := rewind(t, name)
	ctx := t.Context()
	id := func(query string, args ...any) (n int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&n), query)
		return n
	}
	_, err := tx.Exec(ctx, `DELETE FROM permissions WHERE name='master.import'`)
	require.NoError(t, err)
	admin := id(`INSERT INTO roles(name,description) VALUES(' Administrator','x') RETURNING id`)
	clerk := id(`INSERT INTO roles(name,description) VALUES('clerk 285','x') RETURNING id`)
	require.NoError(t, run(name+".up.sql"))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM role_permissions r JOIN permissions p ON p.id=r.permission_id WHERE p.name='master.import' AND r.role_id IN ($1,$2)`, admin, clerk))
	company, user := id(`INSERT INTO companies(code,name) VALUES('DI285','x') RETURNING id`), id(`INSERT INTO users(email,password_hash) VALUES('di285@example.test','x') RETURNING id`)
	const file = `INSERT INTO data_imports(company_id,kind,file_name,content,uploaded_by,taken_at,rows_new,rows_changed,rows_same) VALUES($1,'units','x.csv',$3,$2,$4,$5,$5,$5) RETURNING id`
	id(file, company, user, []byte("x"), nil, nil)
	id(file, company, user, nil, "2026-01-01", 1)
	for _, wrong := range [][]any{{nil, nil, nil}, {[]byte("x"), "2026-01-01", 1}, {nil, "2026-01-01", nil}} {
		_, err := tx.Exec(ctx, `SAVEPOINT before`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, file, append([]any{company, user}, wrong...)...)
		require.ErrorContains(t, err, "data_imports_waits_or_is_done")
		_, err = tx.Exec(ctx, `ROLLBACK TO before`)
		require.NoError(t, err)
	}
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
