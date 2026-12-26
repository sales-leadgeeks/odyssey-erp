//go:build integration

package migrations

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// supplied is a company with a supplier and an order, inside the transaction of a test of a migration.
type supplied struct {
	t                                       *testing.T
	tx                                      pgx.Tx
	company, user, supplier, product, order int64
}

func newSupplied(t *testing.T, tx pgx.Tx, code string) *supplied {
	s := &supplied{t: t, tx: tx}
	s.company = s.id(`INSERT INTO companies(code,name) VALUES($1,'x') RETURNING id`, code)
	s.user = s.id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, code+"@example.test")
	s.supplier = s.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,'x',$2) RETURNING id`, code, s.company)
	unit, kind := s.id(`INSERT INTO units(code,name) VALUES($1,'x') RETURNING id`, code), s.id(`INSERT INTO categories(code,name,company_id) VALUES($1,'x',$2) RETURNING id`, code, s.company)
	s.product = s.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'x',$2,$3,1,$4) RETURNING id`, code, kind, unit, s.company)
	s.order = s.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'APPROVED',$3) RETURNING id`, code, s.supplier, s.company)
	s.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,1,1)`, s.order, s.product)
	return s
}

func (s *supplied) id(query string, args ...any) (out int64) {
	s.t.Helper()
	require.NoError(s.t, s.tx.QueryRow(s.t.Context(), query, args...).Scan(&out), query)
	return out
}

func (s *supplied) text(query string, args ...any) (out string) {
	s.t.Helper()
	require.NoError(s.t, s.tx.QueryRow(s.t.Context(), query, append([]any{pgx.QueryExecModeExec}, args...)...).Scan(&out), query)
	return out
}

func (s *supplied) exec(query string, args ...any) {
	s.t.Helper()
	_, err := s.tx.Exec(s.t.Context(), query, append([]any{pgx.QueryExecModeExec}, args...)...)
	require.NoError(s.t, err, query)
}

// refuses says that the database does not take something, and goes on.
func (s *supplied) refuses(query string, args ...any) {
	s.t.Helper()
	s.exec(`SAVEPOINT try`)
	_, err := s.tx.Exec(s.t.Context(), query, append([]any{pgx.QueryExecModeExec}, args...)...)
	require.Error(s.t, err, query)
	s.exec(`ROLLBACK TO SAVEPOINT try`)
}

// TestSupplierContractsBeforeAndAfter000248: contracts of the earlier release get numbers and stay what they were, and
// going back counts versions by supplier again.
func TestSupplierContractsBeforeAndAfter000248(t *testing.T) {
	const name = "000248_supplier_contracts"
	tx, run := rewind(t, "000251_drop_price_history", "000250_requests_for_quotation", "000249_supplier_scores", name)
	s := newSupplied(t, tx, "SC248")
	for i, status := range []string{"ACTIVE", "DRAFT", "EXPIRED"} {
		s.exec(`INSERT INTO supplier_contracts(company_id,supplier_id,version,status,currency,effective_from,effective_to,renewal_notice_days,expiry_notification_sent,created_by,created_at) VALUES($1,$2,$3,$4,'IDR','2026-01-01','2026-12-31',$5,$6,$7,'2026-01-31 20:00+00')`,
			s.company, s.supplier, i+1, status, []int{30, -5, 5000}[i], status == "EXPIRED", s.user)
	}
	// Three people have made and changed an order that is a draft, one of them twice; another order is approved.
	draft := s.id(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES('DRAFT248',$1,'DRAFT',$2) RETURNING id`, s.supplier, s.company)
	second := s.id(`INSERT INTO users(email,password_hash) VALUES('second248@example.test','x') RETURNING id`)
	wrote := `INSERT INTO audit_logs(actor_id,action,entity,entity_id) VALUES($1,$2,$3,$4::bigint::text)`
	s.exec(wrote, s.user, "PO_CREATE", "procurement", draft)
	s.exec(wrote, second, "PO_EDIT", "procurement", draft)
	s.exec(wrote, second, "PO_EDIT", "procurement", draft)
	s.exec(wrote, 1, "PR_CREATE", "procurement", draft) // a request with the same number of its row
	s.exec(wrote, s.user, "PO_CREATE", "procurement", s.order)
	line := s.id(`INSERT INTO contract_price_lines(contract_id,product_id,unit_price) SELECT MIN(id),$2,10 FROM supplier_contracts WHERE company_id=$1 RETURNING id`, s.company, s.product)

	require.NoError(t, run(name+".up.sql"))
	contracts := func(columns string) string {
		return s.text(`SELECT STRING_AGG(CONCAT_WS(' ',`+columns+`),'; ' ORDER BY id) FROM supplier_contracts WHERE company_id=$1`, s.company)
	}
	require.Equal(t, "CTR-2602-00001 1 ACTIVE 30; CTR-2602-00002 2 DRAFT -5; CTR-2602-00003 3 EXPIRED 5000 2026-12-31", contracts("number,version,status,renewal_notice_days,notice_for"), "the day of Jakarta counts")
	require.Equal(t, "true", s.text(`SELECT BOOL_AND(changed_by=created_by AND written_by=ARRAY[created_by])::text FROM supplier_contracts WHERE company_id=$1`, s.company))
	require.Equal(t, fmt.Sprintf("{} {%d,%d}", s.user, second), s.text(`SELECT STRING_AGG(written_by::text,' ' ORDER BY id) FROM pos WHERE company_id=$1`, s.company))
	// The next number of the company is a free one, and a second draft of the same contract is refused.
	require.Equal(t, "CTR-2602-00004", s.text(`SELECT next_document_number('supplier_contracts','number',$1::bigint,'CTR','2602',5)`, s.company))
	version := `INSERT INTO supplier_contracts(company_id,supplier_id,number,version,replaces_id,status,currency,effective_from,effective_to,created_by) SELECT company_id,supplier_id,number,$2::int,id,$3::text,'IDR','2027-01-01','2027-01-01',created_by FROM supplier_contracts WHERE company_id=$1 AND version=1`
	s.exec(version, s.company, 2, "DRAFT")
	s.refuses(version, s.company, 3, "APPROVAL")
	s.exec(version, s.company, 4, "CANCELLED")
	s.refuses(`UPDATE supplier_contracts SET company_id=1 WHERE company_id=$1 AND version=2`, s.company)
	s.refuses(`UPDATE contract_price_lines SET agreed_quantity=1,agreed_value=1 WHERE id=$1`, line)
	s.refuses(`UPDATE contract_price_lines SET agreed_quantity='NaN' WHERE id=$1`, line)
	s.refuses(`INSERT INTO procurement_settings(company_id,contract_rule,updated_by) VALUES($1,'MAYBE',$2)`, s.company, s.user)
	s.exec(`UPDATE po_lines SET contract_line_id=$1 WHERE po_id=$2`, line, s.order)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "1 ACTIVE 2026-12-31; 2 DRAFT 2026-12-31; 4 EXPIRED 2026-12-31; 3 DRAFT 2027-01-02; 5 TERMINATED 2027-01-02", contracts("version,status,effective_to"))
	require.NoError(t, run(name+".up.sql"), "and forward again")
}

// TestSupplierScoresBeforeAndAfter000249: scorecards that programs made stay as they are, and going back keeps what was
// published.
func TestSupplierScoresBeforeAndAfter000249(t *testing.T) {
	const name = "000249_supplier_scores"
	tx, run := rewind(t, "000251_drop_price_history", "000250_requests_for_quotation", name)
	s := newSupplied(t, tx, "SS249")
	s.exec(`INSERT INTO supplier_scorecards(company_id,supplier_id,version,period_start,period_end,created_by) VALUES($1,$2,1,'2026-01-01','2026-03-31',$3)`, s.company, s.supplier, s.user)
	s.exec(`INSERT INTO procurement_settings(company_id,contract_rule,updated_by) VALUES($1,'STOP',$2)`, s.company, s.user)
	cards := func(columns string) string {
		return s.text(`SELECT STRING_AGG(CONCAT_WS(' ',`+columns+`),'; ' ORDER BY version) FROM supplier_scorecards WHERE company_id=$1`, s.company)
	}
	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "1 DRAFT 0.00 [] none", cards("version,status,overall_score,facts,COALESCE(month::text,'none')"))
	require.Equal(t, "STOP 35 25 20 10 10", s.text(`SELECT CONCAT_WS(' ',contract_rule,weight_delivery,weight_quality,weight_price,weight_answers,weight_judgement) FROM procurement_settings WHERE company_id=$1`, s.company))
	s.refuses(`UPDATE procurement_settings SET weight_price=21 WHERE company_id=$1`, s.company)
	add := `INSERT INTO supplier_scorecards(company_id,supplier_id,version,period_start,period_end,month,status,published_by,overall_score) VALUES($1,$2,$3::int,$4::date,$4::date,$4::date,$5,$6::bigint,NULL)`
	s.exec(add, s.company, s.supplier, 2, "2026-04-01", "DRAFT", nil)
	s.exec(add, s.company, s.supplier, 3, "2026-05-01", "PUBLISHED", s.user)
	s.refuses(add, s.company, s.supplier, 4, "2026-05-01", "DRAFT", nil)
	s.refuses(add, s.company, s.supplier, 4, "2026-06-02", "DRAFT", nil)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "1 DRAFT 0.00 t; 3 PUBLISHED 0.00 t", cards("version,status,overall_score,created_by IS NOT NULL"))
	require.NoError(t, run(name+".up.sql"), "and forward again")
}

// TestRequestsForQuotationBeforeAndAfter000250: an award of the earlier release is one of orders, and going back removes
// those that made contracts, but not the contracts.
func TestRequestsForQuotationBeforeAndAfter000250(t *testing.T) {
	const name = "000250_requests_for_quotation"
	tx, run := rewind(t, "000251_drop_price_history", name)
	s := newSupplied(t, tx, "RQ250")
	branch := s.id(`INSERT INTO branches(company_id,code,name) VALUES($1,'RQ250','x') RETURNING id`, s.company)
	warehouse := s.id(`INSERT INTO warehouses(branch_id,code,name) VALUES($1,'RQ250','x') RETURNING id`, branch)
	request := func(number string) int64 {
		return s.id(`INSERT INTO rfqs(company_id,number,status,currency,response_due_at,created_by) VALUES($1,$2,'AWARDED','IDR',NOW(),$3) RETURNING id`, s.company, number, s.user)
	}
	old := request("OLD")
	s.exec(`INSERT INTO rfq_suppliers(rfq_id,supplier_id) VALUES($1,$2)`, old, s.supplier)
	s.exec(`INSERT INTO rfq_awards(rfq_id,company_id,status,expected_warehouse_id,created_by) VALUES($1,$2,'APPROVED',$3,$4)`, old, s.company, warehouse, s.user)

	require.NoError(t, run(name+".up.sql"))
	require.Equal(t, "ORDER {}", s.text(`SELECT a.kind||' '||s.entered_by::text FROM rfq_awards a JOIN rfq_suppliers s ON s.rfq_id=a.rfq_id WHERE a.company_id=$1`, s.company))
	add := `INSERT INTO rfq_awards(rfq_id,company_id,kind,created_by) VALUES($1,$2,$3,$4) RETURNING id`
	s.refuses(add, request("NOWHERE"), s.company, "ORDER", s.user)
	award := s.id(add, request("NEW"), s.company, "CONTRACT", s.user)
	contract := s.id(`INSERT INTO supplier_contracts(company_id,supplier_id,number,currency,effective_from,created_by,rfq_award_id) VALUES($1,$2,'C','IDR','2026-01-01',$3,$4) RETURNING id`, s.company, s.supplier, s.user, award)

	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "OLD, and C", s.text(`SELECT (SELECT STRING_AGG(r.number,',') FROM rfq_awards a JOIN rfqs r ON r.id=a.rfq_id WHERE a.company_id=$1)||', and '||(SELECT number FROM supplier_contracts WHERE id=$2)`, s.company, contract))
	require.NoError(t, run(name+".up.sql"), "and forward again")
}

// TestPriceHistoryGoes000251: rows that repeat a contract go with the table, and any other stops the migration.
func TestPriceHistoryGoes000251(t *testing.T) {
	const name = "000251_drop_price_history"
	tx, run := rewind(t, name)
	s := newSupplied(t, tx, "PH251")
	contract := s.id(`INSERT INTO supplier_contracts(company_id,supplier_id,number,currency,effective_from,created_by) VALUES($1,$2,'C','IDR','2026-01-01',$3) RETURNING id`, s.company, s.supplier, s.user)
	s.exec(`INSERT INTO contract_price_lines(contract_id,product_id,unit_price) VALUES($1,$2,24000)`, contract, s.product)
	add := `INSERT INTO price_history(company_id,supplier_id,product_id,source_type,source_id,currency,unit_price,quantity,observation_date) VALUES($1,$2,$3,$4,$5,'IDR',24000,1,'2026-01-01')`
	s.exec(add, s.company, s.supplier, s.product, "CONTRACT", contract)
	s.exec(`SAVEPOINT demo`)
	s.exec(add, s.company, s.supplier, s.product, "BID", 7)
	require.ErrorContains(t, run(name+".up.sql"), "save them and empty it first")
	s.exec(`ROLLBACK TO SAVEPOINT demo`)
	// Somebody who reads products for long keeps the table, and so everybody who wants to read them, for five seconds only.
	reader, err := pgx.Connect(t.Context(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	defer func() { _ = reader.Close(context.Background()) }()
	_, err = reader.Exec(t.Context(), `BEGIN; SELECT 1 FROM products LIMIT 1`)
	require.NoError(t, err)
	require.ErrorContains(t, run(name+".up.sql"), "lock timeout")
	_, err = reader.Exec(t.Context(), `ROLLBACK`)
	require.NoError(t, err)
	s.exec(`ROLLBACK TO SAVEPOINT demo`)
	require.NoError(t, run(name+".up.sql"))
	require.NoError(t, run(name+".down.sql"))
	require.Equal(t, "0", s.text(`SELECT COUNT(*)::text FROM price_history`))
	s.refuses(`INSERT INTO price_history(company_id,supplier_id,product_id,source_type,source_id,currency,unit_price,quantity,observation_date) VALUES($1,$2,$3,'BID',1,'IDR','NaN',1,'2026-01-01')`, s.company, s.supplier, s.product)
}
