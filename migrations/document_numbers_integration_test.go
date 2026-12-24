//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDocumentNumbersContinueAndMayRepeatAcrossCompanies starts from the
// documents the earlier release numbered.
func TestDocumentNumbersContinueAndMayRepeatAcrossCompanies(t *testing.T) {
	const name, unique = "000152_document_numbers", "000155_delivery_orders_company_number"
	tx, run := rewind(t, unique, name)
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	next := func(company int64) string {
		t.Helper()
		var v string
		require.NoError(t, tx.QueryRow(ctx, `SELECT generate_delivery_order_number($1, '2071-03-09')`, company).Scan(&v))
		return v
	}
	user := id(`SELECT MIN(id) FROM users`)
	company := func(code string) (int64, func(number string) error) {
		c := id(`INSERT INTO companies(code,name) VALUES($1,$1) RETURNING id`, code)
		branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,$2,$2) RETURNING id`, c, code)
		warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,$2,$2) RETURNING id`, branch, code)
		customer := id(`INSERT INTO customers(company_id,code,name,created_by) VALUES($1,$2,$2,$3) RETURNING id`, c, code, user)
		order := id(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,currency,created_by) VALUES('SO-'||$4,$1,$2,'2071-03-01','IDR',$3) RETURNING id`, c, customer, user, code)
		return c, func(number string) error {
			// In a savepoint, so that a refused number does not end the test.
			nested, err := tx.Begin(ctx)
			require.NoError(t, err)
			if _, err = nested.Exec(ctx, `INSERT INTO delivery_orders(doc_number,company_id,sales_order_id,warehouse_id,customer_id,delivery_date,created_by) VALUES($1,$2,$3,$4,$5,'2071-03-09',$6)`, number, c, order, warehouse, customer, user); err != nil {
				require.NoError(t, nested.Rollback(ctx))
				return err
			}
			return nested.Commit(ctx)
		}
	}
	a, deliverA := company("NUM152A")
	b, deliverB := company("NUM152B")
	require.NoError(t, deliverA("DO-207103-00007"))
	require.Equal(t, "DO-207103-00002", next(a), "it counted the rows")
	require.Error(t, deliverB("DO-207103-00007"), "and refused the number to everybody else")
	// Sales orders were counted by a longer period.
	_, err := tx.Exec(ctx, `INSERT INTO document_sequences(company_id,doc_type,period,seq) VALUES($1,'SO','207103',41)`, a)
	require.NoError(t, err)
	counted := func(period string) int64 {
		return id(`SELECT seq FROM document_sequences WHERE company_id=$1 AND doc_type='SO' AND period=$2`, a, period)
	}

	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, run(unique+".up.sql"))
	require.EqualValues(t, 41, counted("7103"))
	require.Equal(t, "DO-207103-00008", next(a))
	require.Equal(t, "DO-207103-00001", next(b))
	require.NoError(t, deliverB("DO-207103-00007"))

	// The earlier release goes on counting where this one stopped.
	id(`UPDATE document_sequences SET seq=43 WHERE company_id=$1 AND doc_type='SO' AND period='7103' RETURNING seq`, a)
	require.NoError(t, run(name+".down.sql"))
	require.EqualValues(t, 43, counted("207103"))
	require.ErrorContains(t, run(unique+".down.sql"), "delivery order numbers used by more than one company: DO-207103-00007")
}

func TestStockTransactionsGetTheCompanyOfTheirWarehouse(t *testing.T) {
	const name = "000161_stock_documents"
	tx, run := rewind(t, name)
	ctx := context.Background()
	id := func(query string, args ...any) int64 {
		t.Helper()
		var v int64
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	company := id(`INSERT INTO companies(code,name) VALUES('STK153','x') RETURNING id`)
	branch := id(`INSERT INTO branches(company_id,code,name) VALUES($1,'STK153','x') RETURNING id`, company)
	warehouse := id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'STK153','x') RETURNING id`, branch)
	known := id(`INSERT INTO inventory_tx(code,tx_type,warehouse_id) VALUES('STK153-1','IN',$1) RETURNING id`, warehouse)
	lost := id(`INSERT INTO inventory_tx(code,tx_type) VALUES('STK153-2','IN') RETURNING id`)
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, company, id(`SELECT company_id FROM inventory_tx WHERE id=$1`, known))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM inventory_tx WHERE id=$1 AND company_id IS NULL`, lost))
	require.NoError(t, run(name+".down.sql"))
}
