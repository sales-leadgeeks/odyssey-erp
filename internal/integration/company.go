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
	// placed is followed by the columns of a query for warehouses, and inBooksOf by the company of the
	// document. Several warehouses name the branch that they have in common, or none. If one is unknown, or
	// of another company, nothing is named: a part without a place would be booked in that of the others.
	placed = ` CROSS JOIN LATERAL (SELECT CASE WHEN BOOL_AND(b.id IS NOT NULL) AND COUNT(DISTINCT w.id)=1 THEN MIN(w.id) END AS warehouse,CASE WHEN BOOL_AND(b.id IS NOT NULL) AND COUNT(DISTINCT w.branch_id)=1 THEN MIN(w.branch_id) END AS branch
		FROM (SELECT `
	inBooksOf = `) at(id) LEFT JOIN warehouses w ON w.id=at.id LEFT JOIN branches b ON b.id=w.branch_id AND b.company_id=`

	// The warehouses of the invoices that follow, NULL for one without any: where the goods left or
	// arrived, or else where the order wants them.
	soldFrom = `at.warehouse_id FROM ar_invoices i LEFT JOIN LATERAL (SELECT o.warehouse_id FROM delivery_orders o WHERE o.id=i.delivery_order_id
		UNION SELECT o.warehouse_id FROM delivery_orders o WHERE i.delivery_order_id IS NULL AND o.sales_order_id=i.so_id AND o.status NOT IN ('DRAFT','CANCELLED')
		UNION SELECT l.fulfillment_warehouse_id FROM sales_order_lines l WHERE i.delivery_order_id IS NULL AND l.sales_order_id=i.so_id
			AND NOT EXISTS (SELECT 1 FROM delivery_orders o WHERE o.sales_order_id=i.so_id AND o.status NOT IN ('DRAFT','CANCELLED'))) at ON TRUE WHERE i.id IN (SELECT `
	boughtFor = `at.warehouse_id FROM ap_invoices i LEFT JOIN LATERAL (SELECT g.warehouse_id FROM grns g WHERE g.id=i.grn_id AND g.status='POSTED'
		UNION SELECT g.warehouse_id FROM grns g WHERE i.grn_id IS NULL AND g.po_id=i.po_id AND g.status='POSTED'
		UNION SELECT o.expected_warehouse_id FROM pos o WHERE i.grn_id IS NULL AND o.id=i.po_id
			AND NOT EXISTS (SELECT 1 FROM grns g WHERE g.po_id=o.id AND g.status='POSTED')) at ON TRUE WHERE i.id IN (SELECT `

	// The invoices of a payment, and an unknown place for what is on account.
	received = `d.ar_invoice_id UNION SELECT a.ar_invoice_id FROM ar_payment_allocations a WHERE a.ar_payment_id=d.id)
		UNION SELECT NULL::bigint FROM ar_payment_allocations a WHERE a.ar_payment_id=d.id HAVING SUM(a.amount)<d.amount`
	spent = `d.ap_invoice_id UNION SELECT a.ap_invoice_id FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id)
		UNION SELECT NULL::bigint FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id HAVING SUM(a.amount)<d.amount`
)

const (
	ownerOfARInvoice  owner = `SELECT c.company_id,place.warehouse,place.branch FROM ar_invoices d JOIN customers c ON c.id=d.customer_id` + placed + soldFrom + `d.id)` + inBooksOf + `c.company_id) place WHERE d.id=$1`
	ownerOfARPayment  owner = `SELECT c.company_id,place.warehouse,place.branch FROM ar_payments d JOIN ar_invoices i ON i.id=d.ar_invoice_id JOIN customers c ON c.id=i.customer_id` + placed + soldFrom + received + inBooksOf + `c.company_id) place WHERE d.id=$1`
	ownerOfCreditNote owner = `SELECT c.company_id,place.warehouse,place.branch FROM ar_credit_notes d JOIN customers c ON c.id=d.customer_id` + placed + `r.warehouse_id FROM return_delivery_orders r WHERE r.id=d.return_delivery_order_id UNION SELECT ` + soldFrom + `CASE WHEN d.return_delivery_order_id IS NULL THEN d.ar_invoice_id END)` + inBooksOf + `c.company_id) place WHERE d.id=$1`
	ownerOfAPInvoice  owner = `SELECT COALESCE(d.company_id,s.company_id),place.warehouse,place.branch FROM ap_invoices d JOIN suppliers s ON s.id=d.supplier_id` + placed + boughtFor + `d.id)` + inBooksOf + `COALESCE(d.company_id,s.company_id)) place WHERE d.id=$1`
	ownerOfAPPayment  owner = `SELECT COALESCE(i.company_id,s.company_id),place.warehouse,place.branch FROM ap_payments d
		LEFT JOIN LATERAL (SELECT a.ap_invoice_id FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id ORDER BY a.ap_invoice_id LIMIT 1) a ON TRUE
		LEFT JOIN ap_invoices i ON i.id=COALESCE(d.ap_invoice_id,a.ap_invoice_id) LEFT JOIN suppliers s ON s.id=COALESCE(d.supplier_id,i.supplier_id)` + placed + boughtFor + spent + inBooksOf + `COALESCE(i.company_id,s.company_id)) place WHERE d.id=$1`
	ownerOfDebitNote owner = `SELECT COALESCE(i.company_id,s.company_id),place.warehouse,place.branch FROM ap_debit_notes d JOIN ap_invoices i ON i.id=d.ap_invoice_id JOIN suppliers s ON s.id=d.supplier_id` + placed + `r.warehouse_id FROM goods_return_grns r WHERE r.id=d.goods_return_grn_id UNION SELECT ` + boughtFor + `CASE WHEN d.goods_return_grn_id IS NULL THEN d.ap_invoice_id END)` + inBooksOf + `COALESCE(i.company_id,s.company_id)) place WHERE d.id=$1`
	ownerOfReceipt   owner = `SELECT COALESCE(d.company_id,o.company_id,h.company_id),place.warehouse,place.branch FROM grns d LEFT JOIN pos o ON o.id=d.po_id JOIN warehouses v ON v.id=d.warehouse_id JOIN branches h ON h.id=v.branch_id` + placed + `d.warehouse_id` + inBooksOf + `COALESCE(d.company_id,o.company_id,h.company_id)) place WHERE d.id=$1`
	ownerOfWarehouse owner = `SELECT h.company_id,place.warehouse,place.branch FROM warehouses d JOIN branches h ON h.id=d.branch_id` + placed + `d.id` + inBooksOf + `h.company_id) place WHERE d.id=$1`
	ownerOfTicket    owner = `SELECT d.company_id,place.warehouse,place.branch FROM pos_tickets d` + placed + `t.warehouse_id FROM pos_sessions n JOIN pos_terminals t ON t.id=n.terminal_id WHERE n.id=d.session_id` + inBooksOf + `d.company_id) place WHERE d.id=$1`
	ownerOfSession   owner = `SELECT d.company_id,place.warehouse,place.branch FROM pos_sessions d` + placed + `t.warehouse_id FROM pos_terminals t WHERE t.id=d.terminal_id` + inBooksOf + `d.company_id) place WHERE d.id=$1`
	// Material goes from the store to the shop floor, and back; the order says where it is made.
	ownerOfMaterial owner = `SELECT d.company_id,place.warehouse,place.branch FROM mrp_material_movements d` + placed + `COALESCE(o.warehouse_id,CASE WHEN d.movement_type='RETURN' THEN d.destination_warehouse_id ELSE d.source_warehouse_id END) FROM mrp_work_orders o WHERE o.id=d.work_order_id` + inBooksOf + `d.company_id) place WHERE d.id=$1`
	ownerOfWork     owner = `SELECT d.company_id,place.warehouse,place.branch FROM mrp_work_order_costs d` + placed + `o.warehouse_id FROM mrp_work_orders o WHERE o.id=d.work_order_id` + inBooksOf + `d.company_id) place WHERE d.id=$1`
	ownerOfOrder    owner = `SELECT d.company_id,place.warehouse,place.branch FROM mrp_work_orders d` + placed + `d.warehouse_id` + inBooksOf + `d.company_id) place WHERE d.id=$1`
	ownerOfOutput   owner = `SELECT d.company_id,place.warehouse,place.branch FROM mrp_production_events d` + placed + `o.warehouse_id FROM mrp_work_orders o WHERE o.id=d.work_order_id` + inBooksOf + `d.company_id) place WHERE d.id=$1`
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
		h.company = company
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
	b.Company, h.company = *company, *company
	return b, nil
}
