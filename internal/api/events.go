package api

import "slices"

// Event is something that others can be told. Migration 000252 announces them, in the transaction in which they happen.
type Event struct{ Type, Label string }

// Test is sent when somebody asks for it, to see that an address answers.
const testEvent = "webhook.test"

// Events are those that can be subscribed to. TestEveryEventIsAnnounced compares them with the database.
var Events = []Event{
	{"sales_order.confirmed", "Pesanan penjualan dikonfirmasi / Sales order confirmed"},
	{"sales_order.completed", "Pesanan penjualan selesai / Sales order completed"},
	{"sales_order.cancelled", "Pesanan penjualan dibatalkan / Sales order cancelled"},
	{"delivery.shipped", "Pengiriman berangkat / Delivery on its way"},
	{"delivery.delivered", "Pengiriman diterima / Delivery received"},
	{"delivery.cancelled", "Pengiriman dibatalkan / Delivery cancelled"},
	{"invoice.posted", "Faktur diposting / Invoice posted"},
	{"invoice.paid", "Faktur lunas / Invoice paid"},
	{"invoice.voided", "Faktur dibatalkan / Invoice voided"},
	{"credit_note.posted", "Nota kredit diposting / Credit note posted"},
	{"credit_note.voided", "Nota kredit dibatalkan / Credit note voided"},
	{"payment.recorded", "Pembayaran pelanggan dicatat / Customer payment recorded"},
	{"payment.reversed", "Pembayaran pelanggan dibalik / Customer payment reversed"},
	{"payment.refunded", "Uang dikembalikan ke pelanggan / Money paid back to a customer"},
	{"purchase_order.approved", "Pesanan pembelian disetujui / Purchase order approved"},
	{"purchase_order.closed", "Pesanan pembelian ditutup / Purchase order closed"},
	{"purchase_order.cancelled", "Pesanan pembelian dibatalkan / Purchase order cancelled"},
	{"goods_receipt.posted", "Barang diterima / Goods received"},
	{"supplier_invoice.posted", "Tagihan pemasok diposting / Supplier invoice posted"},
	{"supplier_invoice.paid", "Tagihan pemasok lunas / Supplier invoice paid"},
	{"supplier_invoice.voided", "Tagihan pemasok dibatalkan / Supplier invoice voided"},
	{"supplier_payment.recorded", "Pembayaran ke pemasok dicatat / Supplier payment recorded"},
	{"supplier_payment.reversed", "Pembayaran ke pemasok dibalik / Supplier payment reversed"},
	{"supplier_payment.refunded", "Uang kembali dari pemasok / Money back from a supplier"},
	{"product.created", "Produk baru / New product"},
	{"product.changed", "Produk diubah / Product changed"},
	{"customer.created", "Pelanggan baru / New customer"},
	{"customer.changed", "Pelanggan diubah / Customer changed"},
	{"supplier.created", "Pemasok baru / New supplier"},
	{"supplier.changed", "Pemasok diubah / Supplier changed"},
	{"project.created", "Proyek baru / New project"},
	{"project.changed", "Proyek diubah / Project changed"},
}

func known(event string) bool {
	return slices.ContainsFunc(Events, func(e Event) bool { return e.Type == event })
}

// Scope is something that a key may do.
type Scope struct{ Name, Label string }

// Scopes are all of them.
var Scopes = []Scope{
	{"api.read", "Mengetahui perusahaan kunci ini / Know the company of this key"},
	{"projects.read", "Membaca proyek / Read projects"},
	{"projects.write", "Membuat proyek / Create projects"},
	{ScopeReadings, "Mengirim pembacaan sensor / Send readings of sensors"},
	{ScopeResults, "Mengirim hasil alat uji / Send results of test equipment"},
	{"webhooks.write", "Membuat webhook / Create webhooks"},
	{"webhooks.manage", "Melihat dan mengulang webhook / See and repeat webhooks"},
	{"api.manage", "Membuat dan mencabut kunci / Create and revoke keys"},
}

func knownScope(scope string) bool {
	return slices.ContainsFunc(Scopes, func(s Scope) bool { return s.Name == scope })
}
