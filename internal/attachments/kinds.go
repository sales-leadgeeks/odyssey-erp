package attachments

import "github.com/odyssey-erp/odyssey-erp/internal/shared"

// kind is a sort of record that has files.
type kind struct {
	key    string   // in addresses and in document_links
	name   string   // "Indonesian / English"
	entity string   // in the audit trail
	page   string   // its page, up to the id. Without one the files have a page of their own,
	lists  []string // which somebody with each of see comes from
	// Whoever holds one of see opens the page of the record, and with it the files; with one of change they attach and
	// remove. Both as the routes of the module ask for them, in the active company and branch.
	see, change []string
	// find gives the number of record $1 of company $2, and whether it is still a draft.
	find string
}

// kinds are all of them. A page shows its files with {{ template "partials/documents/files.html" . }}.
var kinds = []kind{
	{
		key: "ar-invoice", name: "Faktur penjualan / Sales invoice", entity: "ar_invoice", page: "/finance/ar/invoices/",
		see: []string{shared.PermFinanceARView}, change: []string{shared.PermFinanceAREdit},
		find: `SELECT number,status='DRAFT' FROM ar_invoices WHERE id=$1 AND company_id=$2`,
	},
	{
		key: "ap-invoice", name: "Faktur pemasok / Supplier invoice", entity: "ap_invoice", page: "/finance/ap/invoices/",
		see: []string{shared.PermFinanceAPView}, change: []string{shared.PermFinanceAPCreate},
		find: `SELECT i.number,i.status='DRAFT' FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.id=$1 AND COALESCE(i.company_id,s.company_id)=$2`,
	},
	{
		key: "purchase-order", name: "Pesanan pembelian / Purchase order", entity: "purchase_order", page: "/procurement/pos/",
		see: []string{shared.PermProcurementView}, change: []string{shared.PermProcurementEdit},
		find: `SELECT number,status='DRAFT' FROM pos WHERE id=$1 AND company_id=$2`,
	},
	{
		key: "goods-receipt", name: "Penerimaan barang / Goods receipt", entity: "goods_receipt", page: "/procurement/grns/",
		see: []string{shared.PermProcurementView, shared.PermProcurementReceive}, change: []string{shared.PermProcurementReceive},
		find: `SELECT number,status='DRAFT' FROM grns WHERE id=$1 AND company_id=$2`,
	},
	{
		key: "sales-order", name: "Pesanan penjualan / Sales order", entity: "sales_order", page: "/sales/orders/",
		see: []string{shared.PermSalesOrderView}, change: []string{shared.PermSalesOrderEdit},
		find: `SELECT doc_number,status='DRAFT' FROM sales_orders WHERE id=$1 AND company_id=$2`,
	},
	{
		key: "delivery-order", name: "Surat jalan / Delivery order", entity: "delivery_order", page: "/delivery/orders/",
		see: []string{shared.PermDeliveryOrderView}, change: []string{shared.PermDeliveryOrderEdit},
		find: `SELECT doc_number,status='DRAFT' FROM delivery_orders WHERE id=$1 AND company_id=$2`,
	},
	{
		// Entries that the program makes belong to a document that has the papers.
		key: "journal", name: "Jurnal / Journal", entity: "journal_entry", page: "/accounting/journals/",
		see: []string{shared.PermFinanceGLView}, change: []string{shared.PermFinanceGLEdit},
		find: `SELECT number::text,FALSE FROM journal_entries WHERE id=$1 AND company_id=$2 AND source_module='MANUAL'`,
	},
	{
		key: "fixed-asset", name: "Aset tetap / Fixed asset", entity: "fixed_asset", lists: []string{"/accounting/fixed-assets"},
		see: []string{shared.PermFinanceGLView}, change: []string{shared.PermFinanceGLEdit},
		find: `SELECT number||' · '||name,FALSE FROM fixed_assets WHERE id=$1 AND company_id=$2`,
	},
	{
		// The employee gives their receipt in the portal; this is for those who check and pay claims.
		key: "expense-claim", name: "Klaim biaya / Expense claim", entity: "hr_expense_claim", lists: []string{"/hr/expenses", "/hr/expenses/payments"},
		see: []string{shared.PermHRExpenseAdmin, shared.PermHRExpensePay}, change: []string{shared.PermHRExpenseAdmin},
		find: `SELECT e.name||' · '||c.category||' · '||TO_CHAR(c.claim_date,'DD-MM-YYYY'),c.status='PENDING' FROM hr_expense_claims c JOIN hr_employees e ON e.id=c.employee_id AND e.company_id=c.company_id WHERE c.id=$1 AND c.company_id=$2`,
	},
}
