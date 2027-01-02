//go:build integration

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// TestRealisticAnswersHaveWhatWasRead: a part of a document that a statement calls otherwise than its type would be empty,
// or missing, and nobody would hear of it.
func TestRealisticAnswersHaveWhatWasRead(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer pool.Close()
	h := NewHandler(pool, nil, nil)
	again := func(v any) (out any) {
		t.Helper()
		text, err := json.Marshal(v)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(text, &out))
		return out
	}
	tables := map[string]string{"/sales-orders": "sales_orders", "/deliveries": "delivery_orders", "/invoices": "ar_invoices", "/credit-notes": "ar_credit_notes", "/payments": "ar_payments", "/purchase-orders": "pos",
		"/goods-receipts": "grns", "/supplier-invoices": "ap_invoices", "/supplier-payments": "ap_payments", "/products": "products", "/customers": "customers", "/suppliers": "suppliers", "/projects": "projects"}
	require.Len(t, kinds, len(tables))
	for _, k := range kinds {
		t.Run(k.Event, func(t *testing.T) {
			rows, err := pool.Query(t.Context(), `SELECT r.id,COALESCE(r.company_id,(SELECT MIN(id) FROM companies)) FROM `+tables[k.Path]+` r ORDER BY r.id%7,r.id LIMIT 300`)
			require.NoError(t, err)
			records, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ ID, Company int64 }])
			require.NoError(t, err)
			require.NotEmpty(t, records)
			parts := 0
			for _, r := range records {
				rows, err := pool.Query(t.Context(), k.one, r.Company, r.ID)
				require.NoError(t, err)
				read, err := pgx.CollectExactlyOneRow(rows, pgx.RowToMap)
				require.NoError(t, err)
				found, _, count, err := k.read(t.Context(), h, k.one, r.Company, r.ID)
				require.NoError(t, err)
				require.Equal(t, 1, count)
				answer := again(found).(map[string]any)
				require.Len(t, answer, len(read))
				for column, value := range read {
					if _, isTime := value.(time.Time); !isTime {
						require.Equal(t, again(value), answer[column], "%s of %d", column, r.ID)
					}
					if several, ok := value.([]any); ok {
						parts += len(several)
					}
				}
				if k.list == "" {
					continue
				}
				// In the list it is the same, without its parts.
				args := []any{r.Company, time.Now().Add(time.Hour), found.(interface{ place() place }).place().at, r.ID - 1, listSize}
				if len(k.Statuses) > 0 {
					args = append(args, nil)
				}
				listed, _, count, err := k.read(t.Context(), h, k.list, args...)
				require.NoError(t, err)
				require.NotZero(t, count)
				first := again(listed).([]any)[0].(map[string]any)
				for column, value := range first {
					require.Equal(t, answer[column], value, "%s of %d in the list", column, r.ID)
				}
				for column := range answer {
					if _, ok := first[column]; !ok {
						_, several := read[column].([]any)
						require.True(t, several, "%s is not in the list", column)
					}
				}
			}
			t.Logf("%d records with %d parts", len(records), parts)
			require.True(t, parts > 0 || k.Path == "/customers" || k.Path == "/suppliers" || k.Path == projectsPath || k.Path == "/products", "lines")
		})
	}
}

// TestAnotherUserOfTheDatabaseWrites: PostgreSQL says that, but not since when, so nobody knows where a list ends.
func TestAnotherUserOfTheDatabaseWrites(t *testing.T) {
	config, err := pgxpool.ParseConfig(os.Getenv("PG_DSN"))
	require.NoError(t, err)
	super, err := pgxpool.NewWithConfig(t.Context(), config)
	require.NoError(t, err)
	defer super.Close()
	role := fmt.Sprint("program_", time.Now().UnixNano())
	do := func(statement string) {
		t.Helper()
		_, err := super.Exec(context.Background(), statement)
		require.NoError(t, err)
	}
	do(`CREATE ROLE ` + role)
	defer do(`DROP ROLE ` + role)
	plain := config.Copy()
	plain.AfterConnect = func(ctx context.Context, c *pgx.Conn) error {
		_, err := c.Exec(ctx, `SET ROLE `+role)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), plain)
	require.NoError(t, err)
	defer pool.Close()
	h := NewHandler(pool, nil, nil)

	_, err = h.changedBefore(t.Context())
	require.NoError(t, err)
	tx, err := super.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	var began time.Time
	require.NoError(t, tx.QueryRow(t.Context(), `SELECT NOW()`).Scan(&began))
	_, err = h.changedBefore(t.Context())
	require.NoError(t, err, "it only reads, as a backup does")
	_, err = tx.Exec(t.Context(), `SELECT pg_current_xact_id()`)
	require.NoError(t, err)
	_, err = h.changedBefore(t.Context())
	require.ErrorIs(t, err, errNotNow)
	w := httptest.NewRecorder()
	apiError(w, err)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.NotEmpty(t, w.Header().Get("Retry-After"))

	do(`GRANT pg_read_all_stats TO ` + role)
	limit, err := h.changedBefore(t.Context())
	require.NoError(t, err)
	require.Equal(t, began, limit)
	require.NoError(t, tx.Commit(t.Context()))
	limit, err = h.changedBefore(t.Context())
	require.NoError(t, err)
	require.Greater(t, limit, began)
}
