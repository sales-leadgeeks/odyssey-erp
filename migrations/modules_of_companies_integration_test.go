//go:build integration

package migrations

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestModulesStayAsTheyWere000298: a row that somebody put in by hand does not take a module away.
func TestModulesStayAsTheyWere000298(t *testing.T) {
	const name = "000298_modules_of_companies"
	tx, run := rewind(t, name)
	uses := func(module string) (yes bool) {
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT company_uses((SELECT MAX(id) FROM companies),$1)`, module).Scan(&yes))
		return yes
	}
	_, err := tx.Exec(t.Context(), `INSERT INTO companies(code,name) VALUES($1,'x')`, fmt.Sprint("MO", time.Now().UnixNano()))
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `INSERT INTO company_module_features(company_id,module) SELECT MAX(id),'cmms' FROM companies`)
	require.NoError(t, err)
	require.NoError(t, run(name+".up.sql"))
	require.True(t, uses("cmms"))
	require.True(t, uses("qms"))
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
