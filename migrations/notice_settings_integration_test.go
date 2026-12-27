//go:build integration

package migrations

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestNoticeSettingsComeAndGo: no company has any until somebody chooses, and the days are a number that makes sense.
func TestNoticeSettingsComeAndGo(t *testing.T) {
	const name = "000256_notice_settings"
	tx, run := rewind(t, name)
	ctx := context.Background()
	var company, user, n int64
	at := fmt.Sprint(time.Now().UnixNano())
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "NS"+at).Scan(&company))
	require.NoError(t, tx.QueryRow(ctx, `INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, at+"@example.test").Scan(&user))
	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, tx.QueryRow(ctx, `SELECT COUNT(*) FROM notice_settings`).Scan(&n))
	require.Zero(t, n)
	for _, days := range []int{-1, 61} {
		_, err := tx.Exec(ctx, `SAVEPOINT before`)
		require.NoError(t, err)
		_, err = tx.Exec(ctx, `INSERT INTO notice_settings(company_id,days_ahead,changed_by) VALUES($1,$2,$3)`, company, days, user)
		require.ErrorContains(t, err, "days_ahead")
		_, err = tx.Exec(ctx, `ROLLBACK TO before`)
		require.NoError(t, err)
	}
	_, err := tx.Exec(ctx, `INSERT INTO notice_settings(company_id,days_ahead,changed_by) VALUES($1,0,$2)`, company, user)
	require.NoError(t, err)
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
