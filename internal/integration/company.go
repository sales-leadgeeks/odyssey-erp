package integration

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

// owner is the query for whose a document is: its company, and the warehouse and the branch that it was
// handled in. Customers and suppliers decide where a document has no column of its own; a supplier may be
// shared, so its invoice comes first.
type owner string

const (
	// placed finds the warehouses that follow it. If there are several, only the branch that they have in
	// common is named, or none, and never one of another company than that of the document.
	placed = ` CROSS JOIN LATERAL (SELECT CASE WHEN COUNT(DISTINCT w.id)=1 THEN MIN(w.id) END AS warehouse,CASE WHEN COUNT(DISTINCT w.branch_id)=1 THEN MIN(w.branch_id) END AS branch
		FROM warehouses w JOIN branches b ON b.id=w.branch_id AND b.company_id=`
	// The warehouses of an invoice, which is named twice in between: where the goods left or arrived, or
	// else where the order wants them.
	soldFrom    = `(SELECT o.warehouse_id FROM ar_invoices i JOIN delivery_orders o ON o.id=i.delivery_order_id WHERE i.id=`
	orSoldFrom  = `) UNION SELECT l.fulfillment_warehouse_id FROM ar_invoices i JOIN sales_order_lines l ON l.sales_order_id=i.so_id WHERE i.id=`
	undelivered = ` AND i.delivery_order_id IS NULL`
	boughtFor   = `(SELECT g.warehouse_id FROM ap_invoices i JOIN grns g ON g.status='POSTED' AND (g.id=i.grn_id OR i.grn_id IS NULL AND g.po_id=i.po_id) WHERE i.id=`
	orBoughtFor = `) UNION SELECT o.expected_warehouse_id FROM ap_invoices i JOIN pos o ON o.id=i.po_id WHERE i.id=`
	notReceived = ` AND i.grn_id IS NULL AND NOT EXISTS (SELECT 1 FROM grns g WHERE g.po_id=o.id AND g.status='POSTED')`
)

const (
	ownerOfARInvoice  owner = `SELECT c.company_id,place.warehouse,place.branch FROM ar_invoices d JOIN customers c ON c.id=d.customer_id` + placed + `c.company_id WHERE w.id IN (` + soldFrom + `d.id` + orSoldFrom + `d.id` + undelivered + `)) place WHERE d.id=$1`
	ownerOfARPayment  owner = `SELECT c.company_id,place.warehouse,place.branch FROM ar_payments d JOIN ar_invoices i ON i.id=d.ar_invoice_id JOIN customers c ON c.id=i.customer_id` + placed + `c.company_id WHERE w.id IN (` + soldFrom + `ANY (SELECT d.ar_invoice_id UNION SELECT a.ar_invoice_id FROM ar_payment_allocations a WHERE a.ar_payment_id=d.id)` + orSoldFrom + `ANY (SELECT d.ar_invoice_id UNION SELECT a.ar_invoice_id FROM ar_payment_allocations a WHERE a.ar_payment_id=d.id)` + undelivered + `)) place WHERE d.id=$1`
	ownerOfCreditNote owner = `SELECT c.company_id,place.warehouse,place.branch FROM ar_credit_notes d JOIN customers c ON c.id=d.customer_id` + placed + `c.company_id WHERE w.id IN (SELECT r.warehouse_id FROM return_delivery_orders r WHERE r.id=d.return_delivery_order_id UNION ` + soldFrom + `CASE WHEN d.return_delivery_order_id IS NULL THEN d.ar_invoice_id END` + orSoldFrom + `CASE WHEN d.return_delivery_order_id IS NULL THEN d.ar_invoice_id END` + undelivered + `)) place WHERE d.id=$1`
	ownerOfAPInvoice  owner = `SELECT COALESCE(d.company_id,s.company_id),place.warehouse,place.branch FROM ap_invoices d JOIN suppliers s ON s.id=d.supplier_id` + placed + `COALESCE(d.company_id,s.company_id) WHERE w.id IN (` + boughtFor + `d.id` + orBoughtFor + `d.id` + notReceived + `)) place WHERE d.id=$1`
	ownerOfAPPayment  owner = `SELECT COALESCE(i.company_id,s.company_id),place.warehouse,place.branch FROM ap_payments d
		LEFT JOIN LATERAL (SELECT a.ap_invoice_id FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id ORDER BY a.ap_invoice_id LIMIT 1) a ON TRUE
		LEFT JOIN ap_invoices i ON i.id=COALESCE(d.ap_invoice_id,a.ap_invoice_id) LEFT JOIN suppliers s ON s.id=COALESCE(d.supplier_id,i.supplier_id)` + placed + `COALESCE(i.company_id,s.company_id) WHERE w.id IN (` + boughtFor + `ANY (SELECT d.ap_invoice_id UNION SELECT a.ap_invoice_id FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id)` + orBoughtFor + `ANY (SELECT d.ap_invoice_id UNION SELECT a.ap_invoice_id FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id)` + notReceived + `)) place WHERE d.id=$1`
	ownerOfDebitNote owner = `SELECT COALESCE(i.company_id,s.company_id),place.warehouse,place.branch FROM ap_debit_notes d JOIN ap_invoices i ON i.id=d.ap_invoice_id JOIN suppliers s ON s.id=d.supplier_id` + placed + `COALESCE(i.company_id,s.company_id) WHERE w.id IN (SELECT r.warehouse_id FROM goods_return_grns r WHERE r.id=d.goods_return_grn_id UNION ` + boughtFor + `CASE WHEN d.goods_return_grn_id IS NULL THEN d.ap_invoice_id END` + orBoughtFor + `CASE WHEN d.goods_return_grn_id IS NULL THEN d.ap_invoice_id END` + notReceived + `)) place WHERE d.id=$1`
	ownerOfReceipt   owner = `SELECT COALESCE(d.company_id,o.company_id,h.company_id),place.warehouse,place.branch FROM grns d LEFT JOIN pos o ON o.id=d.po_id JOIN warehouses v ON v.id=d.warehouse_id JOIN branches h ON h.id=v.branch_id` + placed + `COALESCE(d.company_id,o.company_id,h.company_id) WHERE w.id IN (d.warehouse_id)) place WHERE d.id=$1`
	ownerOfWarehouse owner = `SELECT h.company_id,place.warehouse,place.branch FROM warehouses d JOIN branches h ON h.id=d.branch_id` + placed + `h.company_id WHERE w.id IN (d.id)) place WHERE d.id=$1`
	ownerOfTicket    owner = `SELECT d.company_id,place.warehouse,place.branch FROM pos_tickets d` + placed + `d.company_id WHERE w.id IN (SELECT t.warehouse_id FROM pos_sessions n JOIN pos_terminals t ON t.id=n.terminal_id WHERE n.id=d.session_id)) place WHERE d.id=$1`
	// Material goes from the store to the shop floor, and back; the order says where it is made.
	ownerOfMaterial owner = `SELECT d.company_id,place.warehouse,place.branch FROM mrp_material_movements d` + placed + `d.company_id WHERE w.id IN (SELECT COALESCE(o.warehouse_id,CASE WHEN d.movement_type='RETURN' THEN d.destination_warehouse_id ELSE d.source_warehouse_id END) FROM mrp_work_orders o WHERE o.id=d.work_order_id)) place WHERE d.id=$1`
	ownerOfOutput   owner = `SELECT d.company_id,place.warehouse,place.branch FROM mrp_production_events d` + placed + `d.company_id WHERE w.id IN (SELECT o.warehouse_id FROM mrp_work_orders o WHERE o.id=d.work_order_id)) place WHERE d.id=$1`
)

// books says in whose books a document goes, and where it was handled.
type books struct {
	Company           int64
	Warehouse, Branch *int64
}

// booksOf returns whose a document is, read on the transaction that posts it.
func (h *Hooks) booksOf(ctx context.Context, tx pgx.Tx, query owner, id int64) (books, error) {
	if h.owns != nil {
		company, err := h.owns(query, id)
		return books{Company: company}, err
	}
	var company *int64
	var b books
	err := tx.QueryRow(ctx, string(query), id).Scan(&company, &b.Warehouse, &b.Branch)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return b, fmt.Errorf("integration: company of document %d: %w", id, err)
	}
	if company == nil || *company <= 0 {
		return b, fmt.Errorf("integration: document %d: %w", id, shared.ErrCompanyRequired)
	}
	b.Company = *company
	return b, nil
}
