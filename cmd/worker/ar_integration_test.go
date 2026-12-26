//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	"github.com/odyssey-erp/odyssey-erp/internal/fx"
)

// TestTheWorkerBooksThePaymentsItRegisters: an online payment reaches the ledger
// like one that somebody enters.
func TestTheWorkerBooksThePaymentsItRegisters(t *testing.T) {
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
	company := id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, "W"+suffix)
	customer := id(`INSERT INTO customers(company_id,code,name,created_by) VALUES($1,$2,'x',$3) RETURNING id`, company, "W"+suffix, user)
	invoice := id(`INSERT INTO ar_invoices(number,customer_id,currency,subtotal,total,status,due_at,posted_at) VALUES($1,$2,'IDR',1000,1000,'POSTED',CURRENT_DATE,NOW()) RETURNING id`, "W"+suffix, customer)
	for _, key := range []string{"ar.payment.cash", "ar.payment.ar"} {
		account := id(`INSERT INTO accounts(code,name,type) VALUES($1,'x','ASSET') RETURNING id`, key[len(key)-2:]+suffix[8:])
		_, err := pool.Exec(t.Context(), `INSERT INTO account_mappings(module,key,account_id) VALUES('AR',$1,$2) ON CONFLICT (module, key, company_id) DO NOTHING`, key, account)
		require.NoError(t, err)
	}
	service := newWorkerARService(pool, nil, fx.Resolver{Repo: fx.NewRepository(pool)})
	payment, err := service.RegisterARPayment(t.Context(), company, ar.CreateARPaymentInput{Number: "W" + suffix, Currency: "IDR", Amount: 1000, PaidAt: time.Now(), Method: "online", CreatedBy: user,
		// Two halves for the same invoice are one allocation.
		Allocations: []ar.PaymentAllocationInput{{ARInvoiceID: invoice, Amount: 400}, {ARInvoiceID: invoice, Amount: 600.004}}})
	require.NoError(t, err)
	require.EqualValues(t, 1000, id(`SELECT SUM(l.debit)::bigint FROM source_links s JOIN journal_lines l ON l.je_id=s.je_id WHERE s.module='AR.PAYMENT' AND s.ref_id=$1`, uuid.NewSHA1(uuid.Nil, fmt.Appendf(nil, "ARPAY:%d", payment.ID))))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM ar_payment_allocations WHERE ar_payment_id=$1 AND amount=1000`, payment.ID))
	require.EqualValues(t, 1, id(`SELECT COUNT(*) FROM ar_invoices WHERE id=$1 AND status='PAID'`, invoice))
}
