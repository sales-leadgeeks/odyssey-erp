//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestRangesBeforeAndAfter000209: a range that was stopped early gets the digits of the numbers that it gave out, and
// a rule that ends where the next begins goes on as long as those after it when they are taken back.
func TestRangesBeforeAndAfter000209(t *testing.T) {
	const name = "000209_what_was_before"
	tx, run := rewind(t, name)
	id := func(query string, args ...any) (out int64) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), query, args...).Scan(&out), query)
		return out
	}
	company := id(`INSERT INTO companies(code,name) VALUES('WB209','x') RETURNING id`)
	user := id(`INSERT INTO users(email,password_hash) VALUES('wb209@example.test','x') RETURNING id`)
	numbers := func(prefix string, start, end, next int64) int64 {
		return id(`INSERT INTO tax_invoice_number_ranges(company_id,prefix,range_start,range_end,next_number,effective_from,created_by) VALUES($1,$2,$3,$4,$5,'2026-01-01',$6) RETURNING id`, company, prefix, start, end, next, user)
	}
	whole, stopped, other := numbers("010.", 1, 99999, 1), numbers("020.", 1, 2, 3), numbers("030.", 1, 2, 3)
	ledger := id(`INSERT INTO periods(code,start_date,end_date) VALUES('2003-01','2003-01-01','2003-01-31') RETURNING id`)
	period := id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) VALUES($1,$2,'2003-01','2003-01-01','2003-01-31','OPEN') RETURNING id`, ledger, company)
	month := id(`INSERT INTO tax_periods(company_id,accounting_period_id) VALUES($1,$2) RETURNING id`, company, period)
	version := id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,source_url,source_checksum,created_by) VALUES('VAT','WB209','2003-01-01','x','x',$1) RETURNING id`, user)
	code := id(`INSERT INTO tax_codes(rule_version_id,code,name,tax_kind) VALUES($1,'WB209','x','VAT_OUTPUT') RETURNING id`, version)
	document := func(source int64, number string) {
		id(`INSERT INTO tax_documents(company_id,tax_period_id,source_type,source_id,source_number,source_posted_at,document_kind,direction,tax_number,issue_date,counterparty_name,counterparty_tax_id,taxable_base,vat_amount,gross_amount,sign,tax_code_id,rule_version_id,source_hash,created_by)
			VALUES($1,$2,'AR_INVOICE',$3,'x',NOW(),'INVOICE','OUTPUT',$4,'2003-01-05','x','x',1,1,2,1,$5,$6,'x',$7) RETURNING id`, company, month, source, number, code, version, user)
	}
	document(-1, "020.00001")
	document(-2, "030.7") // not of this range

	digits := func(id int64) (out int) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT digits FROM tax_invoice_number_ranges WHERE id=$1`, id).Scan(&out))
		return out
	}
	// Three rules after another, and one with a gap before it.
	rule := func(code, from, until string) int64 {
		return id(`INSERT INTO tax_rule_versions(rule_kind,version_code,effective_from,effective_to,source_url,source_checksum,created_by,reviewed_by,reviewed_at) VALUES('WITHHOLDING',$1,$2::date,NULLIF($3,'')::date,'x','x',$4,$4,NOW()) RETURNING id`, code, from, until, user)
	}
	rules := []int64{rule("WB1", "1990-01-01", "1990-12-31"), rule("WB2", "1991-01-01", "1991-12-31"), rule("WB3", "1992-01-01", "1994-12-31"), rule("WB4", "1995-02-01", "1995-12-31")}
	ended := func(id int64) (by int64, until string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(t.Context(), `SELECT COALESCE(shortened_by,0),COALESCE(planned_to::text,'-') FROM tax_rule_versions WHERE id=$1`, id).Scan(&by, &until))
		return by, until
	}
	require.NoError(t, run(name+".up.sql"))
	for i, want := range []struct {
		by    int64
		until string
	}{{rules[1], "1994-12-31"}, {rules[2], "1994-12-31"}, {0, "-"}, {0, "-"}} {
		by, until := ended(rules[i])
		require.Equal(t, want.by, by, i)
		require.Equal(t, want.until, until, i)
	}
	require.Equal(t, []int{5, 5, 1}, []int{digits(whole), digits(stopped), digits(other)})
	require.NoError(t, run(name+".down.sql"))
	require.NoError(t, run(name+".up.sql"))
}
