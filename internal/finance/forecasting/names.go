package forecasting

import (
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// kinds are the words for what money is about, and the row in which it is compared with what came.
var kinds = map[SourceType]struct{ name, group string }{
	SourceTypeBankBalance:      {"Saldo rekening bank / Balance of a bank account", ""},
	SourceTypeBankTwice:        {"Mutasi yang sudah dicatat / Statement rows recorded before", ""},
	SourceTypeUnseenPayment:    {"Dibayar, belum di rekening / Paid, on no account yet", ""},
	SourceTypeBankMovement:     {"Sudah dicatat untuk hari nanti / Recorded for a later day", groupOther},
	SourceTypeOpenAR:           {"Faktur pelanggan / Customer invoice", groupCustomers},
	SourceTypeSalesOrder:       {"Pesanan penjualan / Sales order", groupCustomers},
	SourceTypeTillMoney:        {"Uang kartu dari kasir / Card money of the till", groupTill},
	SourceTypePostedAP:         {"Tagihan pemasok / Supplier invoice", groupSuppliers},
	SourceTypeApprovedPayment:  {"Batch pembayaran / Payment batch", groupSuppliers},
	SourceTypeApprovedPO:       {"Pesanan pembelian / Purchase order", groupSuppliers},
	SourceTypeApprovedPayroll:  {"Gaji / Payroll", groupPayroll},
	SourceTypeExpenseClaim:     {"Klaim biaya / Expense claims", groupClaims},
	SourceTypeTaxObligation:    {"Pajak dan iuran / Taxes and contributions", groupTaxes},
	SourceTypeManualAdjustment: {"Penyesuaian skenario / Adjustment of the scenario", groupOther},
}

const (
	groupCustomers = "Pelanggan / Customers"
	groupTill      = "Kasir / Till"
	groupSuppliers = "Pemasok / Suppliers"
	groupPayroll   = "Gaji / Payroll"
	groupClaims    = "Klaim biaya / Expense claims"
	groupTaxes     = "Pajak dan iuran / Taxes and contributions"
	groupOther     = "Lainnya / Other"
	groupUnbooked  = "Mutasi yang belum dibukukan / Bank rows that nobody has booked"
)

var groups = []string{groupCustomers, groupTill, groupSuppliers, groupPayroll, groupClaims, groupTaxes, groupOther, groupUnbooked}

// nameOf is what people read for a kind of source.
func nameOf(kind string) string {
	if known, ok := kinds[SourceType(kind)]; ok {
		return known.name
	}
	return kind
}

// Link leads to a document. Route is for pathAllowed: not every release profile serves it.
type Link struct{ Href, Route string }

// places are the pages of what a reference names, by its first word, and the permissions of which one opens them.
var places = map[string]struct{ page, needs string }{
	"ar-invoice":      {"/finance/ar/invoices/{id}", "finance.ar.view"},
	"sales-order":     {"/sales/orders/{id}", "sales.order.view"},
	"ap-invoice":      {"/finance/ap/invoices/{id}", "finance.ap.view"},
	"withheld":        {"/finance/ap/invoices/{id}", "finance.ap.view"},
	"ap-payment":      {"/finance/ap/payments/{id}", "finance.ap.view"},
	"purchase-order":  {"/procurement/pos/{id}", "procurement.view"},
	"payroll-run":     {"/payroll/{id}", "payroll.view payroll.process"},
	"payment-batch":   {"/finance/treasury/batches/{id}", "finance.payment.view"},
	"bank-account":    {"/finance/banking/accounts/{id}", "finance.gl.view"},
	"bank-twice":      {"/finance/banking/accounts/{id}", "finance.gl.view"},
	"bank-movement":   {"/finance/banking/accounts/{id}", "finance.gl.view"},
	"till":            {"/finance/banking/till", "finance.gl.view"},
	"expense-claims":  {"/hr/expenses/payments", "hr.expense.pay"},
	"expense-payment": {"/hr/expenses/payments", "hr.expense.pay"},
	"tax":             {"/tax", "tax.view"},
}

// linkTo is the page of what a line is about, for somebody who may do what is granted; nil when they may not open it.
func linkTo(ref string, granted []string) *Link {
	parts := strings.SplitN(ref, ":", 3)
	place, known := places[parts[0]]
	if !known || len(parts) < 2 || !anyOf(place.needs, granted) {
		return nil
	}
	return &Link{Href: strings.Replace(place.page, "{id}", parts[1], 1), Route: "GET " + place.page}
}

func anyOf(needs string, granted []string) bool {
	for _, one := range strings.Fields(needs) {
		for _, has := range granted {
			if strings.EqualFold(strings.TrimSpace(has), one) {
				return true
			}
		}
	}
	return false
}

// PaymentsPath is where people see which payments are on the statement.
const PaymentsPath = Path + "/payments"

// viewers may open the pages of the forecast.
const viewers = shared.PermFinanceForecastView + " " + shared.PermFinanceForecastManage

// remarks are the words for what a run leaves out or cannot know, and where somebody can do something about it.
var remarks = map[string]struct{ text, page, needs string }{
	remarkOldBalance:   {"Rekening tanpa mutasi selama lebih dari seminggu: saldonya mungkin sudah lain. Impor mutasinya. / Accounts without a movement for more than a week: their balance may be another one by now. Import the statement.", "/finance/banking/accounts", "finance.gl.view"},
	remarkWaitingIn:    {"Uang masuk di mutasi bank yang belum dibukukan. Uang ini ada di saldo; bila membayar faktur yang masih terbuka, ia terhitung dua kali sampai dibukukan. / Money in on bank statements that nobody has booked. It is in the balance; if it pays an invoice that is still open, it counts twice until somebody books it.", "/finance/banking/accounts", "finance.gl.view"},
	remarkWaitingOut:   {"Uang keluar di mutasi bank yang belum dibukukan. Uang ini sudah hilang dari saldo; bila membayar tagihan yang masih terbuka, ia terhitung dua kali sampai dibukukan. / Money out on bank statements that nobody has booked. It has left the balance; if it pays an invoice that is still open, it counts twice until somebody books it.", "/finance/banking/accounts", "finance.gl.view"},
	noteTwice:          {"Mutasi bank yang sama dengan transaksi yang sudah dicatat: dihitung sekali. Cocokkan di halaman rekening. / Bank rows that are the same money as recorded entries: they count once. Match them on the page of the account.", "/finance/banking/accounts", "finance.gl.view"},
	remarkUnseen:       {"Pembayaran yang sudah dicatat dan belum tampak di rekening bank: sudah dikurangkan dari saldo awal. Bila mutasi bank sudah menunjukkannya, katakan di halamannya. / Payments that are recorded and that the program finds on no bank account yet: they are taken off the opening balance. If the statement does show one, say so on their page.", PaymentsPath, viewers},
	remarkAssumed:      {"Pembayaran yang dianggap sudah ada di mutasi bank, padahal baris dengan jumlah itu dibukukan ke akun lain atau ada di rekening lain: tidak dikurangkan. Bila itu uang lain, katakan di halamannya. / Payments that are taken to be on the statement, although the row of that amount was booked to another account or is on another bank account: they are not taken off. If that is other money, say so on their page.", PaymentsPath, viewers},
	remarkSaid:         {"Pembayaran yang menurut seseorang sudah ada di mutasi bank: tidak dikurangkan dari saldo awal. / Payments of which somebody said that they are on the statement: they are not taken off the opening balance.", PaymentsPath, viewers},
	remarkNoAccount:    {"Penerimaan dari pelanggan tanpa rekening bank, yang belum tampak di mutasi: tidak dihitung. / Receipts from customers that name no bank account and are on no statement yet: they do not count.", "/finance/ar/payments", "finance.ar.view"},
	remarkAccountOff:   {"Saldo di rekening yang dimatikan: tidak dihitung. / Money on bank accounts that are switched off: it does not count.", "/finance/banking/accounts", "finance.gl.view"},
	remarkArrived:      {"Faktur pelanggan yang jumlahnya sama dengan uang masuk yang belum dibukukan: dianggap sudah dibayar, jadi tidak dihitung lagi. / Customer invoices of the same amount as money in that nobody has booked: taken as paid, so they do not count again.", "/finance/ar/invoices", "finance.ar.view"},
	noteMaybePaid:      {"Tagihan, batch, gaji, klaim dan pajak yang jumlahnya sama dengan uang keluar yang belum dibukukan: mungkin sudah dibayar, dan tetap dihitung sebagai kemungkinan. / Supplier invoices, batches, payrolls, claims and taxes of the same amount as money out that nobody has booked: they may be paid, and still count as probable.", "/finance/banking/accounts", "finance.gl.view"},
	notePartlyPaid:     {"Batch, gaji dan klaim dengan sebagian transfer yang jumlahnya sama dengan uang keluar yang belum dibukukan: mungkin sebagian sudah dibayar, dan tetap dihitung seluruhnya. / Batches, payrolls and claims of which some transfers are of the same amount as money out that nobody has booked: they may be paid in part, and still count in full.", "/finance/banking/accounts", "finance.gl.view"},
	remarkTooLate:      {"Piutang yang terlambat lebih lama daripada batas di aturan: tidak dihitung. / Receivables that are later than the rules allow: they do not count.", "/finance/ar/aging", "finance.ar.view"},
	remarkOrderLate:    {"Pesanan penjualan tanpa faktur yang uangnya seharusnya sudah datang: tidak dihitung. / Sales orders without an invoice whose money should have come by now: they do not count.", "/sales/orders", "sales.order.view"},
	remarkCreditIn:     {"Dana pelanggan yang belum dipakai: dikurangkan dari yang masih harus mereka bayar. / Unused money of customers: taken off what they still have to pay.", "/finance/ar/credits", "finance.ar.view"},
	remarkCreditOut:    {"Dana kita di pemasok yang belum dipakai: dikurangkan dari yang masih harus dibayar. / Our unused money at suppliers: taken off what they still get.", "/finance/ap/credits", "finance.ap.view"},
	remarkPurchaseLate: {"Pesanan pembelian yang lama terlambat: tetap dihitung. Tutup yang tidak akan datang lagi. / Purchase orders that are long overdue: they still count. Close those that will not come any more.", "/procurement/pos", "procurement.view"},
	remarkPayrollOld:   {"Penggajian lebih dari sebulan lalu yang belum dicatat dibayar: tidak dihitung. / Payrolls of more than a month ago that nobody has recorded as paid: they do not count.", "/payroll", "payroll.view payroll.process"},
	remarkDraftOld:     {"Tagihan pemasok dalam draf yang jatuh tempo lebih dari sebulan lalu: tidak dihitung. Posting, atau hapus yang salah. / Supplier invoices in draft that were due more than a month ago: they do not count. Post them, or void those that are wrong.", "/finance/ap/invoices", "finance.ap.view"},
	remarkTaxOld:       {"Pajak dan iuran yang jatuh tempo lebih dari sebulan lalu dan masih terutang di buku besar: tidak dihitung. / Taxes and contributions that were due more than a month ago and that the ledger still owes: they do not count.", "/tax", "tax.view"},
	remarkTillOld:      {"Uang kartu dari kasir yang lebih dari sebulan belum dicatat masuk: tidak dihitung. / Card money of the till that nobody has recorded for more than a month: it does not count.", "/finance/banking/till", "finance.gl.view"},
}
