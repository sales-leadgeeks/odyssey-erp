//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ap"
	"github.com/odyssey-erp/odyssey-erp/internal/finance/credits"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/tax"
)

// TestTheWorkerUsesPlannedAdvances: an invoice that the worker posts after matching uses the advance that somebody has
// planned for it, like one that is posted by hand.
func TestTheWorkerUsesPlannedAdvances(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	suffix := fmt.Sprint(time.Now().UnixNano())
	id := func(query string, args ...any) (v int64) {
		t.Helper()
		require.NoError(t, pool.QueryRow(context.Background(), query, args...).Scan(&v), query)
		return v
	}
	user := id(`SELECT MIN(id) FROM users`)
	company := id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "V"+suffix)
	supplier := id(`INSERT INTO suppliers(company_id,code,name) VALUES($1,$2,'x') RETURNING id`, company, "V"+suffix)
	accounts := map[string]int64{}
	for i, key := range []string{"ap.advance", "ap.payment.cash", "ap.payment.ap", "ap.invoice.ap", "ap.invoice.expense"} {
		accounts[key] = id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, fmt.Sprint(i, suffix[8:]))
		id(`INSERT INTO account_mappings(module,key,account_id,company_id) VALUES('AP',$1,$2,$3) RETURNING account_id`, key, accounts[key], company)
	}
	service, _, err := newWorkerAPStack(pool, tax.NewService(tax.NewRepository(pool), nil), fx.Resolver{Repo: fx.NewRepository(pool)})
	require.NoError(t, err)
	_, hooks := newWorkerLedger(pool)
	unused := credits.NewService(pool, hooks, nil)
	advance, err := unused.Record(t.Context(), credits.Payable, company, user, credits.Advance{PartyID: supplier, Amount: "400", Day: shared.BusinessToday(), Method: "TRANSFER"})
	require.NoError(t, err)
	invoice := id(`INSERT INTO ap_invoices(number,supplier_id,company_id,currency,subtotal,total,status,due_at) VALUES($1,$2,$3,'IDR',1000,1000,'DRAFT',NOW()) RETURNING id`, "V"+suffix, supplier, company)
	id(`INSERT INTO ap_matching_runs(ap_invoice_id,status,invoice_total,action_recommended) VALUES($1,'MATCHED',1000,'POST') RETURNING id`, invoice)
	require.NoError(t, unused.Plan(t.Context(), credits.Payable, company, user, advance, invoice, "300", ""))
	require.NoError(t, service.PostAPInvoice(t.Context(), ap.PostAPInvoiceInput{CompanyID: company, InvoiceID: invoice, PostedBy: user}))
	require.EqualValues(t, 700, id(`SELECT balance::bigint FROM invoice_balances WHERE side='ap' AND id=$1`, invoice))
	require.EqualValues(t, 100, id(`SELECT open::bigint FROM payment_credits WHERE side='ap' AND id=$1`, advance))
	on := func(key string) int64 {
		return id(`SELECT COALESCE(SUM(l.debit-l.credit),0)::bigint FROM journal_lines l WHERE l.account_id=$1`, accounts[key])
	}
	require.EqualValues(t, 100, on("ap.advance"))
	require.EqualValues(t, -700, on("ap.invoice.ap")+on("ap.payment.ap"))
}
