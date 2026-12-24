package integration

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

// owner is the query for the company of a document. Customers and suppliers decide where a
// document has no column of its own; a supplier may be shared, so its invoice comes first.
type owner string

const (
	ownerOfARInvoice  owner = `SELECT c.company_id FROM ar_invoices d JOIN customers c ON c.id=d.customer_id WHERE d.id=$1`
	ownerOfARPayment  owner = `SELECT c.company_id FROM ar_payments d JOIN ar_invoices i ON i.id=d.ar_invoice_id JOIN customers c ON c.id=i.customer_id WHERE d.id=$1`
	ownerOfCreditNote owner = `SELECT c.company_id FROM ar_credit_notes d JOIN customers c ON c.id=d.customer_id WHERE d.id=$1`
	ownerOfAPInvoice  owner = `SELECT COALESCE(d.company_id,s.company_id) FROM ap_invoices d JOIN suppliers s ON s.id=d.supplier_id WHERE d.id=$1`
	ownerOfAPPayment  owner = `SELECT COALESCE(i.company_id,s.company_id) FROM ap_payments d
		LEFT JOIN LATERAL (SELECT a.ap_invoice_id FROM ap_payment_allocations a WHERE a.ap_payment_id=d.id ORDER BY a.ap_invoice_id LIMIT 1) a ON TRUE
		LEFT JOIN ap_invoices i ON i.id=COALESCE(d.ap_invoice_id,a.ap_invoice_id) LEFT JOIN suppliers s ON s.id=COALESCE(d.supplier_id,i.supplier_id) WHERE d.id=$1`
	ownerOfDebitNote owner = `SELECT COALESCE(i.company_id,s.company_id) FROM ap_debit_notes d JOIN ap_invoices i ON i.id=d.ap_invoice_id JOIN suppliers s ON s.id=d.supplier_id WHERE d.id=$1`
	ownerOfReceipt   owner = `SELECT COALESCE(d.company_id,o.company_id,b.company_id) FROM grns d LEFT JOIN pos o ON o.id=d.po_id JOIN warehouses w ON w.id=d.warehouse_id JOIN branches b ON b.id=w.branch_id WHERE d.id=$1`
	ownerOfWarehouse owner = `SELECT b.company_id FROM warehouses d JOIN branches b ON b.id=d.branch_id WHERE d.id=$1`
	ownerOfTicket    owner = `SELECT d.company_id FROM pos_tickets d WHERE d.id=$1`
	ownerOfMaterial  owner = `SELECT d.company_id FROM mrp_material_movements d WHERE d.id=$1`
	ownerOfOutput    owner = `SELECT d.company_id FROM mrp_production_events d WHERE d.id=$1`
)

// companyOf returns the company of a document, read on the transaction that posts it.
func (h *Hooks) companyOf(ctx context.Context, tx pgx.Tx, query owner, id int64) (int64, error) {
	if h.owns != nil {
		return h.owns(query, id)
	}
	var company *int64
	err := tx.QueryRow(ctx, string(query), id).Scan(&company)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("integration: company of document %d: %w", id, err)
	}
	if company == nil || *company <= 0 {
		return 0, fmt.Errorf("integration: document %d: %w", id, shared.ErrCompanyRequired)
	}
	return *company, nil
}
