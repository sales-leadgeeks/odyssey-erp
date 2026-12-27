//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	freightCosts   = "000237_freight_costs"
	withoutReaders = "000238_freight_without_readers"
)

// withoutFreight empties what the release before 000237 has no place for.
func withoutFreight(exec func(string, ...any)) {
	for _, statement := range []string{`UPDATE trip_costs SET freight_charge_id=NULL`, `DELETE FROM freight_allocations`, `DELETE FROM freight_charge_goods`, `DELETE FROM ap_invoice_lines WHERE freight_charge_id IS NOT NULL`,
		`UPDATE freight_charges SET status='CALCULATED',po_id=NULL,trip_id=NULL`, `UPDATE products SET weight_kg=NULL`, `UPDATE rate_cards SET minimum_charge=NULL`} {
		exec(statement)
	}
}

// TestFreightChargesOfAnEarlierRelease: what it called invoiced was in no ledger, and is set aside. What brings goods to
// customers is an expense.
func TestFreightChargesOfAnEarlierRelease(t *testing.T) {
	tx, run := rewind(t)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	text := func(query string, args ...any) (v string) {
		t.Helper()
		require.NoError(t, tx.QueryRow(ctx, query, args...).Scan(&v), query)
		return v
	}
	refused := func(query string, args ...any) {
		t.Helper()
		exec("SAVEPOINT attempt")
		_, err := tx.Exec(ctx, query, args...)
		require.Error(t, err, query)
		exec("ROLLBACK TO attempt")
	}
	withoutFreight(exec)
	for _, name := range []string{withoutReaders, freightCosts} {
		require.NoError(t, run(name+".down.sql"), name)
	}

	const company, somebody = `(SELECT id FROM companies WHERE code='FREIGHT')`, `(SELECT MIN(id) FROM users)`
	exec(`INSERT INTO companies(code,name) VALUES('FREIGHT','Freight'),('ELSEWHERE','Elsewhere')`)
	exec(`INSERT INTO suppliers(code,name,company_id) SELECT 'S',code,id FROM companies WHERE code IN ('FREIGHT','ELSEWHERE')`)
	exec(`INSERT INTO pos(number,supplier_id,status,company_id) SELECT 'P',s.id,'APPROVED',s.company_id FROM suppliers s JOIN companies c ON c.id=s.company_id WHERE c.code IN ('FREIGHT','ELSEWHERE')`)
	exec(`INSERT INTO shipments(company_id,shipment_number,status,shipment_type,created_by,po_id) SELECT ` + company + `,n,'DRAFT','DELIVERY',` + somebody + `,CASE WHEN n='IN' THEN (SELECT id FROM pos WHERE company_id=` + company + `) END FROM (VALUES ('IN'),('OUT')) t(n)`)
	exec(`INSERT INTO freight_charges(company_id,shipment_id,origin_city,destination_city,base_charge,freight_total,currency,status,created_by,created_at)
		SELECT s.company_id,s.id,t.n,'X',5,5,'IDR',t.status,` + somebody + `,t.day::timestamptz FROM (VALUES ('A','IN','CALCULATED','2026-03-05'),('B','OUT','CALCULATED','2026-03-06'),('C','IN','INVOICED','2026-04-01'),('D','OUT','PAID','2026-04-02')) t(n,shipment,status,day)
		JOIN shipments s ON s.company_id=` + company + ` AND s.shipment_number=t.shipment ORDER BY t.n`)
	require.NoError(t, run(freightCosts+".up.sql"))
	require.Equal(t, "A FRC-2603-00001 CALCULATED GOODS f, B FRC-2603-00002 CALCULATED EXPENSE f, C FRC-2604-00001 CANCELLED GOODS t, D FRC-2604-00002 CANCELLED EXPENSE t",
		text(`SELECT STRING_AGG(CONCAT_WS(' ',origin_city,number,status,purpose,reason LIKE '%never in the ledger'),', ' ORDER BY origin_city) FROM freight_charges WHERE company_id=`+company))
	refused(`UPDATE freight_charges SET status='INVOICED' WHERE origin_city='A' AND company_id=` + company)
	refused(`UPDATE freight_charges SET status='POSTED' WHERE origin_city='A' AND company_id=` + company)
	refused(`UPDATE freight_charges SET tax_pct='NaN' WHERE company_id=` + company)
	refused(`UPDATE freight_charges SET po_id=(SELECT o.id FROM pos o JOIN companies c ON c.id=o.company_id WHERE c.code='ELSEWHERE') WHERE origin_city='A' AND company_id=` + company)

	// Going back says what would be lost, and stops for what is in the ledger.
	exec(`UPDATE freight_charges SET po_id=(SELECT id FROM pos WHERE company_id=` + company + `) WHERE origin_city='A' AND company_id=` + company)
	exec(`INSERT INTO categories(code,name) VALUES('FREIGHT','x')`)
	exec(`INSERT INTO units(code,name) VALUES('FRT','x')`)
	exec(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id,weight_kg) SELECT 'P','P',c.id,u.id,1,` + company + `,2 FROM categories c,units u WHERE c.code='FREIGHT' AND u.code='FRT'`)
	exec("SAVEPOINT back")
	err := run(freightCosts + ".down.sql")
	for _, lost := range []string{"what freight charges are for", "weights of products"} {
		require.ErrorContains(t, err, lost)
	}
	exec("ROLLBACK TO back")
	exec(`UPDATE freight_charges SET status='POSTED',base_amount=5,posted_on=CURRENT_DATE,credit_account_id=a.id,cost_account_id=a.id FROM (SELECT MIN(id) AS id FROM accounts) a WHERE origin_city='A' AND company_id=` + company)
	exec("SAVEPOINT back")
	require.ErrorContains(t, run(freightCosts+".down.sql"), "in the ledger")
	exec("ROLLBACK TO back")
	withoutFreight(exec)
	exec(`UPDATE freight_charges SET status='CANCELLED' WHERE origin_city='C'`)
	require.NoError(t, run(freightCosts+".down.sql"))
	require.Equal(t, "INVOICED", text(`SELECT status FROM freight_charges WHERE origin_city='C' AND company_id=`+company), "the earlier release leaves it alone")
	require.NoError(t, run(freightCosts+".up.sql"))
}

// TestOldRatesOfCarriersBecomeRateCards that somebody has to put in use, and a table that is not empty is not dropped.
func TestOldRatesOfCarriersBecomeRateCards(t *testing.T) {
	tx, run := rewind(t, withoutReaders)
	ctx := context.Background()
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := tx.Exec(ctx, query, args...)
		require.NoError(t, err, query)
	}
	const company = `(SELECT id FROM companies WHERE code='RATES')`
	exec(`INSERT INTO companies(code,name) VALUES('RATES','Rates')`)
	exec(`INSERT INTO carriers(company_id,carrier_name,carrier_code,created_by,updated_by) SELECT ` + company + `,'C','C',MIN(id),MIN(id) FROM users`)
	exec(`INSERT INTO carrier_rate_cards(company_id,carrier_id,route_from_city,route_to_city,weight_from,weight_to,volume_from,volume_to,rate_per_unit,rate_unit,currency,effective_from,minimum_charge,fuel_surcharge_pct)
		SELECT company_id,id,'Jakarta',t.unit,0,100,0,1,12.5,t.unit,'IDR','2026-01-01',t.least,t.fuel FROM carriers,(VALUES ('KG',50,7.5),('CBM',NULL,NULL),('SHIPMENT',NULL,0)) t(unit,least,fuel) WHERE company_id=` + company)

	exec("SAVEPOINT filled")
	exec(`INSERT INTO logistics_route_optimization_jobs(company_id,trip_id,status,engine) VALUES(1,1,'x','x')`)
	require.ErrorContains(t, run(withoutReaders+".up.sql"), "logistics_route_optimization_jobs has rows")
	exec("ROLLBACK TO filled")

	require.NoError(t, run(withoutReaders+".up.sql"))
	var cards string
	require.NoError(t, tx.QueryRow(ctx, `SELECT STRING_AGG(CONCAT_WS(' ',destination_city,TRIM_SCALE(base_rate),COALESCE(TRIM_SCALE(per_kg_rate)::text,'-'),COALESCE(TRIM_SCALE(per_cbm_rate)::text,'-'),COALESCE(TRIM_SCALE(minimum_charge)::text,'-'),is_active,
		COALESCE((SELECT TRIM_SCALE(surcharge_percent)::text FROM rate_surcharges s WHERE s.rate_card_id=r.id),'-')),', ' ORDER BY destination_city) FROM rate_cards r WHERE company_id=`+company).Scan(&cards))
	require.Equal(t, "CBM 0 - 12.5 - f -, KG 0 12.5 - 50 f 7.5, SHIPMENT 12.5 - - - f -", cards)
	require.NoError(t, run(withoutReaders+".down.sql"))
	require.NoError(t, run(withoutReaders+".up.sql"))
}
