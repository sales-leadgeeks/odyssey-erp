//go:build integration

package main

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPagesNameTheCurrencyOfTheirMoney: the ledger of a company is in its own currency, and a statement in
// that of the account.
func TestPagesNameTheCurrencyOfTheirMoney(t *testing.T) {
	f := newApprovalSuite(t, "full")
	company, _, _ := f.httpSuite.company("SGD")
	f.exec(`UPDATE companies SET base_currency='SGD' WHERE id=$1`, company)
	user, c := f.everything("accountant", company)
	number := f.suffix[len(f.suffix)-9:]
	cash := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Cash','ASSET',$2) RETURNING id`, "Q"+number, company)
	sales := f.id(`INSERT INTO accounts(code,name,type,company_id) VALUES($1,'Sales','REVENUE',$2) RETURNING id`, "R"+number, company)
	journal := f.id(`INSERT INTO journal_entries(number,period_id,date,source_module,memo,posted_by,company_id) SELECT (SELECT COALESCE(MAX(number),0)+1 FROM journal_entries),(SELECT id FROM periods ORDER BY id LIMIT 1),CURRENT_DATE,'MANUAL','x',$1,$2 RETURNING id`, user, company)
	f.exec(`INSERT INTO journal_lines(je_id,account_id,debit,credit) VALUES($1,$2,1234.5,0),($1,$3,0,1234.5)`, journal, cash, sales)
	bank := f.id(`INSERT INTO bank_accounts(company_id,name,account_number,currency,gl_account_id) VALUES($1,'Main','1','USD',$2) RETURNING id`, company, cash)
	statement := f.id(`INSERT INTO bank_statements(bank_account_id,statement_date,starting_balance,ending_balance,status) VALUES($1,CURRENT_DATE,1,1234.5,'DRAFT') RETURNING id`, bank)
	f.exec(`INSERT INTO bank_statement_lines(statement_id,trx_date,description,amount) VALUES($1,CURRENT_DATE,'x',1233.5)`, statement)
	category := f.id(`INSERT INTO fixed_asset_categories(company_id,code,name,asset_account_id,accumulated_depreciation_account_id,depreciation_expense_account_id,useful_life_months) VALUES($1,'V','V',$2,$2,$3,12) RETURNING id`, company, cash, sales)
	f.exec(`INSERT INTO fixed_assets(company_id,category_id,number,name,acquisition_date,in_service_date,acquisition_cost,residual_value,useful_life_months) VALUES($1,$2,$3,'Van',CURRENT_DATE,CURRENT_DATE,1234.5,0,12)`, company, category, "FA"+f.suffix)

	kind := f.id(`INSERT INTO categories(code,name,company_id) VALUES($1,$1,$2) RETURNING id`, "K"+f.suffix, company)
	unit := f.id(`INSERT INTO units(code,name) VALUES($1,$1) RETURNING id`, "U"+f.suffix)
	product := f.id(`INSERT INTO products(sku,name,category_id,unit_id,price,company_id) VALUES($1,'Bolt',$2,$3,1,$4) RETURNING id`, "P"+f.suffix, kind, unit, company)
	f.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,10,5)`, f.warehouse(company, "W"), product)

	for path, currency := range map[string]string{
		fmt.Sprintf("/accounting/journals/%d", journal):           "SGD",
		"/accounting/fixed-assets":                                "SGD",
		"/inventory/valuation":                                    "SGD",
		"/accounting/banks/statements":                            "USD",
		fmt.Sprintf("/accounting/banks/statements/%d", statement): "USD",
	} {
		w := c.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, path)
		require.Contains(t, w.Body.String(), currency+" ", path)
		require.NotContains(t, w.Body.String(), "IDR ", path)
	}
}
