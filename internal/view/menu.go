package view

import (
	"cmp"
	"html/template"
	"net/http"
	"slices"
	"strings"
)

// MenuItem is a page in the menu.
type MenuItem struct {
	Path, Label string
	// Opens lists the permissions of which any one opens the page; none for a page that is open to everybody
	// who is signed in. Needs are those of its area, of which one is needed as well; not every release profile
	// insists on it. TestTheMenuKnowsWhatOpens compares both with the router.
	Opens, Needs string
	Also         []string // other addresses that belong to the page
	With         string   // a page that comes with it, where v0.10-core answers programs under the address of the page
	Blank        bool     // opens in a tab of its own
	Active       bool     // is being looked at
}

// MenuGroup is a part of the menu: a heading, a list of pages that folds away, or a single page with an icon.
type MenuGroup struct {
	Title string
	Label string
	Icon  template.HTML // what is inside the svg element
	Items []MenuItem
	MenuItem
	Open bool
}

// Viewer is a response writer that knows what the person who asked may do. Without one a page shows the whole
// menu.
type Viewer interface {
	http.ResponseWriter
	// May says whether the person may open a page that takes one of these permissions; see MenuItem.
	May(opens, needs string) bool
	// Hides says whether the company of the person does without what an address belongs to.
	Hides(path string) bool
}

func viewerOf(w http.ResponseWriter) Viewer { return writerAs[Viewer](w) }

// writerAs finds the writer that can do T among those wrapped in each other.
func writerAs[T any](w http.ResponseWriter) (found T) {
	for w != nil {
		if one, ok := w.(T); ok {
			return one
		}
		wrapped, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return found
		}
		w = wrapped.Unwrap()
	}
	return found
}

// menuFor leaves out what the release profile does not serve and what the viewer may not open, and marks where
// the viewer is.
func menuFor(current string, served func(string) bool, viewer Viewer) []MenuGroup {
	shown := func(item MenuItem) bool {
		return (served == nil || served("GET "+cmp.Or(item.With, item.Path))) && (viewer == nil || !viewer.Hides(item.Path) && viewer.May(item.Opens, item.Needs))
	}
	// The page is that of the longest address that the current one begins with.
	here, length := "", -1
	Menu(func(item MenuItem) {
		for _, path := range append([]string{item.Path}, item.Also...) {
			if (current == path || path != "/" && strings.HasPrefix(current, path+"/")) && len(path) > length {
				here, length = item.Path, len(path)
			}
		}
	})
	var groups []MenuGroup
	for _, group := range menu {
		switch {
		case group.Title != "":
		case group.Items != nil:
			group.Items = slices.DeleteFunc(slices.Clone(group.Items), func(item MenuItem) bool { return !shown(item) })
			if len(group.Items) == 0 {
				continue
			}
			for i := range group.Items {
				group.Items[i].Active = group.Items[i].Path == here
				group.Open = group.Open || group.Items[i].Active
			}
		case !shown(group.MenuItem):
			continue
		default:
			group.Active = group.Path == here
		}
		groups = append(groups, group)
	}
	var kept []MenuGroup // a heading with nothing below it goes, too
	for i, group := range groups {
		if group.Title != "" && (i+1 == len(groups) || groups[i+1].Title != "") {
			continue
		}
		kept = append(kept, group)
	}
	return kept
}

// Menu visits every page that a menu offers, the shortcuts included.
func Menu(visit func(MenuItem)) {
	for _, group := range menu {
		if group.Path != "" {
			visit(group.MenuItem)
		}
		for _, item := range group.Items {
			visit(item)
		}
	}
	for _, item := range shortcuts {
		visit(item)
	}
}

// shortcuts are the pages behind the button for something new.
var shortcuts = []MenuItem{
	{Path: "/sales/quotations/new", Label: "Penawaran baru / New quotation", Opens: "sales.quotation.create", Needs: salesViews},
	{Path: "/sales/orders/new", Label: "Pesanan penjualan baru / New sales order", Opens: "sales.order.create", Needs: salesViews},
	{Path: "/procurement/pos/new", Label: "Pesanan pembelian baru / New purchase order", Opens: "procurement.edit", Needs: "procurement.view"},
	{Path: "/sales/customers/new", Label: "Pelanggan baru / New customer", Opens: "sales.customer.create", Needs: salesViews},
}

const salesViews = "sales.customer.view sales.order.view sales.quotation.view"

var menu = []MenuGroup{
	{MenuItem: MenuItem{Path: "/", Label: "Beranda / Dashboard"}, Icon: `<rect x="3" y="3" width="7" height="7"/><rect x="14" y="3" width="7" height="7"/><rect x="14" y="14" width="7" height="7"/><rect x="3" y="14" width="7" height="7"/>`},
	{Label: "Kepegawaian / People", Icon: `<path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2"/><circle cx="9" cy="7" r="4"/><path d="M22 21v-2a4 4 0 0 0-3-3.87"/><path d="M16 3.13a4 4 0 0 1 0 7.75"/>`, Items: []MenuItem{
		{Path: "/hr/dashboard", Label: "Ringkasan / Overview", Opens: "hr.reports.view"},
		{Path: "/hr/employees", Label: "Karyawan / Employees", Opens: "hr.employee.admin hr.employee.view"},
		{Path: "/hr/leave", Label: "Cuti / Leave", Opens: "hr.leave.admin hr.leave.request"},
		{Path: "/hr/overtime", Label: "Lembur / Overtime", Opens: "hr.overtime.admin hr.overtime.request"},
		{Path: "/hr/expenses", Label: "Klaim biaya / Expense claims", Opens: "hr.expense.admin"},
		{Path: "/hr/expenses/payments", Label: "Bayar klaim biaya / Pay expense claims", Opens: "hr.expense.pay"},
		{Path: "/hr/profile-changes", Label: "Perubahan data / Profile changes", Opens: "hr.profile_change.admin"},
		{Path: "/hr/checklists", Label: "Daftar tugas / Checklists", Opens: "hr.checklist.admin hr.employee.view"},
		{Path: "/hr/performance", Label: "Penilaian kinerja / Performance", Opens: "hr.performance.admin hr.performance.view"},
		{Path: "/hr/shifts", Label: "Giliran kerja / Shifts", Opens: "hr.schedule.admin"},
		{Path: "/hr/holidays", Label: "Hari libur / Holidays", Opens: "hr.schedule.admin"},
		{Path: "/hr/attendance", Label: "Impor kehadiran / Attendance import", Opens: "hr.attendance.import hr.employee.admin hr.employee.view"},
		{Path: "/payroll", Label: "Penggajian / Payroll", Opens: "payroll.process payroll.view"},
	}},
	{Label: "Data master / Master data", Icon: `<ellipse cx="12" cy="5" rx="9" ry="3"/><path d="M21 12c0 1.66-4 3-9 3s-9-1.34-9-3"/><path d="M3 5v14c0 1.66 4 3 9 3s9-1.34 9-3V5"/>`, Items: []MenuItem{
		{Path: "/masterdata/companies", Label: "Perusahaan / Companies", Opens: "master.view"},
		{Path: "/settings/modules", Label: "Modul perusahaan / Modules of the company", Opens: "org.edit"},
		{Path: "/masterdata/branches", Label: "Cabang / Branches", Opens: "master.view"},
		{Path: "/masterdata/warehouses", Label: "Gudang / Warehouses", Opens: "master.view"},
		{Path: "/masterdata/products", Label: "Produk / Products", Opens: "master.view"},
		{Path: "/masterdata/suppliers", Label: "Pemasok / Suppliers", Opens: "master.view"},
		{Path: "/masterdata/categories", Label: "Kategori / Categories", Opens: "master.view"},
		{Path: "/masterdata/units", Label: "Satuan / Units", Opens: "master.view"},
		{Path: "/masterdata/taxes", Label: "Pajak / Taxes", Opens: "master.view"},
		{Path: "/getting-started", Label: "Sebelum pembukuan pertama / Before the first posting", Opens: "finance.gl.edit finance.period.close master.edit tax.config.manage users.edit"},
		{Path: "/masterdata/import", Label: "Impor dari berkas / Import from files", Opens: "master.import"},
	}},
	{Label: "Penjualan / Sales", Icon: `<circle cx="9" cy="21" r="1"/><circle cx="20" cy="21" r="1"/><path d="M1 1h4l2.68 13.39a2 2 0 0 0 2 1.61h9.72a2 2 0 0 0 2-1.61L23 6H6"/>`, Items: []MenuItem{
		{Path: "/crm", Label: "Peluang / Pipeline", Opens: "crm.manage crm.team.view crm.view"},
		{Path: "/sales/customers", Label: "Pelanggan / Customers", Opens: "sales.customer.view"},
		{Path: "/sales/quotations", Label: "Penawaran / Quotations", Opens: "sales.quotation.view"},
		{Path: "/sales/orders", Label: "Pesanan penjualan / Sales orders", Opens: "sales.order.view"},
		{Path: "/sales/price-lists", Label: "Daftar harga / Price lists", Opens: "sales.price.manage", Needs: salesViews},
		{Path: "/sales/shop-orders", Label: "Pesanan toko / Orders of shops", Opens: "sales.order.view"},
		{Path: "/delivery/orders", Label: "Surat jalan / Delivery orders", Opens: "delivery.order.view"},
		{Path: "/pos/terminal", Label: "Kasir / Till", Opens: "pos.manage pos.sell pos.view"},
		{Path: "/pos/history", Label: "Sesi dan tiket kasir / Till sessions and tickets", Opens: "pos.manage pos.view"},
	}},
	{Label: "Pengadaan / Purchasing", Icon: `<path d="M6 2 3 6v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2V6l-3-4z"/><line x1="3" y1="6" x2="21" y2="6"/><path d="M16 10a4 4 0 0 1-8 0"/>`, Items: []MenuItem{
		{Path: "/procurement/prs", Label: "Permintaan pembelian / Purchase requests", Opens: "procurement.view"},
		{Path: "/procurement/rfqs", Label: "Permintaan penawaran / Requests for quotation", Opens: "procurement.rfq.award procurement.rfq.manage procurement.rfq.view"},
		{Path: "/procurement/pos", Label: "Pesanan pembelian / Purchase orders", Opens: "procurement.view"},
		{Path: "/procurement/grns", Label: "Penerimaan barang / Goods receipts", Opens: "procurement.view procurement.receive"},
		{Path: "/procurement/contracts", Label: "Kontrak pemasok / Supplier contracts", Opens: "procurement.contract.manage procurement.contract.view", With: "/procurement/contracts/new"},
		{Path: "/procurement/differences", Label: "Selisih dari kontrak / Differences from contracts", Opens: "procurement.variance.approve procurement.variance.view"},
		{Path: "/procurement/scorecards", Label: "Nilai pemasok / Scores of suppliers", Opens: "procurement.supplier_rating.manage procurement.supplier_rating.view"},
		{Path: "/procurement/settings", Label: "Aturan pengadaan / Purchasing rules", Opens: "approvals.policy.admin"},
	}},
	{Label: "Persediaan / Stock", Icon: `<path d="M21 16V8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16z"/><polyline points="3.27 6.96 12 12.01 20.73 6.96"/><line x1="12" y1="22.08" x2="12" y2="12"/>`, Items: []MenuItem{
		{Path: "/inventory/dashboard", Label: "Ringkasan / Overview", Opens: "inventory.view"},
		{Path: "/inventory/stock-card", Label: "Kartu stok / Stock card", Opens: "inventory.view"},
		{Path: "/inventory/adjustments", Label: "Penyesuaian stok / Stock adjustments", Opens: "inventory.edit", Needs: "inventory.view"},
		{Path: "/inventory/transfers", Label: "Transfer stok / Stock transfers", Opens: "inventory.edit", Needs: "inventory.view"},
		{Path: "/distribution/transfers", Label: "Order transfer / Transfer orders", Opens: "distribution.transfers.approve distribution.transfers.close distribution.transfers.create distribution.transfers.dispatch distribution.transfers.receive distribution.transfers.view"},
		{Path: "/inventory/stock-takes", Label: "Stok opname / Stock takes", Opens: "inventory.edit", Needs: "inventory.view"},
		{Path: "/inventory/valuation", Label: "Nilai stok / Stock value", Opens: "inventory.edit", Needs: "inventory.view"},
		{Path: "/wms/operations", Label: "Operasi gudang / Warehouse operations", Opens: "wms.manage wms.view"},
	}},
	{Label: "Pengiriman / Logistics", Icon: `<rect x="1" y="3" width="15" height="13"/><polygon points="16 8 20 8 23 11 23 16 16 16 16 8"/><circle cx="5.5" cy="18.5" r="2.5"/><circle cx="18.5" cy="18.5" r="2.5"/>`, Items: []MenuItem{
		{Path: "/distribution/loads", Label: "Muatan / Loads", Opens: "distribution.loads.create distribution.loads.dispatch distribution.loads.view distribution.routes.create distribution.routes.optimize distribution.routes.view"},
		{Path: "/logistics/trips", Label: "Perjalanan / Trips", Opens: "logistics.dispatch.manage logistics.freight.manage logistics.plan.manage logistics.plan.view"},
		{Path: "/logistics/shipments", Label: "Kiriman / Shipments", Opens: "logistics.dispatch.manage logistics.freight.manage logistics.plan.manage logistics.plan.view"},
		{Path: "/logistics/fleet", Label: "Kendaraan / Vehicles", Opens: "logistics.fleet.manage logistics.fleet.view", Also: []string{"/logistics/vehicles", "/logistics/fleets"}},
		{Path: "/logistics/drivers", Label: "Pengemudi / Drivers", Opens: "logistics.fleet.manage logistics.fleet.view"},
		{Path: "/logistics/carriers", Label: "Ekspedisi / Carriers", Opens: "logistics.carrier.manage logistics.carrier.view"},
		{Path: "/distribution/planning/rules", Label: "Aturan muatan / Rules for loads", Opens: "distribution.planning.manage distribution.planning.view"},
		{Path: "/logistics/rate-cards", Label: "Tarif pengiriman / Rate cards", Opens: "logistics.freight.manage logistics.freight.view"},
		{Path: "/logistics/freight", Label: "Biaya pengiriman / Freight charges", Opens: "logistics.freight.manage logistics.freight.view"},
	}},
	{Label: "Produksi / Manufacturing", Icon: `<path d="M2 20a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2V8l-7 5V8l-7 5V4a2 2 0 0 0-2-2H4a2 2 0 0 0-2 2Z"/>`, Items: []MenuItem{
		{Path: "/mrp/dispatch", Label: "Perintah produksi / Production orders", Opens: "mrp.manage mrp.operator mrp.planner mrp.view", Also: []string{"/mrp/work-orders"}},
		{Path: "/mrp/boms", Label: "Resep dan langkah kerja / Recipes and steps", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/scheduling", Label: "Jadwal / Schedule", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/exceptions", Label: "Perencanaan / Planning", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/quality", Label: "Mutu produksi / Production quality", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/wip-locations/manage", Label: "Tempat kerja / Workplaces", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/genealogy", Label: "Telusuri lot / Trace lots", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/analytics", Label: "Hasil produksi / Production results", Opens: "mrp.manage mrp.operator mrp.planner mrp.view"},
		{Path: "/mrp/decisions", Label: "Keputusan / Decisions", Opens: "mrp.manage mrp.operator mrp.planner mrp.policy.manage mrp.quality.approve mrp.view"},
		{Path: "/mrp/decision-policies", Label: "Kebijakan keputusan / Decision policies", Opens: "mrp.policy.manage"},
		{Path: "/mrp/decisions/audit", Label: "Tanda tangan elektronik / Electronic signatures", Opens: "mrp.manage mrp.view", Also: []string{"/mrp/decisions/form", "/mrp/gates"}},
	}},
	{Label: "Mutu / Quality", Icon: `<path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/><polyline points="9 12 11 14 15 10"/>`, Items: []MenuItem{
		{Path: "/qms/inspections", Label: "Pemeriksaan / Inspections", Opens: "qms.admin qms.inspection.view"},
		{Path: "/qms/plans", Label: "Rencana pemeriksaan / Inspection plans", Opens: "qms.admin qms.inspection.view qms.specification.manage qms.specification.view"},
		{Path: "/qms/complaints", Label: "Keluhan pelanggan / Customer complaints", Opens: "qms.admin qms.complaint.view"},
		{Path: "/qms/ncrs", Label: "Ketidaksesuaian / Nonconformities", Opens: "qms.ncr.view"},
		{Path: "/qms/capas", Label: "Tindakan perbaikan / Corrective actions", Opens: "qms.capa.view"},
		{Path: "/qms/audits", Label: "Audit / Audits", Opens: "qms.audit.view"},
		{Path: "/qms/objectives", Label: "Sasaran mutu / Quality objectives", Opens: "qms.audit.view"},
		{Path: "/qms/supplier-quality", Label: "Mutu pemasok / Supplier quality", Opens: "qms.supplier_quality.view"},
		{Path: "/qms/measurements", Label: "Pengukuran / Measurements", Opens: "qms.admin qms.inspection.view"},
		{Path: "/qms/holds", Label: "Penahanan / Holds", Opens: "qms.hold.view"},
		{Path: "/qms/dashboard", Label: "Ringkasan / Overview", Opens: "qms.admin qms.audit.view qms.capa.view qms.complaint.view qms.hold.view qms.inspection.view qms.ncr.view qms.specification.manage qms.specification.view qms.supplier_quality.view"},
	}},
	{Label: "Perawatan / Maintenance", Icon: `<path d="M14.7 6.3a1 1 0 0 0 0 1.4l1.6 1.6a1 1 0 0 0 1.4 0l3.77-3.77a6 6 0 0 1-7.94 7.94l-6.91 6.91a2.12 2.12 0 0 1-3-3l6.91-6.91a6 6 0 0 1 7.94-7.94l-3.76 3.76z"/>`, Items: []MenuItem{
		{Path: "/cmms/assets", Label: "Aset / Assets", Opens: "cmms.asset.view"},
		{Path: "/cmms/work-orders", Label: "Perintah kerja / Work orders", Opens: "cmms.work_order.view"},
		{Path: "/cmms/pm-schedules", Label: "Jadwal perawatan / Maintenance schedules", Opens: "cmms.plan.view"},
		{Path: "/cmms/spare-parts", Label: "Suku cadang / Spare parts", Opens: "cmms.asset.view"},
		{Path: "/cmms/locations", Label: "Lokasi / Locations", Opens: "cmms.asset.view"},
		{Path: "/cmms/sensors", Label: "Sensor / Sensors", Opens: "cmms.asset.view"},
		{Path: "/cmms/dashboard", Label: "Ringkasan / Overview", Opens: "cmms.asset.view cmms.plan.view cmms.work_order.view"},
	}},
	{Label: "Proyek / Projects", Icon: `<line x1="8" y1="6" x2="21" y2="6"/><line x1="8" y1="12" x2="21" y2="12"/><line x1="8" y1="18" x2="21" y2="18"/><line x1="3" y1="6" x2="3.01" y2="6"/><line x1="3" y1="12" x2="3.01" y2="12"/><line x1="3" y1="18" x2="3.01" y2="18"/>`, Items: []MenuItem{
		{Path: "/projects/workspace", Label: "Proyek / Projects", Opens: "projects.manage projects.view"},
		{Path: "/projects/hours", Label: "Jam kerja saya / My hours", Opens: "projects.time"},
		{Path: "/projects/gantt", Label: "Bagan Gantt / Gantt chart", Opens: "projects.manage projects.view"},
	}},
	{Label: "Dokumen / Documents", Icon: `<path d="M4 19.5A2.5 2.5 0 0 1 6.5 17H20"/><path d="M6.5 2H20v20H6.5A2.5 2.5 0 0 1 4 19.5v-15A2.5 2.5 0 0 1 6.5 2z"/>`, Items: []MenuItem{
		{Path: "/documents/library", Label: "Perpustakaan / Library", Opens: "documents.view"},
		{Path: "/documents/search", Label: "Cari dokumen / Search documents", Opens: "documents.view"},
		{Path: "/documents/categories", Label: "Kategori / Categories", Opens: "documents.admin", Needs: "documents.view"},
		{Path: "/documents/control/retention", Label: "Retensi dan pemusnahan / Retention and disposal", Opens: "documents.admin", Needs: "documents.view"},
		{Path: "/documents/classifications", Label: "Klasifikasi / Classifications", Opens: "documents.admin", Needs: "documents.view"},
	}},
	{Title: "Portal / Portal"},
	{MenuItem: MenuItem{Path: "/portal/admin", Label: "Kelola portal / Manage the portal", Opens: "portal.manage"}},
	{MenuItem: MenuItem{Path: "/portal/app", Label: "Buka portal / Open the portal", Blank: true}, Icon: `<circle cx="12" cy="12" r="10"/><line x1="2" y1="12" x2="22" y2="12"/><path d="M12 2a15.3 15.3 0 0 1 4 10 15.3 15.3 0 0 1-4 10 15.3 15.3 0 0 1-4-10 15.3 15.3 0 0 1 4-10z"/>`},
	{Title: "Keuangan / Finance"},
	{MenuItem: MenuItem{Path: "/tax", Label: "Pajak / Tax", Opens: "tax.view"}, Icon: `<path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/><line x1="9" y1="15" x2="15" y2="15"/>`},
	{Label: "Pembukuan / Bookkeeping", Icon: `<line x1="12" y1="1" x2="12" y2="23"/><path d="M17 5H9.5a3.5 3.5 0 0 0 0 7h5a3.5 3.5 0 0 1 0 7H6"/>`, Items: []MenuItem{
		{Path: "/accounting/gl", Label: "Buku besar / General ledger", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/journals", Label: "Jurnal / Journals", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/coa", Label: "Bagan akun / Chart of accounts", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/trial-balance", Label: "Neraca saldo / Trial balance", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/pnl", Label: "Laba rugi / Profit and loss", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/balance-sheet", Label: "Neraca / Balance sheet", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/fixed-assets", Label: "Aset tetap / Fixed assets", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/fixed-assets/categories", Label: "Kategori aset tetap / Asset categories", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/dimensions", Label: "Dimensi laporan / Report dimensions", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
	}},
	{Label: "Kas dan periode / Cash and periods", Icon: `<line x1="12" y1="1" x2="12" y2="23"/><path d="M17 5H9.5a3.5 3.5 0 0 0 0 7h5a3.5 3.5 0 0 1 0 7H6"/>`, Items: []MenuItem{
		{Path: "/accounting/periods", Label: "Periode dan tutup buku / Periods and closing", Opens: "finance.period.close"},
		{Path: "/finance/forecasting", Label: "Prakiraan kas / Cash forecast", Opens: "finance.forecast.manage finance.forecast.view"},
		{Path: "/finance/banking/accounts", Label: "Rekening bank / Bank accounts", Opens: "finance.gl.edit finance.gl.view"},
		{Path: "/finance/bankfeeds", Label: "Mutasi dari bank / Transactions from the bank", Opens: "finance.bank_feed.manage"},
		{Path: "/finance/banking/till", Label: "Uang kartu dari kasir / Card money of the till", Opens: "finance.gl.edit finance.gl.view"},
		{Path: "/accounting/banks/statements", Label: "Mutasi bank / Bank statements", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/cash-flow", Label: "Arus kas / Cash flow", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/opening", Label: "Saldo awal / Opening balances", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/account-mappings", Label: "Pemetaan akun / Account mappings", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
		{Path: "/accounting/exchange-rates", Label: "Kurs / Exchange rates", Opens: "finance.fx.override finance.fx.view finance.gl.view"},
		{Path: "/accounting/revaluations", Label: "Revaluasi valas / Currency revaluation", Opens: "finance.fx.revalue finance.fx.view finance.gl.view"},
		{Path: "/accounting/budget", Label: "Anggaran dan realisasi / Budget and actual", Opens: "finance.gl.edit finance.gl.view", Needs: "finance.gl.view"},
	}},
	{Label: "Utang / Payables", Icon: `<rect x="1" y="4" width="22" height="16" rx="2" ry="2"/><line x1="1" y1="10" x2="23" y2="10"/><polyline points="15 15 18 15 18 12"/>`, Items: []MenuItem{
		{Path: "/finance/ap/invoices", Label: "Tagihan pemasok / Supplier invoices", Opens: "finance.ap.view"},
		{Path: "/finance/ap/payments", Label: "Pembayaran ke pemasok / Payments to suppliers", Opens: "finance.ap.view"},
		{Path: "/finance/ap/advances", Label: "Uang muka kepada pemasok / Advances to suppliers", Opens: "finance.ap.view"},
		{Path: "/finance/ap/debit-notes", Label: "Nota debit / Debit notes", Opens: "finance.ap.view"},
		{Path: "/finance/treasury/operations", Label: "Pembayaran bank / Bank payments", Opens: "finance.payment.view"},
		{Path: "/finance/treasury/batches", Label: "Batch pembayaran / Payment batches", Opens: "finance.payment.view"},
		{Path: "/finance/treasury/accounts", Label: "Rekening pemasok / Bank accounts of suppliers", Opens: "finance.payment.view"},
		{Path: "/finance/treasury/rules", Label: "Aturan pembayaran / Payment rules", Opens: "finance.automation.manage"},
		{Path: "/finance/ap/aging", Label: "Umur utang / Payables ageing", Opens: "finance.ap.view"},
		{Path: "/finance/ap/received", Label: "Diterima belum ditagih / Received not invoiced", Opens: "finance.ap.view"},
		{Path: "/finance/ap/exceptions", Label: "Selisih tagihan / Invoice differences", Opens: "procurement.p2p_exception.view", Needs: "finance.ap.view"},
	}},
	{Label: "Piutang / Receivables", Icon: `<rect x="1" y="4" width="22" height="16" rx="2" ry="2"/><line x1="1" y1="10" x2="23" y2="10"/><polyline points="6 15 9 15 9 12"/>`, Items: []MenuItem{
		{Path: "/finance/ar/invoices", Label: "Faktur pelanggan / Customer invoices", Opens: "finance.ar.view"},
		{Path: "/finance/ar/payments", Label: "Pembayaran pelanggan / Customer payments", Opens: "finance.ar.view"},
		{Path: "/finance/ar/advances", Label: "Uang muka pelanggan / Advances of customers", Opens: "finance.ar.view"},
		{Path: "/finance/ar/online-payments", Label: "Pembayaran online / Online payments", Opens: "finance.ar.view"},
		{Path: "/finance/ar/aging", Label: "Umur piutang / Receivables ageing", Opens: "finance.ar.view"},
		{Path: "/finance/ar/customer-statement", Label: "Laporan pelanggan / Customer statement", Opens: "finance.ar.view"},
	}},
	{Label: "Konsolidasi / Consolidation", Icon: `<polygon points="12 2 2 7 12 12 22 7 12 2"/><polyline points="2 17 12 22 22 17"/><polyline points="2 12 12 17 22 12"/>`, Items: []MenuItem{
		{Path: "/consol", Label: "Ringkasan / Overview", Opens: "finance.view_consolidation"},
		{Path: "/finance/consol/pl", Label: "Laba rugi konsolidasi / Consolidated profit and loss", Opens: "finance.view_consolidation"},
		{Path: "/finance/consol/tb", Label: "Neraca saldo konsolidasi / Consolidated trial balance", Opens: "finance.view_consolidation"},
		{Path: "/finance/consol/bs", Label: "Neraca konsolidasi / Consolidated balance sheet", Opens: "finance.view_consolidation"},
		{Path: "/finance/consol/groups", Label: "Grup dan akunnya / Groups and their accounts", Opens: "finance.manage_consolidation"},
		{Path: "/finance/consol/rates", Label: "Kurs bulanan / Monthly rates", Opens: "finance.manage_consolidation"},
		{Path: "/eliminations/rules", Label: "Eliminasi / Eliminations", Opens: "finance.manage_consolidation"},
		{Path: "/variance/snapshots", Label: "Selisih / Variance", Opens: "finance.period.close"},
	}},
	{Label: "Analisis / Insights", Icon: `<line x1="18" y1="20" x2="18" y2="10"/><line x1="12" y1="20" x2="12" y2="4"/><line x1="6" y1="20" x2="6" y2="14"/>`, Items: []MenuItem{
		{Path: "/reports", Label: "Laporan / Reports", Opens: "report.run"},
		{Path: "/analytics", Label: "Indikator / Key figures", Opens: "finance.gl.view finance.view_analytics"},
		{Path: "/insights", Label: "Tren / Trends", Opens: "finance.view_insights"},
		{Path: "/board-packs", Label: "Laporan direksi / Board packs", Opens: "finance.boardpack"},
	}},
	{Label: "Administrasi / Administration", Icon: `<circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 0 1 0 2.83 2 2 0 0 1-2.83 0l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 0 1-2 2 2 2 0 0 1-2-2v-.09A1.65 1.65 0 0 0 9 19.4a1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 0 1-2.83 0 2 2 0 0 1 0-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 0 1-2-2 2 2 0 0 1 2-2h.09A1.65 1.65 0 0 0 4.6 9a1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 0 1 0-2.83 2 2 0 0 1 2.83 0l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 0 1 2-2 2 2 0 0 1 2 2v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 0 1 2.83 0 2 2 0 0 1 0 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 0 1 2 2 2 2 0 0 1-2 2h-.09a1.65 1.65 0 0 0-1.51 1z"/>`, Items: []MenuItem{
		{Path: "/approvals", Label: "Persetujuan saya / My approvals", Opens: "approvals.inbox"},
		{Path: "/audit", Label: "Jejak audit / Audit trail", Opens: "finance.view_audit"},
		{Path: "/users", Label: "Pengguna / Users", Opens: "users.view", Also: []string{"/access/users"}},
		{Path: "/access/reviews", Label: "Tinjauan akses / Access reviews", Opens: "permissions.review"},
		{Path: "/access/duties", Label: "Pemisahan tugas / Separation of duties", Opens: "permissions.review permissions.assign"},
		{Path: "/roles", Label: "Peran / Roles", Opens: "roles.view", Also: []string{"/access/roles", "/access/compare", "/access/templates"}},
		{Path: "/permissions", Label: "Izin / Permissions", Opens: "permissions.view"},
		{Path: "/jobs", Label: "Pekerjaan latar / Background jobs", Opens: "system.operations.view"},
		{Path: "/metrics", Label: "Metrik / Metrics", Opens: "system.operations.view"},
		{Path: "/settings/api", Label: "API dan webhook / API and webhooks", Opens: "api.manage"},
		{Path: "/settings/integrations", Label: "Integrasi / Integrations", Opens: "org.edit org.view"},
		{Path: "/report/ping", Label: "Layanan PDF / PDF service", Opens: "report.view"},
	}},
}
