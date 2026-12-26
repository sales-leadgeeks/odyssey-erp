//go:build integration

package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// mapped gives a posting an account of its own, for the time of the test.
func (f *httpSuite) mapped(module, key, kind string) int64 {
	account := f.id(`INSERT INTO accounts(code,name,type) VALUES($1,$2,$3::account_type) RETURNING id`, key[len(key)-4:]+f.suffix[8:], key, kind)
	before := f.id(`SELECT COALESCE((SELECT account_id FROM account_mappings WHERE module=$1 AND key=$2 AND company_id IS NULL),0)`, module, key)
	f.exec(`INSERT INTO account_mappings(module,key,account_id) VALUES($1,$2,$3) ON CONFLICT (module,key,company_id) DO UPDATE SET account_id=$3`, module, key, account)
	f.t.Cleanup(func() {
		_, err := f.pool.Exec(context.Background(), `UPDATE account_mappings SET account_id=$3 WHERE module=$1 AND key=$2 AND company_id IS NULL AND $3>0`, module, key, before)
		require.NoError(f.t, err)
	})
	return account
}

// maintenance is a company with a mechanic, a viewer and an open work order.
type maintenance struct {
	*httpSuite
	company, warehouse, product int64
	mechanic, viewer            *sweepClient
}

func newMaintenance(f *httpSuite) *maintenance {
	company, _, _ := f.company("M")
	f.user("mechanic", company, "cmms.asset.view", "cmms.asset.manage", "cmms.work_order.view", "cmms.work_order.execute", "cmms.work_order.close", "cmms.request.create", "cmms.plan.view", "cmms.plan.manage")
	f.user("viewer", company, "cmms.asset.view", "cmms.work_order.view", "cmms.plan.view")
	m := &maintenance{httpSuite: f, company: company, warehouse: f.warehouse(company, "W"), product: f.product(company, "SEAL"), mechanic: f.signIn("mechanic"), viewer: f.signIn("viewer")}
	m.stock(10, 12.5)
	return m
}

func (m *maintenance) stock(qty, cost float64) {
	m.exec(`INSERT INTO inventory_balances(warehouse_id,product_id,qty,avg_cost) VALUES($1,$2,$3,$4) ON CONFLICT (warehouse_id,product_id) DO UPDATE SET qty=$3,avg_cost=$4`, m.warehouse, m.product, qty, cost)
}

func (m *maintenance) have() string {
	return m.text(`SELECT TRIM_SCALE(qty)||'@'||TRIM_SCALE(avg_cost) FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2`, m.warehouse, m.product)
}

func (m *maintenance) tells(c *sweepClient, path string, form url.Values, want string) {
	m.t.Helper()
	_, said := c.tell(path, form)
	require.Contains(m.t, said, want)
}

func (m *maintenance) order(title string) (int64, string) {
	m.tells(m.mechanic, "/cmms/work-orders", url.Values{"title": {title}, "priority": {"HIGH"}, "category": {"CORRECTIVE"}}, "created")
	id := m.id(`SELECT id FROM work_orders WHERE company_id=$1 AND title=$2`, m.company, title)
	return id, fmt.Sprintf("/cmms/work-orders/%d", id)
}

func (m *maintenance) part(code string, linked bool) int64 {
	form := url.Values{"code": {code}, "name": {"Part " + code}, "unit_of_measure": {"PCS"}}
	if linked {
		form.Set("product_id", fmt.Sprint(m.product))
		form.Set("warehouse_id", fmt.Sprint(m.warehouse))
	}
	m.tells(m.mechanic, "/cmms/spare-parts", form, "Spare part created")
	return m.id(`SELECT id FROM spare_parts WHERE company_id=$1 AND code=$2`, m.company, code)
}

// uses adds a part to a work order, and returns the id of that.
func (m *maintenance) uses(order string, part int64, quantity, cost string) int64 {
	m.tells(m.mechanic, order+"/spare-parts", url.Values{"spare_part_id": {fmt.Sprint(part)}, "quantity": {quantity}, "unit_cost": {cost}}, "Spare part added")
	return m.id(`SELECT MAX(id) FROM work_order_spare_parts WHERE spare_part_id=$1`, part)
}

func (m *maintenance) usage(id int64) string {
	return m.text(`SELECT CASE WHEN issued_at IS NULL THEN 'planned' ELSE 'issued' END||' '||TRIM_SCALE(quantity)||' - '||TRIM_SCALE(returned_quantity)||' at '||TRIM_SCALE(unit_cost)||' = '||TRIM_SCALE(total_cost) FROM work_order_spare_parts WHERE id=$1`, id)
}

// TestSparePartsMoveStock: a part from the stock leaves it when it is issued, once, at the cost of the stock and with its
// journal, and comes back at that cost. A part without a link has a typed cost and moves nothing.
func TestSparePartsMoveStock(t *testing.T) {
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		m := newMaintenance(f)
		other, _, _ := f.company("B")
		f.user("stranger", other, "cmms.work_order.view", "cmms.work_order.execute")
		stranger := f.signIn("stranger")
		spent, stock := f.mapped("INVENTORY", "inventory.maintenance.expense", "EXPENSE"), f.mapped("INVENTORY", "inventory.adjustment.inventory", "ASSET")
		balance := func(account int64) string {
			return f.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1 AND e.company_id=$2 AND e.status='POSTED'`, account, m.company)
		}
		moves := func() int64 {
			return f.id(`SELECT COUNT(*) FROM inventory_tx WHERE warehouse_id=$1 AND ref_module='MAINTENANCE'`, m.warehouse)
		}
		id, order := m.order("Ganti seal")
		seal := m.part("SL", true)
		usage := m.uses(order, seal, "3", "99")
		require.Equal(t, "planned 3 - 0 at 0 = 0", m.usage(usage), "the typed cost does not count")
		page := m.viewer.do(http.MethodGet, order, nil, nil).Body.String()
		require.Contains(t, page, "SL · Part SL")
		require.Contains(t, page, "Cost of the stock when issued")
		require.NotContains(t, page, "/issue", "for whoever only looks")
		issue, back := fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", usage), fmt.Sprintf("/cmms/work-order-spare-parts/%d/return", usage)

		// Nobody has chosen the account: nothing happens, and the page says why.
		f.exec(`UPDATE accounts SET is_active=FALSE WHERE id=$1`, spent)
		m.tells(m.mechanic, issue, nil, "account mapping")
		f.exec(`UPDATE accounts SET is_active=TRUE WHERE id=$1`, spent)
		require.Equal(t, "10@12.5", m.have())
		require.Equal(t, "planned 3 - 0 at 0 = 0", m.usage(usage))

		require.Equal(t, http.StatusForbidden, m.viewer.do(http.MethodPost, issue, nil, nil).Code)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, issue, nil, nil).Code)
		m.tells(m.mechanic, back, url.Values{"quantity": {"1"}}, "has not been issued")
		f.atOnce("mechanic", issue, nil)
		require.Equal(t, "7@12.5", m.have(), "sent twice, it leaves once")
		require.EqualValues(t, 1, moves())
		require.Equal(t, "issued 3 - 0 at 12.5 = 37.5", m.usage(usage))
		require.Equal(t, "37.5 -37.5", balance(spent)+" "+balance(stock))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_work_order_spare_part' AND entity_id=$1 AND action='issue' AND company_id=$2`, fmt.Sprint(usage), m.company))

		// Something dearer has arrived, and the part is linked to nothing now. One comes back to where it was, at what it cost.
		m.stock(9, 20)
		f.exec(`UPDATE spare_parts SET product_id=NULL,warehouse_id=NULL WHERE id=$1`, seal)
		require.Equal(t, http.StatusForbidden, m.viewer.do(http.MethodPost, back, url.Values{"quantity": {"1"}}, nil).Code)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, back, url.Values{"quantity": {"1"}}, nil).Code)
		for _, wrong := range []string{"", "0", "-1", "3.5", "x"} {
			m.tells(m.mechanic, back, url.Values{"quantity": {wrong}}, "not more than what has not come back")
		}
		require.Equal(t, 1, f.atOnce("mechanic", back, url.Values{"quantity": {"1"}, "once": {"page"}})-1, "both are answered")
		require.Equal(t, "10@19.25", m.have(), "the same page counts once")
		require.Equal(t, "issued 3 - 1 at 12.5 = 25", m.usage(usage))
		require.Equal(t, "25 -25", balance(spent)+" "+balance(stock))

		// What was not needed comes back after the work as well, until the order is closed.
		f.exec(`UPDATE work_orders SET status='COMPLETED' WHERE id=$1`, id)
		m.tells(m.mechanic, back, url.Values{"quantity": {"0.5"}}, "The return was recorded")
		require.Equal(t, "issued 3 - 1.5 at 12.5 = 18.75", m.usage(usage))
		f.exec(`UPDATE work_orders SET status='CLOSED' WHERE id=$1`, id)
		m.tells(m.mechanic, back, url.Values{"quantity": {"1"}}, "has been closed")
		require.NotContains(t, m.mechanic.do(http.MethodGet, order, nil, nil).Body.String(), "/return")
		require.EqualValues(t, 3, moves())

		// More than there is stays there, and so does a part of a ten-thousandth.
		_, order = m.order("Ganti lagi")
		seal = m.part("SL2", true)
		many := m.uses(order, seal, "999", "0")
		m.tells(m.mechanic, fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", many), nil, "not enough stock")
		require.Equal(t, "planned 999 - 0 at 0 = 0", m.usage(many))
		m.tells(m.mechanic, order+"/spare-parts", url.Values{"spare_part_id": {fmt.Sprint(seal)}, "quantity": {"0.00001"}}, "four decimals")

		// A part without a link: what was typed, and no stock.
		grease := m.uses(order, m.part("GR", false), "4", "2.25")
		m.tells(m.mechanic, fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", grease), nil, "Spare part issued")
		m.tells(m.mechanic, fmt.Sprintf("/cmms/work-order-spare-parts/%d/return", grease), url.Values{"quantity": {"1"}}, "The return was recorded")
		require.Equal(t, "issued 4 - 1 at 2.25 = 6.75", m.usage(grease))
		require.EqualValues(t, 3, moves())
		require.Equal(t, "18.75 -18.75", balance(spent)+" "+balance(stock))
	})
}

// moves opens a page that moves a part, and fails if it does not say what it should.
func (m *maintenance) moves(usage int64, action, quantity, want string) {
	m.t.Helper()
	form := url.Values{}
	if quantity != "" {
		form.Set("quantity", quantity)
	}
	m.tells(m.mechanic, fmt.Sprintf("/cmms/work-order-spare-parts/%d/%s", usage, action), form, want)
}

const issued, returned = "Spare part issued", "The return was recorded"

// TestPartsThatComeBackOneByOneAddUp: each return is less than a cent, and all of them are what left.
func TestPartsThatComeBackOneByOneAddUp(t *testing.T) {
	m := newMaintenance(newHTTPSuite(t))
	spent := m.mapped("INVENTORY", "inventory.maintenance.expense", "EXPENSE")
	balance := func() string {
		return m.text(`SELECT TRIM_SCALE(COALESCE(SUM(l.debit-l.credit),0))::text FROM journal_lines l JOIN journal_entries e ON e.id=l.je_id WHERE l.account_id=$1`, spent)
	}
	m.stock(10, 0.005)
	_, order := m.order("Ganti baut")
	usage := m.uses(order, m.part("BT", true), "10", "0")
	m.moves(usage, "issue", "", issued)
	require.Equal(t, "0.05", balance())
	for n := range 10 {
		m.moves(usage, "return", "1", returned)
		require.Equal(t, balance(), m.text(`SELECT TRIM_SCALE(total_cost)::text FROM work_order_spare_parts WHERE id=$1`, usage), "after %d", n+1)
	}
	require.Equal(t, "issued 10 - 10 at 0.005 = 0", m.usage(usage))
	require.Equal(t, "0", balance())
	require.Equal(t, "10@0.005", m.have())

	// Migration 000230, undone and applied again, leaves such a part as not issued: it can be, and come back again.
	m.exec(`UPDATE work_order_spare_parts SET issued_at=NULL,issued_by=NULL,returned_quantity=0,product_id=NULL,warehouse_id=NULL,movement=NULL WHERE id=$1`, usage)
	m.moves(usage, "issue", "", issued)
	require.Equal(t, "0.05", balance())
	m.moves(usage, "return", "4", returned)
	m.moves(usage, "return", "6", returned)
	require.Equal(t, "0", balance())
	require.Equal(t, "10@0.005", m.have())
}

// TestPartsLeaveTheStockByItsRules: quality holds, closed periods and lots count for maintenance as for everybody.
func TestPartsLeaveTheStockByItsRules(t *testing.T) {
	m := newMaintenance(newHTTPSuite(t))
	_, order := m.order("Ganti seal")
	usage := m.uses(order, m.part("SL", true), "3", "0")
	untouched := func(why string) {
		t.Helper()
		require.Equal(t, "10@12.5", m.have(), why)
		require.Equal(t, "planned 3 - 0 at 0 = 0", m.usage(usage), why)
		require.Zero(t, m.id(`SELECT COUNT(*) FROM inventory_tx WHERE warehouse_id=$1`, m.warehouse), why)
	}
	hold := m.id(`INSERT INTO qms_holds(company_id,reference_module,reference_id,product_id,warehouse_id,reason,status,created_by) SELECT $1,'MANUAL',1,$2,$3,'Retak','ACTIVE',MIN(id) FROM users RETURNING id`, m.company, m.product, m.warehouse)
	m.moves(usage, "issue", "", fmt.Sprintf("Quality hold #%d: Retak", hold))
	untouched("held")
	m.exec(`UPDATE qms_holds SET status='RELEASED',released_at=NOW() WHERE id=$1`, hold)

	closed := m.id(`INSERT INTO accounting_periods(period_id,company_id,name,start_date,end_date,status) SELECT id,$1,code,start_date,end_date,'HARD_CLOSED' FROM periods WHERE (NOW() AT TIME ZONE 'Asia/Jakarta')::date BETWEEN start_date AND end_date ORDER BY id LIMIT 1 RETURNING id`, m.company)
	m.moves(usage, "issue", "", "accounting period")
	untouched("closed")
	m.exec(`UPDATE accounting_periods SET status='OPEN' WHERE id=$1`, closed)

	m.exec(`INSERT INTO inventory_lots(product_id,warehouse_id,lot_number,qty_on_hand,expiry_date) VALUES($1,$2,'LATE',8,CURRENT_DATE+90),($1,$2,'SOON',2,CURRENT_DATE+9)`, m.product, m.warehouse)
	lots := func() string {
		return m.text(`SELECT STRING_AGG(lot_number||' '||TRIM_SCALE(qty_on_hand),', ' ORDER BY expiry_date) FROM inventory_lots WHERE product_id=$1`, m.product)
	}
	m.moves(usage, "issue", "", issued)
	require.Equal(t, "SOON 0, LATE 7", lots(), "what expires first leaves first")
	m.moves(usage, "return", "2.5", returned)
	require.Equal(t, "SOON 2, LATE 7.5", lots(), "back to the lots that it left")
	require.Equal(t, "9.5@12.5", m.have())
}

// TestAPartIsIssuedBeforeTheOrderIsCompletedOrNotAtAll: whoever is second waits for the first, and sees what they did.
func TestAPartIsIssuedBeforeTheOrderIsCompletedOrNotAtAll(t *testing.T) {
	m := newMaintenance(newHTTPSuite(t))
	seal := m.part("SL", true)
	begin := func(title string) (order, usage int64, path string) {
		order, path = m.order(title)
		m.exec(`UPDATE work_orders SET status='IN_PROGRESS' WHERE id=$1`, order)
		return order, m.uses(path, seal, "3", "0"), path
	}
	press := func(usage int64, action string) string {
		return fmt.Sprintf("/cmms/work-order-spare-parts/%d/%s", usage, action)
	}

	// It is being completed.
	order, usage, _ := begin("Pertama")
	commit := m.hold(`UPDATE work_orders SET status='COMPLETED' WHERE id=$1`, order)
	answer := ask(m.mechanic, press(usage, "issue"), nil)
	m.waitForLock()
	commit()
	require.Contains(t, <-answer, "completed, closed or cancelled")
	require.Equal(t, "planned 3 - 0 at 0 = 0", m.usage(usage))
	require.Equal(t, "10@12.5", m.have())

	// The part is being issued: the goods are held, and the order is not completed before they have left.
	order, usage, path := begin("Kedua")
	commit = m.hold(`SELECT 1 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2 FOR UPDATE`, m.warehouse, m.product)
	answer = ask(m.mechanic, press(usage, "issue"), nil)
	m.waitForLock()
	completed := ask(m.signIn("mechanic"), path+"/complete", nil)
	m.waitForLocks(2)
	commit()
	require.Contains(t, <-answer, issued)
	require.Contains(t, <-completed, "Work order completed")
	require.Equal(t, "issued 3 - 0 at 12.5 = 37.5", m.usage(usage))
	require.Equal(t, "COMPLETED", m.text(`SELECT status FROM work_orders WHERE id=$1`, order))

	// Two take back more than there is, together.
	commit = m.hold(`SELECT 1 FROM inventory_balances WHERE warehouse_id=$1 AND product_id=$2 FOR UPDATE`, m.warehouse, m.product)
	first := ask(m.mechanic, press(usage, "return"), url.Values{"quantity": {"2"}})
	m.waitForLock()
	second := ask(m.signIn("mechanic"), press(usage, "return"), url.Values{"quantity": {"1.5"}})
	m.waitForLocks(2)
	commit()
	require.Contains(t, <-first, returned)
	require.Contains(t, <-second, "not more than what has not come back")
	require.Equal(t, "issued 3 - 2 at 12.5 = 12.5", m.usage(usage))
	require.Equal(t, "9@12.5", m.have())
}

// TestCoreKeepsItsCatalogueOfSpareParts: v0.10-core was certified with links that move nothing.
func TestCoreKeepsItsCatalogueOfSpareParts(t *testing.T) {
	m := newMaintenance(newHTTPSuiteFor(t, "v0.10-core"))
	_, order := m.order("Ganti seal")
	part := m.part("SL", true)
	usage := m.uses(order, part, "3", "99")
	m.tells(m.mechanic, fmt.Sprintf("/cmms/work-order-spare-parts/%d/issue", usage), nil, "Spare part issued")
	require.Equal(t, "issued 3 - 0 at 99 = 297", m.usage(usage))
	require.Equal(t, "10@12.5", m.have())
	require.Zero(t, m.id(`SELECT COUNT(*) FROM inventory_tx WHERE warehouse_id=$1`, m.warehouse))
	require.Equal(t, http.StatusNotFound, m.mechanic.do(http.MethodPost, fmt.Sprintf("/cmms/work-order-spare-parts/%d/return", usage), url.Values{"quantity": {"1"}}, nil).Code)
	require.Equal(t, http.StatusNotFound, m.mechanic.do(http.MethodGet, fmt.Sprintf("/cmms/spare-parts/%d/edit", part), nil, nil).Code)
	for _, page := range []string{order, "/cmms/spare-parts"} {
		html := m.mechanic.do(http.MethodGet, page, nil, nil).Body.String()
		require.NotContains(t, html, "/return")
		require.NotContains(t, html, "/edit")
	}
	require.Contains(t, m.mechanic.do(http.MethodGet, "/cmms/spare-parts/new", nil, nil).Body.String(), "does not post a stock movement")
}

// TestRecordsOfMaintenanceCanBeChanged: parts, assets and schedules, on their pages.
func TestRecordsOfMaintenanceCanBeChanged(t *testing.T) {
	m := newMaintenance(newHTTPSuiteFor(t, "v0.11-finance"))
	c := m.mechanic
	other, _, _ := m.company2()
	stranger := m.signIn("stranger")
	at := func(format string, id int64) string { return fmt.Sprintf(format, id) }
	filled := func(page string) url.Values {
		t.Helper()
		w := c.do(http.MethodGet, page, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, page)
		form, found := formTo(t, w.Body.String(), page)
		require.True(t, found, page)
		return form
	}

	m.tells(c, "/cmms/assets", url.Values{"code": {"LINE"}, "name": {"Lini"}, "asset_type": {"EQUIPMENT"}, "criticality": {"A"}}, "Asset created")
	line := m.id(`SELECT id FROM assets WHERE company_id=$1`, m.company)
	m.tells(c, "/cmms/assets", url.Values{"code": {"KMP"}, "name": {"Kompresor"}, "asset_type": {"EQUIPMENT"}, "criticality": {"B"}, "parent_id": {fmt.Sprint(line)}}, "Asset created")
	pump := m.id(`SELECT id FROM assets WHERE company_id=$1 AND code='KMP'`, m.company)
	m.tells(c, "/cmms/pm-schedules", url.Values{"asset_id": {fmt.Sprint(pump)}, "name": {"Ganti oli"}, "frequency_type": {"MONTHLY"}, "frequency_value": {"1"}, "next_due_date": {"2027-01-31"}, "active": {"true"}, "steps": {"Matikan\r\nBuang oli"}}, "created")
	schedule := m.id(`SELECT id FROM pm_schedules WHERE company_id=$1`, m.company)
	part := m.part("SL", false)

	pages := map[string]string{"assets": at("/cmms/assets/%d/edit", pump), "schedules": at("/cmms/pm-schedules/%d/edit", schedule), "parts": at("/cmms/spare-parts/%d/edit", part)}
	for name, page := range pages {
		require.Equal(t, http.StatusForbidden, m.viewer.do(http.MethodGet, page, nil, nil).Code, name)
		require.Equal(t, http.StatusForbidden, m.viewer.do(http.MethodPost, page, url.Values{"name": {"x"}}, nil).Code, name)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, page, nil, nil).Code, name)
		require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, page, url.Values{"name": {"x"}}, nil).Code, name)
		require.Contains(t, c.do(http.MethodGet, map[string]string{"assets": at("/cmms/assets/%d", pump), "schedules": at("/cmms/pm-schedules/%d", schedule), "parts": "/cmms/spare-parts"}[name], nil, nil).Body.String(), page, "a link leads there")
	}
	require.NotContains(t, m.viewer.do(http.MethodGet, at("/cmms/assets/%d", pump), nil, nil).Body.String(), "/edit")

	// The part gets its link, and keeps it.
	form := filled(pages["parts"])
	form.Set("unit_cost", "x")
	status, said := c.tell(pages["parts"], form)
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, said, "Enter proper numbers")
	again, _ := formTo(t, said, pages["parts"])
	require.Equal(t, "x", again.Get("unit_cost"), "what was typed stays")
	form.Set("unit_cost", "2.5")
	form.Set("name", "Seal")
	form.Set("max_quantity", "20")
	form.Set("product_id", fmt.Sprint(m.product))
	form.Set("warehouse_id", fmt.Sprint(m.warehouse))
	m.tells(c, pages["parts"], form, "Saved")
	m.exec(`UPDATE products SET is_active=FALSE WHERE id=$1`, m.product)
	require.Equal(t, fmt.Sprint(m.product), filled(pages["parts"]).Get("product_id"), "also when it is not sold any more")
	require.Equal(t, "Seal 2.5 20 true", m.text(`SELECT name||' '||unit_cost||' '||max_quantity||' '||(product_id=$2 AND warehouse_id=$3) FROM spare_parts WHERE id=$1`, part, m.product, m.warehouse))
	require.EqualValues(t, 1, m.id(`SELECT COUNT(*) FROM audit_logs WHERE entity='cmms_spare_part' AND action='update' AND entity_id=$1 AND company_id=$2`, fmt.Sprint(part), m.company))
	form.Set("warehouse_id", fmt.Sprint(m.httpSuite.warehouse(other, "X")))
	status, _ = c.tell(pages["parts"], form)
	require.Equal(t, http.StatusBadRequest, status, "the warehouse of another company")

	// What it is part of stays, also when there are more assets than the page offers.
	m.exec(`INSERT INTO assets(company_id,code,name) SELECT $1,'A'||LPAD(n::text,4,'0'),'x' FROM GENERATE_SERIES(1,501) n`, m.company)
	form = filled(pages["assets"])
	require.Equal(t, fmt.Sprint(line), form.Get("parent_id"))
	form.Set("name", "Kompresor 2")
	m.tells(c, pages["assets"], form, "Saved")
	require.Equal(t, fmt.Sprintf("Kompresor 2 %d", line), m.text(`SELECT name||' '||COALESCE(parent_id,0) FROM assets WHERE id=$1`, pump))
	m.exec(`DELETE FROM assets WHERE company_id=$1 AND code LIKE 'A0%'`, m.company)

	// An asset is not part of what is part of it.
	form = filled(at("/cmms/assets/%d/edit", line))
	form.Set("parent_id", fmt.Sprint(pump))
	m.tells(c, at("/cmms/assets/%d/edit", line), form, "cannot be part of itself")

	// The schedule: another rhythm and other steps, then paused and going on.
	form = filled(pages["schedules"])
	require.Equal(t, "Matikan\nBuang oli", form.Get("steps"))
	form.Set("frequency_type", "METER_BASED")
	m.tells(c, pages["schedules"], form, "the kind of meter")
	form.Set("meter_reading_type", "HOURS")
	form.Set("frequency_value", "250")
	form.Set("steps", "Matikan\r\n \r\nGanti filter")
	m.exec(`UPDATE task_template_steps SET description='Saklar '||sequence,estimated_hours=sequence*0.5,instructions='Pelan' WHERE task_template_id=(SELECT task_template_id FROM pm_schedules WHERE id=$1)`, schedule)
	m.tells(c, pages["schedules"], form, "Saved")
	require.Equal(t, "Matikan Saklar 1 0.5 Pelan, Ganti filter - 0 -", m.text(`SELECT STRING_AGG(k.title||' '||COALESCE(k.description,'-')||' '||k.estimated_hours||' '||COALESCE(k.instructions,'-'),', ' ORDER BY k.sequence) FROM task_template_steps k JOIN pm_schedules p ON p.task_template_id=k.task_template_id WHERE p.id=$1`, schedule), "a step that is called the same is the same")
	require.Equal(t, "METER_BASED 250 HOURS - 250", m.text(`SELECT frequency_type||' '||frequency_value||' '||meter_reading_type||' '||COALESCE(next_due_date::text,'-')||' '||next_due_meter FROM pm_schedules WHERE id=$1`, schedule))
	require.Equal(t, "Matikan\nGanti filter", filled(pages["schedules"]).Get("steps"))
	pause := at("/cmms/pm-schedules/%d/status", schedule)
	require.Equal(t, http.StatusForbidden, m.viewer.do(http.MethodPost, pause, url.Values{"active": {"false"}}, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, pause, url.Values{"active": {"false"}}, nil).Code)
	m.exec(`INSERT INTO meter_readings(asset_id,reading_type,value,reading_date,entered_by) SELECT $1,'HOURS',300,CURRENT_DATE,MIN(id) FROM users`, pump)
	m.tells(c, pause, url.Values{"active": {"false"}}, "Saved")
	m.tells(c, "/cmms/pm-schedules/run-due", nil, "Generated 0")
	m.tells(c, pause, url.Values{"active": {"true"}}, "Saved")
	m.tells(c, "/cmms/pm-schedules/run-due", nil, "Generated 1")
	require.Equal(t, "Matikan,Ganti filter", m.text(`SELECT STRING_AGG(k.title,',' ORDER BY k.sequence) FROM work_order_tasks k JOIN work_orders o ON o.id=k.work_order_id WHERE o.company_id=$1`, m.company))

	// A retired asset needs no maintenance, until it is used again.
	form = filled(pages["assets"])
	require.Equal(t, fmt.Sprint(line), form.Get("parent_id"))
	form.Set("status", "SCRAPPED")
	form.Set("warranty_expiry", "2028-02-29")
	m.tells(c, pages["assets"], form, "Saved")
	require.Equal(t, "SCRAPPED 2028-02-29", m.text(`SELECT status||' '||warranty_expiry FROM assets WHERE id=$1`, pump))
	require.Equal(t, "false", m.text(`SELECT active::text FROM pm_schedules WHERE id=$1`, schedule))
	m.tells(c, pause, url.Values{"active": {"true"}}, "bring it back into use first")
	m.tells(c, "/cmms/pm-schedules", url.Values{"asset_id": {fmt.Sprint(pump)}, "name": {"Baru"}, "frequency_type": {"DAILY"}, "frequency_value": {"1"}, "active": {"true"}}, "This asset is retired")
	form.Set("status", "ACTIVE")
	form.Set("seen", filled(pages["assets"]).Get("seen"))
	m.tells(c, pages["assets"], form, "Saved")
	m.tells(c, pause, url.Values{"active": {"true"}}, "Saved")
}

// company2 is another company, with somebody who may do everything there.
func (m *maintenance) company2() (company, customer, supplier int64) {
	company, customer, supplier = m.httpSuite.company("B")
	m.user("stranger", company, "cmms.asset.view", "cmms.asset.manage", "cmms.plan.view", "cmms.plan.manage")
	return company, customer, supplier
}
