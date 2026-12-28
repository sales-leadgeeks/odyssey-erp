//go:build integration

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPurchasingKeepsToTheStatusOfASupplier: what quality has rejected or put on hold is not ordered from, and purchasing
// reads why.
func TestPurchasingKeepsToTheStatusOfASupplier(t *testing.T) {
	q := newQuoting(t)
	elsewhere, _, _ := q.httpSuite.company("B")
	_, stranger := q.everything("stranger", elsewhere)
	says := func(c *sweepClient, supplier int64, status, notes, until, want string) {
		t.Helper()
		_, page := c.tell("/qms/supplier-quality", url.Values{"supplier_id": {fmt.Sprint(supplier)}, "status": {status}, "risk_level": {"LOW"}, "quality_rating": {"50"}, "notes": {notes}, "expiry_date": {until}})
		require.Contains(t, page, want)
	}
	const made = "Supplier quality record created"
	state := func(order int64) string { return q.text(`SELECT status FROM pos WHERE id=$1`, order) }
	press := func(c *sweepClient, path, action, want string) {
		t.Helper()
		_, page := c.tell(path+"/"+action, nil)
		require.Contains(t, page, want)
	}

	// Without a record a supplier is free, and what another company thinks of them is not asked. A reason is needed.
	order, path := q.order("5", "1000", nil)
	waiting, waits := q.order("6", "1000", nil)
	late, lateAt := q.order("7", "1000", nil)
	press(q.buyer, waits, "submit", "")
	press(q.buyer, lateAt, "submit", "")
	require.Equal(t, "APPROVAL", state(waiting))
	shareable := q.id(`SELECT id FROM suppliers WHERE company_id=$1 LIMIT 1`, q.company)
	q.exec(`INSERT INTO supplier_quality(company_id,supplier_id,status,notes,created_by) VALUES($1,$2,'REJECTED','theirs',1)`, elsewhere, q.supplier)
	says(stranger, shareable, "REJECTED", "x", "", "")
	require.NotContains(t, q.shows(path), "theirs")
	says(q.boss, q.supplier, "ON_HOLD", " ", "", "Write the reason into the notes")
	require.NotContains(t, q.shows(path), "alert--warning mb-6")
	says(q.boss, q.supplier, "CONDITIONAL", "Hanya kawat / wire only", q.day(-1), made)
	require.Contains(t, q.shows(path), "Quality has approved this supplier on a condition: Hanya kawat/wire only. The approval of this supplier by quality has ended on "+q.day(-1))

	// Rejected: neither submitted nor approved, by nobody. An order under a contract is not even written.
	contract := q.active(nil)
	says(q.boss, q.supplier, "REJECTED", "Karat / rust", "", made)
	const why = "Quality has rejected this supplier: Karat/rust"
	require.Contains(t, q.shows(path), why)
	press(q.buyer, path, "submit", why)
	require.Equal(t, "DRAFT", state(order))
	press(q.boss, waits, "approve", why)
	request := q.id(`SELECT id FROM approval_requests WHERE module='PO' AND document_id=$1 AND company_id=$2`, waiting, q.company)
	_, page := q.boss.tell(fmt.Sprintf("/approvals/%d/approve", request), nil)
	require.Contains(t, page, why)
	require.Equal(t, "APPROVAL", state(waiting))
	form := url.Values{"supplier_id": {fmt.Sprint(q.supplier)}, "expected_warehouse_id": {fmt.Sprint(q.warehouse)}, "currency": {"IDR"}, "product": {q.wire}, "qty": {"2"}, "price": {""}}
	code, page := q.buyer.tell("/procurement/pos", form)
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, page, why)
	require.NotZero(t, contract)

	// The newest record counts, and orders that were approved go on.
	says(q.boss, q.supplier, "APPROVED", "", q.day(30), made)
	require.NotContains(t, q.shows(path), "alert--warning mb-6")
	press(q.buyer, path, "submit", "")
	require.Equal(t, "APPROVAL", state(order))
	press(q.boss, waits, "approve", "")
	require.Equal(t, "APPROVED", state(waiting))
	says(q.boss, q.supplier, "ON_HOLD", "Audit", "", made)
	require.NotContains(t, q.shows(waits), "Quality has put")
	require.Equal(t, http.StatusOK, q.buyer.do(http.MethodGet, fmt.Sprintf("/procurement/grns/new?po_id=%d", waiting), nil, nil).Code)
	press(q.boss, lateAt, "approve", "Quality has put this supplier on hold: Audit")

	// A company that does not use quality has nobody who could change the status.
	q.exec(`INSERT INTO company_module_features(company_id,module,enabled) VALUES($1,'qms',FALSE) ON CONFLICT (company_id,module) DO UPDATE SET enabled=FALSE`, q.company)
	press(q.boss, lateAt, "approve", "")
	require.Equal(t, "APPROVED", state(late))
	q.exec(`UPDATE company_module_features SET enabled=TRUE WHERE company_id=$1 AND module='qms'`, q.company)

	// An award: the whole of it waits for another choice, with orders and with contracts.
	rfq, _ := q.sent(nil)
	q.answer(q.asker, rfq, q.near, "IDR", nil, "900", "50")
	q.answer(q.asker, rfq, q.far, "IDR", nil, "950", "40")
	says(q.boss, q.far, "REJECTED", "Retak", "", made)
	awarded := func(supplier int64, kind, want string) {
		t.Helper()
		_, page := q.award(q.chooser, rfq, url.Values{"supplier_id": {fmt.Sprint(supplier)}, "kind": {kind}, "reason": {"x"}})
		require.Contains(t, page, want)
	}
	awarded(q.far, "orders", "Quality has rejected this supplier: Retak")
	awarded(q.far, "contracts", "Quality has rejected this supplier: Retak")
	require.Zero(t, q.id(`SELECT COUNT(*) FROM rfq_awards WHERE rfq_id=$1`, rfq))
	awarded(q.near, "orders", "")
	require.Equal(t, "AWARDED", q.text(`SELECT status FROM rfqs WHERE id=$1`, rfq))
}
