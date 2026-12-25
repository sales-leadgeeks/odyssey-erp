//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// TestTodayIsTheSameEverywhere: what happened a minute after midnight is found under today, on whatever page somebody asks for a
// day, though a clock in UTC still showed yesterday then.
func TestTodayIsTheSameEverywhere(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	user, c := f.everything("clerk", company)
	today := shared.BusinessToday().Format(time.DateOnly)
	yesterday := shared.BusinessToday().AddDate(0, 0, -1).Format(time.DateOnly)
	read := func(path string) string {
		t.Helper()
		w := c.do(http.MethodGet, path, nil, nil)
		require.Equal(t, http.StatusOK, w.Code, path)
		return w.Body.String()
	}

	// The audit trail.
	f.exec(`INSERT INTO audit_logs(actor_id,action,entity,entity_id,company_id,meta,occurred_at) VALUES($1,'suite.now','suite',$2,$3,'{}',CURRENT_DATE+INTERVAL '1 minute')`, user, f.suffix, company)
	require.Contains(t, read(fmt.Sprintf("/audit?from=%s&to=%s", today, today)), f.suffix)
	require.NotContains(t, read(fmt.Sprintf("/audit?from=%s&to=%s", yesterday, yesterday)), "suite.now")

	// The stock card.
	store, product := f.warehouse(company, "S"), f.product(company, "P")
	f.exec(`WITH t AS (INSERT INTO inventory_tx(code,tx_type,warehouse_id,company_id,posted_at,created_by) VALUES('NOW'||$1,'ADJUST',$2,$3,NOW(),$4) RETURNING id)
		INSERT INTO inventory_cards(warehouse_id,product_id,tx_id,tx_code,tx_type,qty_in,qty_out,balance_qty,unit_cost,balance_cost,posted_at) SELECT $2,$5,id,'NOW'||$1,'ADJUST',1,0,1,1,1,CURRENT_DATE+INTERVAL '1 minute' FROM t`, f.suffix, store, company, user, product)
	card := func(day string) string {
		return read(fmt.Sprintf("/inventory/stock-card?warehouse_id=%d&product_id=%d&from=%s&to=%s", store, product, day, day))
	}
	require.Contains(t, card(today), "NOW"+f.suffix)
	require.NotContains(t, card(yesterday), "NOW"+f.suffix)

	// Maintenance that is due today is made today.
	asset := f.id(`INSERT INTO assets(company_id,code,name) VALUES($1,$2,'Press') RETURNING id`, company, "AS"+f.suffix)
	schedule := f.id(`INSERT INTO pm_schedules(company_id,asset_id,name,frequency_type,frequency_value,next_due_date,active) VALUES($1,$2,'Oil','DAILY',30,$3,TRUE) RETURNING id`, company, asset, today)
	c.tell("/cmms/pm-schedules/run-due", url.Values{})
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM work_orders WHERE pm_schedule_id=$1`, schedule))

	// And a moment that is written down for other programs is that moment.
	f.exec(`INSERT INTO rate_cards(company_id,origin_city,origin_country,destination_city,destination_country,service_level,base_rate,currency,effective_date,is_active,created_by) VALUES($1,'a','ID','b','ID','STANDARD',1,'IDR',CURRENT_DATE,TRUE,$2)`, company, user)
	var cards struct {
		Data []struct {
			CreatedAt time.Time `json:"created_at"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(read("/api/freight/rate-cards")), &cards))
	require.Len(t, cards.Data, 1)
	require.WithinDuration(t, time.Now(), cards.Data[0].CreatedAt, time.Minute)
}
