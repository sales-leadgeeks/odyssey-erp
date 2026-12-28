package reporting

import (
	"slices"
	"strconv"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Kind is what a column holds.
type Kind string

// Kinds of columns. A quantity is counted in a unit and money is in a currency; numbers in different ones are never added.
const (
	Text     Kind = "text"
	Date     Kind = "date"
	Number   Kind = "number"
	Quantity Kind = "quantity"
	Money    Kind = "money"
)

// Column is one of a dataset. Name is "Indonesian / English".
type Column struct {
	Key, Name string
	Kind      Kind
	In        string            // the column with the currency or the unit; money without one is in the currency of the company
	Average   bool              // what is said of several rows is their average and not their sum, as of days
	Personal  bool              // says something about a person
	Words     map[string]string // for a text that is a code

	// from works a number out of others, also of rows that were put together and of all of them, where neither a sum nor an
	// average of it would be right. It is not in the statement.
	from  func(value func(key string) fx.Decimal, days int) (fx.Decimal, bool)
	needs []string
}

func (c Column) isNumber() bool { return c.Kind != Text && c.Kind != Date }

// Covers is what the period of a report means for a dataset.
type Covers int

// A dataset has what happened from one day to another, how things are at the end of a day, or how they are now.
const (
	FromTo Covers = iota
	AtTheEnd
	Now
)

// Part are rows of a dataset that need another permission besides that of the dataset. Whoever does not have it gets the
// report without them, and is told so.
type Part struct {
	Name  string
	Opens []string // any of these permissions
}

// Dataset is something that people can make reports of. Its statement is written out: it takes the company as $1, and
// from FromTo the first and the last day as $2 and $3, from AtTheEnd the day as $2. One with a part has one more: whether
// its rows are wanted. It returns the columns in their order.
type Dataset struct {
	Key, Name, About string
	Group            string
	Opens            []string // any of these permissions
	Part             *Part    // nil for one that is open as a whole
	Covers           Covers
	People           string // the column with a number of people, of whom a few are not shown
	Columns          []Column
	Start            []string // the columns that a new report has
	Over             string   // the period that it has
	Alone            bool     // a new report shows every row
	SQL              string
	Link             string // leads to the page that shows the same
}

// rowsKey is the column that every dataset has besides its own, unless it is about persons: how many people are in a group
// is not for everybody.
const rowsKey = "rows"

func (d Dataset) personal() bool {
	return slices.ContainsFunc(d.Columns, func(c Column) bool { return c.Personal })
}

// Offers are the columns that a report can have.
func (d Dataset) Offers() []Column {
	if d.personal() || d.People != "" {
		return d.Columns
	}
	return append(slices.Clone(d.Columns), Column{Key: rowsKey, Name: "Jumlah baris / Number of rows", Kind: Number})
}

// Column finds a column.
func (d Dataset) Column(key string) (Column, bool) {
	offers := d.Offers()
	at := slices.IndexFunc(offers, func(c Column) bool { return c.Key == key })
	if at < 0 {
		return Column{}, false
	}
	return offers[at], true
}

// Find returns a dataset.
func Find(key string) (Dataset, bool) {
	at := slices.IndexFunc(Datasets, func(d Dataset) bool { return d.Key == key })
	if at < 0 {
		return Dataset{}, false
	}
	return Datasets[at], true
}

// OpenTo says whether somebody with these permissions may see the dataset.
func (d Dataset) OpenTo(granted []string) bool {
	return slices.ContainsFunc(d.Opens, func(p string) bool { return slices.Contains(granted, p) })
}

// whole says whether somebody with these permissions sees all rows of the dataset.
func (d Dataset) whole(granted []string) bool {
	return d.Part == nil || slices.ContainsFunc(d.Part.Opens, func(p string) bool { return slices.Contains(granted, p) })
}

const (
	groupSales      = "Penjualan / Sales"
	groupPurchasing = "Pengadaan / Purchasing"
	groupStock      = "Persediaan / Stock"
	groupFinance    = "Keuangan / Finance"
	groupProduction = "Produksi / Production"
	groupPeople     = "Kepegawaian / People"
)

// Columns that several datasets have.
var (
	currency     = Column{Key: "currency", Name: "Mata uang / Currency", Kind: Text}
	unit         = Column{Key: "unit", Name: "Satuan dasar / Base unit", Kind: Text} // of the product, whatever a document was written in
	month        = Column{Key: "month", Name: "Bulan / Month", Kind: Text}
	sku          = Column{Key: "sku", Name: "Kode produk / Product code", Kind: Text}
	product      = Column{Key: "product", Name: "Produk / Product", Kind: Text}
	category     = Column{Key: "category", Name: "Kategori / Category", Kind: Text}
	warehouse    = Column{Key: "warehouse", Name: "Gudang / Warehouse", Kind: Text}
	customerCode = Column{Key: "customer_code", Name: "Kode pelanggan / Customer code", Kind: Text}
	customer     = Column{Key: "customer", Name: "Pelanggan / Customer", Kind: Text}
	supplierCode = Column{Key: "supplier_code", Name: "Kode pemasok / Supplier code", Kind: Text}
	supplier     = Column{Key: "supplier", Name: "Pemasok / Supplier", Kind: Text}
	department   = Column{Key: "department", Name: "Departemen / Department", Kind: Text}
	document     = Column{Key: "document", Name: "Nomor dokumen / Document number", Kind: Text}
)

func money(key, name, in string) Column { return Column{Key: key, Name: name, Kind: Money, In: in} }

func quantity(key, name string) Column {
	return Column{Key: key, Name: name, Kind: Quantity, In: "unit"}
}

var overdueWords = map[string]string{"0": "Belum jatuh tempo / Not due", "1": "1–30 hari / days", "2": "31–60 hari / days", "3": "61–90 hari / days", "4": "Lebih dari 90 hari / Over 90 days", "-": "Dana yang belum dipakai / Money not used yet"}

var accountTypes = map[string]string{"ASSET": "Aset / Asset", "LIABILITY": "Kewajiban / Liability", "EQUITY": "Ekuitas / Equity", "REVENUE": "Pendapatan / Revenue", "EXPENSE": "Beban / Expense"}

// Datasets are all that there are. What is not among them cannot be named in a report. Salaries, overtime cost and what
// leave is worth are not: they stay on their own pages with their own permission.
var Datasets = []Dataset{
	{
		Key: "sales", Name: "Penjualan per pelanggan dan produk / Sales by customer and product", Group: groupSales, Opens: []string{shared.PermFinanceARView},
		About: "Setiap baris faktur, nota kredit, dan tiket kasir pada hari dibukukannya. Faktur yang dibatalkan muncul lagi dengan minus. / Every line of an invoice, a credit note and a ticket of the till, on the day when it was posted. An invoice that was voided is there again below zero.",
		Columns: []Column{
			{Key: "day", Name: "Tanggal / Date", Kind: Date}, month,
			{Key: "kind", Name: "Jenis / Kind", Kind: Text, Words: map[string]string{"INVOICE": "Faktur / Invoice", "VOID": "Faktur dibatalkan / Invoice voided", "CREDIT": "Nota kredit / Credit note", "CREDIT_VOID": "Nota kredit dibatalkan / Credit note voided", "TILL": "Kasir / Till", "TILL_RETURN": "Retur kasir / Return at the till"}},
			document, customerCode, customer, sku, product, category,
			quantity("quantity", "Jumlah / Quantity"), unit,
			money("net", "Nilai tanpa pajak / Net", "currency"), money("tax", "Pajak / Tax", "currency"), currency,
			money("net_base", "Nilai tanpa pajak, dikonversi / Net, converted", ""),
		},
		Part:  &Part{Name: "Penjualan kasir / Sales of the till", Opens: []string{shared.PermPOSView, shared.PermPOSManage}},
		Start: []string{"customer", "product", "quantity", "net"}, Over: "last-month",
		SQL: salesSQL,
	},
	{
		Key: "open-orders", Name: "Pesanan yang belum dikirim / Orders not delivered yet", Group: groupSales, Opens: []string{shared.PermSalesOrderView}, Covers: Now, Link: "/sales/orders",
		About: "Baris pesanan penjualan yang dikonfirmasi dan masih harus dikirim, sekarang. / Lines of confirmed sales orders that are still to be delivered, now.",
		Columns: []Column{
			document, {Key: "ordered_on", Name: "Tanggal pesanan / Order date", Kind: Date}, {Key: "expected_on", Name: "Dijanjikan / Promised for", Kind: Date},
			{Key: "days_late", Name: "Hari terlambat / Days late", Kind: Number, Average: true},
			customerCode, customer, sku, product, category,
			quantity("ordered", "Dipesan / Ordered"), quantity("remaining", "Belum dikirim / Not delivered"), unit,
			money("value", "Nilai yang belum dikirim, tanpa pajak / Value not delivered, net", "currency"), currency,
		},
		Start: []string{"document", "expected_on", "customer", "product", "remaining", "value"}, Over: "today", Alone: true,
		SQL: openOrdersSQL,
	},
	{
		Key: "purchases", Name: "Pembelian per pemasok dan produk / Purchases by supplier and product", Group: groupPurchasing, Opens: []string{shared.PermFinanceAPView},
		About: "Setiap baris tagihan pemasok dan nota debit pada hari dibukukannya. Tagihan yang dibatalkan muncul lagi dengan minus. / Every line of a supplier invoice and a debit note, on the day when it was posted. An invoice that was voided is there again below zero.",
		Columns: []Column{
			{Key: "day", Name: "Tanggal / Date", Kind: Date}, month,
			{Key: "kind", Name: "Jenis / Kind", Kind: Text, Words: map[string]string{"INVOICE": "Tagihan / Invoice", "VOID": "Tagihan dibatalkan / Invoice voided", "DEBIT": "Nota debit / Debit note", "DEBIT_VOID": "Nota debit dibatalkan / Debit note voided"}},
			document, supplierCode, supplier, sku, product, category,
			quantity("quantity", "Jumlah / Quantity"), unit,
			money("net", "Nilai tanpa pajak / Net", "currency"), money("tax", "Pajak / Tax", "currency"), currency,
			money("net_base", "Nilai tanpa pajak, dikonversi / Net, converted", ""),
		},
		Start: []string{"supplier", "product", "quantity", "net"}, Over: "last-month",
		SQL: purchasesSQL,
	},
	{
		Key: "lead-time", Name: "Waktu tunggu pemasok / Lead time of suppliers", Group: groupPurchasing, Opens: []string{shared.PermProcurementView},
		About: "Setiap baris penerimaan barang untuk pesanan pembelian, dengan hari sejak pesanannya disetujui. / Every line of a goods receipt for a purchase order, with the days since the order was approved.",
		Columns: []Column{
			{Key: "received_on", Name: "Diterima / Received", Kind: Date}, month, supplierCode, supplier, {Key: "order", Name: "Pesanan / Order", Kind: Text}, {Key: "receipt", Name: "Penerimaan / Receipt", Kind: Text},
			sku, product, category, {Key: "ordered_on", Name: "Disetujui / Approved", Kind: Date}, {Key: "expected_on", Name: "Diharapkan / Expected", Kind: Date},
			{Key: "days", Name: "Hari tunggu / Lead time in days", Kind: Number, Average: true}, {Key: "days_late", Name: "Hari terlambat / Days late", Kind: Number, Average: true},
			{Key: "on_time", Name: "Tepat waktu / On time", Kind: Number}, {Key: "late", Name: "Terlambat / Late", Kind: Number}, {Key: "punctual", Name: "Tepat waktu, persen / On time, percent", Kind: Number, from: punctual, needs: []string{"on_time", "late"}},
			quantity("quantity", "Diterima / Quantity received"), unit,
		},
		Start: []string{"supplier", "days", "days_late", "punctual", "rows"}, Over: "last-12-months",
		SQL: leadTimeSQL,
	},
	{
		Key: "stock-turnover", Name: "Perputaran stok / Stock turnover", Group: groupStock, Opens: []string{shared.PermInventoryEdit},
		About: "Untuk setiap gudang dan produk: stok awal, masuk, keluar dan akhir periode, biaya barang yang dijual atau dipakai, dan berapa kali stok rata-rata berputar. / For each warehouse and product: the stock at the beginning, what came in and went out, the stock at the end, the cost of what was sold or used, and how often the average stock turned over.",
		Columns: []Column{
			warehouse, sku, product, category,
			quantity("opening", "Stok awal / Opening stock"), quantity("came_in", "Masuk / In"), quantity("went_out", "Keluar / Out"), quantity("closing", "Stok akhir / Closing stock"), quantity("used", "Dijual atau dipakai / Sold or used"), unit,
			money("opening_value", "Nilai awal / Opening value", ""), money("closing_value", "Nilai akhir / Closing value", ""), money("cost", "Biaya pemakaian / Cost of usage", ""),
			{Key: "turns", Name: "Perputaran / Turnover", Kind: Number, from: turnover, needs: []string{"opening_value", "closing_value", "cost"}}, {Key: "cover", Name: "Cukup untuk hari / Days of cover", Kind: Number, from: daysOfCover, needs: []string{"closing_value", "cost"}},
		},
		Start: []string{"sku", "product", "opening_value", "closing_value", "cost", "turns", "cover"}, Over: "last-12-months",
		SQL: stockTurnoverSQL,
	},
	{
		Key: "idle-stock", Name: "Stok yang tidak bergerak / Stock that does not move", Group: groupStock, Opens: []string{shared.PermInventoryEdit}, Covers: AtTheEnd,
		About: "Stok pada akhir hari itu, dengan hari sejak terakhir dijual atau dipakai. Saring hari diam, misalnya paling sedikit 180, untuk stok mati. / The stock at the end of the day, with the days since something was last sold or used. Filter the idle days, for example at least 180, to see dead stock.",
		Columns: []Column{
			warehouse, sku, product, category, quantity("quantity", "Stok / Stock"), unit, money("value", "Nilai / Value", ""),
			{Key: "last_used", Name: "Terakhir dijual atau dipakai / Last sold or used", Kind: Date}, {Key: "last_in", Name: "Terakhir masuk / Last came in", Kind: Date},
			{Key: "idle_days", Name: "Hari diam / Idle days", Kind: Number, Average: true},
		},
		Start: []string{"warehouse", "sku", "product", "quantity", "value", "last_used", "idle_days"}, Over: "today", Alone: true,
		SQL: idleStockSQL,
	},
	{
		Key: "receivables", Name: "Piutang menurut umur / Receivables by age", Group: groupFinance, Opens: []string{shared.PermFinanceARView}, Covers: AtTheEnd, Link: "/finance/ar/aging",
		About: "Yang masih terutang oleh pelanggan pada akhir hari itu, per faktur, dan uang mereka yang belum dipakai dengan minus. / What customers owed at the end of the day, by invoice, and their money that was not used, below zero.",
		Columns: []Column{
			customerCode, customer, document, {Key: "issued_on", Name: "Tanggal / Date", Kind: Date}, {Key: "due_on", Name: "Jatuh tempo / Due", Kind: Date},
			{Key: "days", Name: "Hari terlambat / Days overdue", Kind: Number, Average: true}, {Key: "age", Name: "Umur / Age", Kind: Text, Words: overdueWords},
			money("open", "Sisa / Open", "currency"), currency, money("open_base", "Sisa, dikonversi / Open, converted", ""),
		},
		Start: []string{"customer", "age", "open"}, Over: "today",
		SQL: receivablesSQL,
	},
	{
		Key: "payables", Name: "Utang menurut umur / Payables by age", Group: groupFinance, Opens: []string{shared.PermFinanceAPView}, Covers: AtTheEnd, Link: "/finance/ap/aging",
		About: "Yang masih terutang kepada pemasok pada akhir hari itu, per tagihan, dan uang kita di sana yang belum dipakai dengan minus. / What we owed suppliers at the end of the day, by invoice, and our money there that was not used, below zero.",
		Columns: []Column{
			supplierCode, supplier, document, {Key: "issued_on", Name: "Tanggal / Date", Kind: Date}, {Key: "due_on", Name: "Jatuh tempo / Due", Kind: Date},
			{Key: "days", Name: "Hari terlambat / Days overdue", Kind: Number, Average: true}, {Key: "age", Name: "Umur / Age", Kind: Text, Words: overdueWords},
			money("open", "Sisa / Open", "currency"), currency, money("open_base", "Sisa, dikonversi / Open, converted", ""),
		},
		Start: []string{"supplier", "age", "open"}, Over: "today",
		SQL: payablesSQL,
	},
	{
		Key: "customer-advances", Name: "Uang muka pelanggan / Advances of customers", Group: groupFinance, Opens: []string{shared.PermFinanceARView}, Covers: AtTheEnd, Link: "/finance/ar/advances",
		About: "Uang yang dibayar pelanggan sebelum ada faktur dan belum dipakai pada akhir hari itu. Tidak termasuk dalam piutang. / Money that customers paid before there was an invoice and that was not used at the end of the day. It is not among the receivables.",
		Columns: []Column{
			customerCode, customer, document, {Key: "paid_on", Name: "Tanggal / Date", Kind: Date}, {Key: "order", Name: "Pesanan / Order", Kind: Text}, {Key: "account", Name: "Akun / Account", Kind: Text},
			money("open", "Sisa / Open", "currency"), money("vat", "Di antaranya PPN / Of which VAT", "currency"), currency, money("open_base", "Sisa tanpa PPN, dikonversi / Open without VAT, converted", ""),
		},
		Start: []string{"customer", "document", "paid_on", "order", "open"}, Over: "today",
		SQL: customerAdvancesSQL,
	},
	{
		Key: "supplier-advances", Name: "Uang muka kepada pemasok / Advances to suppliers", Group: groupFinance, Opens: []string{shared.PermFinanceAPView}, Covers: AtTheEnd, Link: "/finance/ap/advances",
		About: "Uang yang dibayar kepada pemasok sebelum ada tagihan dan belum dipakai pada akhir hari itu. Tidak termasuk dalam utang. / Money that suppliers got before there was an invoice and that was not used at the end of the day. It is not among the payables.",
		Columns: []Column{
			supplierCode, supplier, document, {Key: "paid_on", Name: "Tanggal / Date", Kind: Date}, {Key: "order", Name: "Pesanan / Order", Kind: Text}, {Key: "account", Name: "Akun / Account", Kind: Text},
			money("open", "Sisa / Open", "currency"), money("vat", "Di antaranya PPN / Of which VAT", "currency"), currency, money("open_base", "Sisa tanpa PPN, dikonversi / Open without VAT, converted", ""),
		},
		Start: []string{"supplier", "document", "paid_on", "order", "open"}, Over: "today",
		SQL: supplierAdvancesSQL,
	},
	{
		Key: "ledger", Name: "Buku besar per akun dan bulan / Ledger by account and month", Group: groupFinance, Opens: []string{shared.PermFinanceGLView}, Link: "/accounting/trial-balance",
		About: "Mutasi jurnal yang diposting, per akun, bulan, departemen dan pusat biaya. Kolom laba menjumlahkan pendapatan dikurangi beban. / Movements of posted journals by account, month, department and cost centre. The column of the result adds up revenue less expense.",
		Columns: []Column{
			{Key: "account", Name: "Kode akun / Account code", Kind: Text}, {Key: "account_name", Name: "Akun / Account", Kind: Text}, {Key: "type", Name: "Jenis akun / Account type", Kind: Text, Words: accountTypes}, month,
			department, {Key: "cost_center", Name: "Pusat biaya / Cost centre", Kind: Text},
			money("debit", "Debit / Debit", ""), money("credit", "Kredit / Credit", ""), money("net", "Debit dikurangi kredit / Debit less credit", ""), money("result", "Laba atau rugi / Result", ""),
		},
		Start: []string{"account", "account_name", "month", "debit", "credit", "net"}, Over: "this-year",
		SQL: ledgerSQL,
	},
	{
		Key: "budget", Name: "Anggaran dan realisasi / Budget and actual", Group: groupFinance, Opens: []string{shared.PermFinanceGLView}, Link: "/accounting/budget",
		About: "Anggaran per akun dan bulan di samping yang dibukukan. Bulan yang hanya sebagian ada di periode ikut seluruhnya. / The budget by account and month next to what was booked. A month that is only partly in the period counts as a whole.",
		Columns: []Column{
			{Key: "account", Name: "Kode akun / Account code", Kind: Text}, {Key: "account_name", Name: "Akun / Account", Kind: Text}, {Key: "type", Name: "Jenis akun / Account type", Kind: Text, Words: accountTypes}, month,
			money("planned", "Anggaran / Budget", ""), money("actual", "Realisasi / Actual", ""), money("difference", "Selisih / Difference", ""),
		},
		Start: []string{"account", "account_name", "planned", "actual", "difference"}, Over: "this-year",
		SQL: budgetSQL,
	},
	{
		Key: "production", Name: "Langkah produksi dan jadwalnya / Steps of production and their schedule", Group: groupProduction, Opens: []string{"mrp.view", "mrp.manage"}, Link: "/mrp/analytics",
		About: "Langkah kerja yang dijadwalkan selesai dalam periode ini, dan apakah selesai tepat waktu. / Steps of work orders that were to be finished in the period, and whether they were in time.",
		Columns: []Column{
			{Key: "order", Name: "Perintah kerja / Work order", Kind: Text}, {Key: "step", Name: "Langkah / Step", Kind: Text}, {Key: "work_center", Name: "Tempat kerja / Work centre", Kind: Text}, sku, product, category,
			{Key: "due_on", Name: "Dijadwalkan selesai / Scheduled end", Kind: Date}, month, {Key: "finished_on", Name: "Selesai / Finished", Kind: Date},
			{Key: "on_time", Name: "Tepat waktu / On time", Kind: Number}, {Key: "late", Name: "Terlambat / Late", Kind: Number}, {Key: "punctual", Name: "Tepat waktu, persen / On time, percent", Kind: Number, from: punctual, needs: []string{"on_time", "late"}}, {Key: "unfinished", Name: "Belum selesai / Not finished", Kind: Number},
		},
		Start: []string{"work_center", "on_time", "late", "unfinished", "punctual"}, Over: "last-month",
		SQL: productionSQL,
	},
	{
		Key: "headcount", Name: "Jumlah karyawan / Headcount", Group: groupPeople, Opens: []string{shared.PermHRReportsView}, Covers: AtTheEnd, People: "people", Link: "/hr/dashboard",
		About:   "Karyawan yang bekerja pada akhir hari itu, per departemen dan jenis hubungan kerja. Kelompok yang terdiri dari kurang dari lima orang digabung. / People employed at the end of the day, by department and type of employment. Groups of fewer than five are put together.",
		Columns: []Column{department, {Key: "employment", Name: "Hubungan kerja / Employment", Kind: Text}, {Key: "people", Name: "Orang / People", Kind: Number}},
		Start:   []string{"department", "employment", "people"}, Over: "today",
		SQL: headcountSQL,
	},
	{
		Key: "contract-ends", Name: "Kontrak dan masa percobaan yang berakhir / Contracts and probations that end", Group: groupPeople, Opens: []string{shared.PermHRReportsView}, Link: "/hr/dashboard",
		About: "Karyawan yang kontrak atau masa percobaannya berakhir dalam periode ini, dengan nama. / Employees whose contract or probation ends in the period, by name.",
		Columns: []Column{
			{Key: "ends_on", Name: "Berakhir / Ends", Kind: Date}, {Key: "kind", Name: "Jenis / Kind", Kind: Text, Words: map[string]string{"CONTRACT": "Kontrak / Contract", "PROBATION": "Masa percobaan / Probation"}},
			{Key: "number", Name: "Nomor karyawan / Employee number", Kind: Text, Personal: true}, {Key: "name", Name: "Nama / Name", Kind: Text, Personal: true}, department,
		},
		Start: []string{"ends_on", "kind", "number", "name", "department"}, Over: "next-90-days", Alone: true,
		SQL: contractEndsSQL,
	},
}

func turnover(value func(string) fx.Decimal, _ int) (fx.Decimal, bool) {
	stock := value("opening_value").Add(value("closing_value")).Div(fx.MustDecimal("2"))
	if stock.Cmp(fx.Decimal{}) <= 0 {
		return stock, false
	}
	return value("cost").Div(stock).Round(4), true
}

func daysOfCover(value func(string) fx.Decimal, days int) (fx.Decimal, bool) {
	if value("cost").Cmp(fx.Decimal{}) <= 0 {
		return fx.Decimal{}, false
	}
	return value("closing_value").Mul(whole(days)).Div(value("cost")).Round(2), true
}

func punctual(value func(string) fx.Decimal, _ int) (fx.Decimal, bool) {
	all := value("on_time").Add(value("late"))
	if all.IsZero() {
		return all, false
	}
	return value("on_time").Mul(whole(100)).Div(all).Round(2), true
}

func whole(n int) fx.Decimal { return fx.MustDecimal(strconv.Itoa(n)) }
