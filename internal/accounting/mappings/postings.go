package mappings

// Posting is one side of an automatic journal, for which somebody has to choose
// an account.
type Posting struct {
	Module, Key string
	Group       string // Indonesian / English, as on the pages
	Label       string
	Types       []string // of the accounts that make sense
}

var (
	money      = []string{"ASSET"}
	receivable = []string{"ASSET"}
	stock      = []string{"ASSET"}
	payable    = []string{"LIABILITY"}
	revenue    = []string{"REVENUE"}
	expense    = []string{"EXPENSE"}
	gain       = []string{"REVENUE", "EXPENSE"}
	taxes      = []string{"LIABILITY", "ASSET"}
	absorbed   = []string{"EXPENSE", "LIABILITY"}
	clearing   = []string{"EQUITY"}
)

// Postings lists every account the posting hooks look up.
// TestEveryPostingIsListed compares it with their source.
var Postings = []Posting{
	{"AR", "ar.invoice.ar", "Penjualan / Sales", "Piutang usaha / Receivables", receivable},
	{"AR", "ar.invoice.revenue", "Penjualan / Sales", "Pendapatan / Revenue", revenue},
	{"AR", "ar.invoice.tax", "Penjualan / Sales", "PPN keluaran / Output tax", taxes},
	{"AR", "ar.payment.cash", "Penjualan / Sales", "Kas atau bank penerimaan / Cash or bank received", money},
	{"AR", "ar.payment.ar", "Penjualan / Sales", "Piutang yang dilunasi / Receivables settled", receivable},
	{"AR", "ar.advance", "Penjualan / Sales", "Uang muka pelanggan, akun tersendiri; kosong = tidak dapat dicatat / Advances of customers, an account of their own; empty = none can be recorded", payable},
	{"AR", "ar.advance.difference", "Penjualan / Sales", "Selisih kurs saat uang muka pelanggan dipakai; kosong = laba atau rugi kurs terealisasi / Exchange difference when an advance of a customer is used; empty = realized exchange gain or loss", gain},
	{"AR", "ar.return.cogs", "Penjualan / Sales", "Harga pokok penjualan, juga dari barang yang diretur; kosong = selisih kurang persediaan / Cost of goods sold, and of those that come back; empty = loss of stock", expense},
	{"POS", "pos.cash", "Penjualan / Sales", "Kas kasir / Till", money},
	{"POS", "pos.card", "Penjualan / Sales", "Uang kartu dari kasir, dalam perjalanan ke bank; kosong = kas kasir / Card money of the till on its way to the bank; empty = till", money},
	{"POS", "pos.transfer", "Penjualan / Sales", "Uang QRIS dan transfer dari kasir, dalam perjalanan ke bank; kosong = kas kasir / QRIS and transfers of the till on their way to the bank; empty = till", money},
	{"POS", "pos.fee", "Penjualan / Sales", "Biaya bank atas uang kasir / Charges of the bank on money of the till", expense},
	{"POS", "pos.difference", "Penjualan / Sales", "Selisih laci kasir / Differences of the drawer", gain},
	{"POS", "pos.sales", "Penjualan / Sales", "Penjualan kasir / Point of sale revenue", revenue},

	{"GRN", "grn.inventory", "Pembelian / Purchasing", "Persediaan barang diterima / Stock received", stock},
	{"GRN", "grn.grir", "Pembelian / Purchasing", "Barang diterima belum ditagih / Goods received not invoiced", payable},
	{"GRN", "grn.variance", "Pembelian / Purchasing", "Selisih antara penerimaan dan tagihan; kosong = tidak dapat dibersihkan / Difference between receipt and invoice; empty = cannot be cleared", gain},
	{"AP", "ap.invoice.ap", "Pembelian / Purchasing", "Utang usaha / Payables", payable},
	{"AP", "ap.invoice.expense", "Pembelian / Purchasing", "Beban tanpa penerimaan barang / Expense without a receipt", expense},
	{"AP", "ap.invoice.tax_input", "Pembelian / Purchasing", "PPN masukan / Input tax", taxes},
	{"AP", "ap.invoice.inventory", "Pembelian / Purchasing", "Persediaan, penerimaan tanpa jurnal / Stock, receipt without a journal", stock},
	{"AP", "ap.payment.ap", "Pembelian / Purchasing", "Utang yang dibayar / Payables settled", payable},
	{"AP", "ap.payment.cash", "Pembelian / Purchasing", "Kas atau bank pembayaran / Cash or bank paid", money},
	{"AP", "ap.payment.fee", "Pembelian / Purchasing", "Biaya bank / Bank charges", expense},
	{"AP", "ap.payment.fx_loss", "Pembelian / Purchasing", "Selisih kurs pembayaran / Payment exchange difference", gain},
	{"AP", "ap.advance", "Pembelian / Purchasing", "Uang muka kepada pemasok, akun tersendiri; kosong = tidak dapat dicatat / Advances to suppliers, an account of their own; empty = none can be recorded", receivable},
	{"AP", "ap.advance.difference", "Pembelian / Purchasing", "Selisih kurs saat uang muka kepada pemasok dipakai; kosong = laba atau rugi kurs terealisasi / Exchange difference when an advance to a supplier is used; empty = realized exchange gain or loss", gain},
	{"AP", "ap.debit_note.ap", "Pembelian / Purchasing", "Utang pada nota debit / Payables on a debit note", payable},
	{"AP", "ap.debit_note.expense", "Pembelian / Purchasing", "Beban pada nota debit / Expense on a debit note", expense},
	{"AP", "ap.debit_note.inventory", "Pembelian / Purchasing", "Persediaan pada nota debit / Stock on a debit note", stock},

	{"FREIGHT", "freight.accrued", "Biaya pengiriman / Freight", "Biaya pengiriman belum ditagih; kosong = tidak dibukukan / Freight not billed yet; empty = nothing is posted", payable},
	{"FREIGHT", "freight.difference", "Biaya pengiriman / Freight", "Bagian barang yang sudah keluar, dan selisih tagihan / Share of goods that are gone, and differences of bills", expense},
	{"FREIGHT", "freight.expense", "Biaya pengiriman / Freight", "Biaya pengiriman ke pelanggan / Freight to customers", expense},
	{"FREIGHT", "freight.own", "Biaya pengiriman / Freight", "Biaya perjalanan sendiri, dikurangi saat menjadi harga pokok / Costs of own trips, less what becomes part of the cost of goods", expense},

	{"INVENTORY", "inventory.adjustment.inventory", "Persediaan / Stock", "Persediaan / Stock", stock},
	{"INVENTORY", "inventory.adjustment.gain", "Persediaan / Stock", "Selisih lebih / Gain", gain},
	{"INVENTORY", "inventory.adjustment.loss", "Persediaan / Stock", "Selisih kurang / Loss", expense},
	{"INVENTORY", "inventory.maintenance.expense", "Persediaan / Stock", "Suku cadang untuk pemeliharaan / Spare parts used for maintenance", expense},
	{"INVENTORY", "inventory.transfer.in_transit", "Persediaan / Stock", "Barang dalam perjalanan antar gudang; kosong = persediaan / Goods on their way between warehouses; empty = stock", stock},
	{"INVENTORY", "manufacturing.wip.inventory", "Persediaan / Stock", "Barang dalam proses / Work in progress", stock},
	{"INVENTORY", "manufacturing.finished_goods.inventory", "Persediaan / Stock", "Barang jadi / Finished goods", stock},
	{"INVENTORY", "manufacturing.work.absorbed", "Persediaan / Stock", "Kerja dan mesin yang masuk biaya barang; kosong = tidak masuk / Work and machines in the cost of goods; empty = left out", absorbed},
	{"INVENTORY", "manufacturing.subcontract.cost", "Persediaan / Stock", "Langkah produksi yang dikerjakan pemasok; kosong = tidak masuk biaya barang / Steps of production done by suppliers; empty = left out of the cost of goods", expense}, // the invoice of goods that come after their order has closed stays here
	{"INVENTORY", "manufacturing.variance", "Persediaan / Stock", "Sisa saat perintah produksi ditutup: pembulatan, dan kerja yang tidak menjadi barang; kosong = tetap di barang dalam proses / Left when a production order closes: rounding, and work that became no goods; empty = stays in work in progress", gain},

	{"OPENING", "opening.clearing", "Saldo awal / Opening balances", "Lawan semua saldo awal; tidak bersisa sesudah dibukukan / The other side of all opening balances; nothing is left on it when they are posted", clearing},

	{"FX", "fx.realized.gain", "Kurs / Exchange rates", "Laba kurs terealisasi / Realized gain", gain},
	{"FX", "fx.realized.loss", "Kurs / Exchange rates", "Rugi kurs terealisasi / Realized loss", gain},
	{"FX", "fx.revaluation.gain", "Kurs / Exchange rates", "Laba revaluasi / Revaluation gain", gain},
	{"FX", "fx.revaluation.loss", "Kurs / Exchange rates", "Rugi revaluasi / Revaluation loss", gain},
}

// first are the postings of nearly every company: it sells, buys, is paid and pays, and has stock. The others are needed by
// those who use a till, produce, or trade in other currencies.
var first = map[string]bool{
	"ar.invoice.ar": true, "ar.invoice.revenue": true, "ar.invoice.tax": true, "ar.payment.cash": true, "ar.payment.ar": true,
	"grn.inventory": true, "grn.grir": true, "ap.invoice.ap": true, "ap.invoice.expense": true, "ap.invoice.tax_input": true, "ap.payment.ap": true, "ap.payment.cash": true,
	"inventory.adjustment.inventory": true, "inventory.adjustment.gain": true, "inventory.adjustment.loss": true,
}

// First says whether nearly every company needs an account for it.
func (p Posting) First() bool { return first[p.Key] }
