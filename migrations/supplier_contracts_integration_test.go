//go:build integration

package migrations

import (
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
	tx, run := rewind(t, "000249_supplier_scores", name)
	s := newSupplied(t, tx, "SC248")
	for i, status := range []string{"ACTIVE", "DRAFT", "EXPIRED"} {
		s.exec(`INSERT INTO supplier_contracts(company_id,supplier_id,version,status,currency,effective_from,effective_to,renewal_notice_days,expiry_notification_sent,created_by,created_at) VALUES($1,$2,$3,$4,'IDR','2026-01-01','2026-12-31',$5,$6,$7,'2026-01-31 20:00+00')`,
			s.company, s.supplier, i+1, status, []int{30, -5, 5000}[i], status == "EXPIRED", s.user)
	}
	line := s.id(`INSERT INTO contract_price_lines(contract_id,product_id,unit_price) SELECT MIN(id),$2,10 FROM supplier_contracts WHERE company_id=$1 RETURNING id`, s.company, s.product)

	require.NoError(t, run(name+".up.sql"))
	contracts := func(columns string) string {
		return s.text(`SELECT STRING_AGG(CONCAT_WS(' ',`+columns+`),'; ' ORDER BY id) FROM supplier_contracts WHERE company_id=$1`, s.company)
	}
	require.Equal(t, "CTR-2602-00001 1 ACTIVE 30; CTR-2602-00002 2 DRAFT -5; CTR-2602-00003 3 EXPIRED 5000 2026-12-31", contracts("number,version,status,renewal_notice_days,notice_for"), "the day of Jakarta counts")
	require.Equal(t, "t", s.text(`SELECT BOOL_AND(changed_by=created_by)::text FROM supplier_contracts WHERE company_id=$1`, s.company)[:1])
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
	tx, run := rewind(t, name)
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
