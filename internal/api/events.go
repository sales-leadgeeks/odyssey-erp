package api

import (
	"slices"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Event is something that others can be told. Migration 000252 announces them, in the transaction in which they happen.
type Event struct {
	Type, Label string
	Opens       string // the right to see such a thing on its page
}

// Test is sent when somebody asks for it, to see that an address answers.
const testEvent = "webhook.test"

// Events are those that can be subscribed to. TestEveryEventIsAnnounced compares them with the database.
var Events = []Event{
	{"sales_order.confirmed", "Pesanan penjualan dikonfirmasi / Sales order confirmed", shared.PermSalesOrderView},
	{"sales_order.completed", "Pesanan penjualan selesai / Sales order completed", shared.PermSalesOrderView},
	{"sales_order.cancelled", "Pesanan penjualan dibatalkan / Sales order cancelled", shared.PermSalesOrderView},
	{"delivery.shipped", "Pengiriman berangkat / Delivery on its way", shared.PermDeliveryOrderView},
	{"delivery.delivered", "Pengiriman diterima / Delivery received", shared.PermDeliveryOrderView},
	{"delivery.cancelled", "Pengiriman dibatalkan / Delivery cancelled", shared.PermDeliveryOrderView},
	{"invoice.posted", "Faktur diposting / Invoice posted", shared.PermFinanceARView},
	{"invoice.paid", "Faktur lunas / Invoice paid", shared.PermFinanceARView},
	{"invoice.reopened", "Faktur terbuka lagi karena pembayarannya dibalik / Invoice open again, as its payment was reversed", shared.PermFinanceARView},
	{"invoice.voided", "Faktur dibatalkan / Invoice voided", shared.PermFinanceARView},
	{"credit_note.posted", "Nota kredit diposting / Credit note posted", shared.PermFinanceARCreditNoteView},
	{"credit_note.voided", "Nota kredit dibatalkan / Credit note voided", shared.PermFinanceARCreditNoteView},
	{"payment.recorded", "Pembayaran pelanggan dicatat / Customer payment recorded", shared.PermFinanceARView},
	{"payment.reversed", "Pembayaran pelanggan dibalik / Customer payment reversed", shared.PermFinanceARView},
	{"payment.refunded", "Uang dikembalikan ke pelanggan / Money paid back to a customer", shared.PermFinanceARView},
	{"purchase_order.approved", "Pesanan pembelian disetujui / Purchase order approved", shared.PermProcurementView},
	{"purchase_order.closed", "Pesanan pembelian ditutup / Purchase order closed", shared.PermProcurementView},
	{"purchase_order.cancelled", "Pesanan pembelian dibatalkan / Purchase order cancelled", shared.PermProcurementView},
	{"goods_receipt.posted", "Barang diterima / Goods received", shared.PermProcurementView},
	{"supplier_invoice.posted", "Tagihan pemasok diposting / Supplier invoice posted", shared.PermFinanceAPView},
	{"supplier_invoice.paid", "Tagihan pemasok lunas / Supplier invoice paid", shared.PermFinanceAPView},
	{"supplier_invoice.reopened", "Tagihan pemasok terbuka lagi karena pembayarannya dibalik / Supplier invoice open again, as its payment was reversed", shared.PermFinanceAPView},
	{"supplier_invoice.voided", "Tagihan pemasok dibatalkan / Supplier invoice voided", shared.PermFinanceAPView},
	{"supplier_payment.recorded", "Pembayaran ke pemasok dicatat / Supplier payment recorded", shared.PermFinanceAPView},
	{"supplier_payment.reversed", "Pembayaran ke pemasok dibalik / Supplier payment reversed", shared.PermFinanceAPView},
	{"supplier_payment.refunded", "Uang kembali dari pemasok / Money back from a supplier", shared.PermFinanceAPView},
	{"product.created", "Produk baru / New product", shared.PermMasterView},
	{"product.changed", "Produk diubah / Product changed", shared.PermMasterView},
	{"customer.created", "Pelanggan baru / New customer", shared.PermCustomerView},
	{"customer.changed", "Pelanggan diubah / Customer changed", shared.PermCustomerView},
	{"supplier.created", "Pemasok baru / New supplier", shared.PermMasterView},
	{"supplier.changed", "Pemasok diubah / Supplier changed", shared.PermMasterView},
	{"project.created", "Proyek baru / New project", shared.PermProjectsView},
	{"project.changed", "Proyek diubah / Project changed", shared.PermProjectsView},
}

// EventsFor are those that somebody with these rights may send elsewhere: who may not see invoices here does not get them
// at another address.
func EventsFor(rights []string) []Event {
	return slices.DeleteFunc(slices.Clone(Events), func(e Event) bool { return !slices.Contains(rights, e.Opens) })
}

// Scope is something that a key may do.
type Scope struct{ Name, Label string }

// Scopes are all of them.
var Scopes = []Scope{
	{"api.read", "Mengetahui perusahaan kunci ini / Know the company of this key"},
	{"projects.read", "Membaca proyek / Read projects"},
	{"projects.write", "Membuat proyek / Create projects"},
	{"sales.read", "Membaca pesanan penjualan dan pengiriman / Read sales orders and deliveries"},
	{"receivables.read", "Membaca faktur, nota kredit dan pembayaran pelanggan / Read invoices, credit notes and payments of customers"},
	{"purchasing.read", "Membaca pesanan pembelian dan penerimaan barang / Read purchase orders and goods receipts"},
	{"payables.read", "Membaca tagihan pemasok dan pembayarannya / Read supplier invoices and their payments"},
	{"masterdata.read", "Membaca produk, pelanggan dan pemasok / Read products, customers and suppliers"},
	{ScopeReadings, "Mengirim pembacaan sensor / Send readings of sensors"},
	{ScopeResults, "Mengirim hasil alat uji / Send results of test equipment"},
	{"webhooks.write", "Membuat webhook / Create webhooks"},
	{"webhooks.manage", "Melihat dan mengulang webhook / See and repeat webhooks"},
	{"api.manage", "Membuat dan mencabut kunci / Create and revoke keys"},
}

func knownScope(scope string) bool {
	return slices.ContainsFunc(Scopes, func(s Scope) bool { return s.Name == scope })
}
