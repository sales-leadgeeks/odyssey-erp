//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNobodyApprovesTheirOwnTransfer, whatever rights they hold, and each step of a
// transfer happens once.
func TestNobodyApprovesTheirOwnTransfer(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	other, _, _ := f.company("B")
	from, to, product := f.warehouse(company, "F"), f.warehouse(company, "T"), f.product(company, "P")
	creator, c := f.everything("creator", company)
	approver, second := f.everything("approver", company)
	_, away := f.everything("away", other)
	w := c.sendJSON(http.MethodPost, "/distribution/transfers", fmt.Sprintf(`{"from_warehouse_id":%d,"to_warehouse_id":%d}`, from, to))
	require.Equal(t, http.StatusCreated, w.Code, w.Body.String())
	transfer := f.id(`SELECT MAX(id) FROM transfer_orders WHERE company_id=$1`, company)
	line := func() int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/lines", transfer), fmt.Sprintf(`{"product_id":%d,"quantity":"3"}`, product)).Code
	}
	require.Less(t, line(), 300)
	step := func(c *sweepClient, name, body string) int {
		return c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/%s", transfer, name), body).Code
	}
	status := func() string { return f.text(`SELECT status FROM transfer_orders WHERE id=$1`, transfer) }
	require.Equal(t, http.StatusForbidden, step(c, "approve", ""))
	require.Contains(t, []int{http.StatusForbidden, http.StatusNotFound}, step(away, "approve", ""))
	require.Equal(t, "DRAFT", status())
	require.Equal(t, http.StatusOK, step(second, "approve", ""))
	require.Equal(t, fmt.Sprintf("APPROVED %d %d", creator, approver), f.text(`SELECT status||' '||created_by||' '||approved_by FROM transfer_orders WHERE id=$1 AND approved_at IS NOT NULL`, transfer))
	require.GreaterOrEqual(t, step(second, "approve", ""), 400, "once")
	require.GreaterOrEqual(t, line(), 400, "what was approved does not change")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='distribution.transfer_approved' AND entity_id=$1::text AND actor_id=$2`, fmt.Sprint(transfer), approver))
	var refusal map[string]any
	require.NoError(t, json.Unmarshal(c.sendJSON(http.MethodPost, fmt.Sprintf("/distribution/transfers/%d/approve", transfer), "").Body.Bytes(), &refusal))
}
