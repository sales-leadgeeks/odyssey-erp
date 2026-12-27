package notifications

import "slices"

// Kind is a kind of notice, with the name by which people choose how they get it.
type Kind struct {
	Type  string
	Name  string // "Indonesian / English"
	Route string // of the pages that it is about; a release that does not serve them has no such notice
	// Always is for what people have to learn even if somebody else has got into their account and would rather hide it.
	// The dispatcher sees to it, whatever is stored about them.
	Always bool
	// Private is for what is not to stand on a locked phone: cash, personnel, security and access. A company that wants it on
	// phones nevertheless says so for the kind.
	Private bool
}

// Group is the kinds of a part of the program.
type Group struct {
	Name  string // "Indonesian / English"
	Kinds []Kind
}

// Kinds are all kinds that the program sends. The page on which people choose shows them, and a test makes sure that none
// is missing.
var Kinds = []Group{
	{"Akun Anda / Your account", []Kind{
		{Type: TypePasswordReset, Name: "Password Anda diubah / Your password was changed", Route: "GET /settings", Always: true, Private: true},
	}},
	{"Persetujuan / Approvals", []Kind{
		{Type: TypeApprovalAssigned, Name: "Permintaan menunggu persetujuan Anda / A request waits for your approval", Route: "GET /approvals"},
		{Type: TypeApprovalEscalated, Name: "Persetujuan Anda terlambat / Your approval is late", Route: "GET /approvals"},
		{Type: TypeApprovalApproved, Name: "Permintaan Anda disetujui / Your request was approved", Route: "GET /approvals"},
		{Type: TypeApprovalRejected, Name: "Permintaan Anda ditolak / Your request was refused", Route: "GET /approvals"},
		{Type: TypeApprovalRequested, Name: "Pesanan pembelian menunggu persetujuan / A purchase order waits for approval", Route: "GET /procurement/pos/{id}"},
	}},
	{"Pemeliharaan / Maintenance", []Kind{
		{Type: TypeWorkOrderAssigned, Name: "Perintah kerja untuk Anda, atau yang belum ditugaskan / A work order for you, or for nobody yet", Route: "GET /cmms/work-orders/{id}"},
		{Type: TypeSensorAlert, Name: "Peringatan sensor / Alerts of sensors", Route: "GET /cmms/sensors/{id}"},
		{Type: TypeWorkOrdersDue, Name: "Setiap pagi: perintah kerja jatuh tempo / Every morning: work orders due", Route: "GET /cmms/work-orders"},
		{Type: TypeMaintenanceDue, Name: "Setiap pagi: perawatan berkala jatuh tempo / Every morning: regular maintenance due", Route: "GET /cmms/pm-schedules"},
		{Type: TypeSparePartsLow, Name: "Setiap pagi: suku cadang hampir habis / Every morning: spare parts that run low", Route: "GET /cmms/spare-parts"},
		{Type: TypeWarrantyEnds, Name: "Setiap pagi: garansi aset berakhir / Every morning: warranties that end", Route: "GET /cmms/assets"},
	}},
	{"Mutu / Quality", []Kind{
		{Type: TypeNonconformity, Name: "Ketidaksesuaian untuk Anda, atau menunggu keputusan / A nonconformity for you, or for a decision", Route: "GET /qms/ncrs/{id}"},
		{Type: TypeCorrectiveAction, Name: "Tindakan perbaikan untuk Anda, atau menunggu verifikasi / A corrective action for you, or to verify", Route: "GET /qms/capas/{id}"},
		{Type: TypeInspectionAssigned, Name: "Pemeriksaan untuk Anda, atau yang belum ditugaskan / An inspection for you, or for nobody yet", Route: "GET /qms/inspections/{id}"},
		{Type: TypeComplaint, Name: "Keluhan pelanggan untuk Anda, atau yang belum ditugaskan / A complaint of a customer for you, or for nobody yet", Route: "GET /qms/complaints/{id}"},
		{Type: TypeQualityHold, Name: "Barang atau perintah produksi ditahan / Goods or a production order on hold", Route: "GET /qms/holds"},
		{Type: TypeNonconformitiesDue, Name: "Setiap pagi: ketidaksesuaian jatuh tempo / Every morning: nonconformities due", Route: "GET /qms/ncrs"},
		{Type: TypeCorrectiveActionsDue, Name: "Setiap pagi: tindakan perbaikan jatuh tempo / Every morning: corrective actions due", Route: "GET /qms/capas"},
		{Type: TypeInspectionsDue, Name: "Setiap pagi: pemeriksaan jatuh tempo / Every morning: inspections due", Route: "GET /qms/inspections"},
	}},
	{"Dokumen / Documents", []Kind{
		{Type: TypeDocumentReview, Name: "Dokumen menunggu tinjauan Anda / A document waits for your review", Route: "GET /documents/control/{id}/versions/{versionID}/review"},
		{Type: TypeDocumentDecided, Name: "Dokumen Anda disetujui atau perlu diubah / Your document was approved or needs changes", Route: "GET /documents/control/{id}/versions/{versionID}/review"},
		{Type: TypeDocumentDisposal, Name: "Pemusnahan dokumen menunggu orang kedua / The disposal of a document waits for a second person", Route: "GET /documents/control/retention"},
		{Type: TypeDocumentReviewsDue, Name: "Setiap pagi: tinjauan yang menunggu / Every morning: reviews that wait", Route: "GET /documents/library"},
	}},
	{"Produksi / Production", []Kind{
		{Type: TypeProductionDecision, Name: "Keputusan produksi menunggu Anda / A decision about production waits for you", Route: "GET /mrp/decisions/{id}"},
		{Type: TypeSupplierWork, Name: "Pekerjaan pemasok diterima atau ditolak / Work of a supplier was accepted or refused", Route: "GET /mrp/work-orders/{id}/dispatch"},
		{Type: TypePlanningNews, Name: "Perencanaan terjadwal menemukan sesuatu yang baru / Planning by the timetable has found something new", Route: "GET /mrp/exceptions"},
		{Type: TypeProductionLate, Name: "Setiap pagi: perintah produksi terlambat / Every morning: production orders that are late", Route: "GET /mrp/dispatch"},
		{Type: TypeSupplierWorkLate, Name: "Setiap pagi: pekerjaan pemasok yang belum kembali / Every morning: work of suppliers that is not back", Route: "GET /mrp/dispatch"},
	}},
	{"Pembelian / Purchasing", []Kind{
		{Type: TypeContractEnds, Name: "Kontrak pemasok segera berakhir / Contracts with suppliers that end soon", Route: "GET /procurement/contracts"},
	}},
	{"Penjualan / Sales", []Kind{
		{Type: TypeShopOrders, Name: "Pesanan toko perlu ditindaklanjuti / Orders of web shops that need somebody", Route: "GET /sales/shop-orders"},
	}},
	{"Persediaan / Stock", []Kind{
		{Type: TypeLotsExpire, Name: "Lot segera kedaluwarsa / Lots that expire soon", Route: "GET /inventory/lots"},
		{Type: TypeStockDiffers, Name: "Stok tidak sama dengan mutasinya / Stock that does not agree with its movements", Route: "GET /inventory/check"},
	}},
	{"CRM", []Kind{
		{Type: TypeCRMActivityReminder, Name: "Pengingat aktivitas / Reminders of activities", Route: "GET /crm"},
		{Type: TypeCRMActivityEscalated, Name: "Aktivitas terlambat / Activities that are late", Route: "GET /crm"},
		{Type: TypeCRMOwnerReassigned, Name: "Data CRM menjadi milik Anda / A record that is yours now", Route: "GET /crm"},
	}},
	{"Karyawan / Employees", []Kind{
		{Type: TypeChecklistTaskAssigned, Name: "Tugas daftar periksa untuk Anda / Tasks of a checklist for you", Route: "GET /hr/checklists/{id}", Private: true},
		{Type: TypeChecklistTaskOverdue, Name: "Tugas daftar periksa terlambat / Tasks of a checklist that are late", Route: "GET /hr/checklists/{id}", Private: true},
	}},
	{"Keuangan / Finance", []Kind{
		{Type: TypeInvoiceIssued, Name: "Faktur penjualan diterbitkan / A sales invoice was issued", Route: "GET /finance/ar/invoices/{id}"},
		{Type: TypeLedgerIntegrity, Name: "Jurnal perlu diperiksa / Journal entries that need attention", Route: "GET /accounting/periods"},
		{Type: TypeReportDelivered, Name: "Laporan Anda siap / Your report is ready", Route: "GET /board-packs/{id}"},
		{Type: TypeReportStopped, Name: "Laporan terjadwal tidak terkirim lagi / A scheduled report that is not sent any more", Route: "GET /reports/schedules/{id}"},
		{Type: TypeCashForecastLow, Name: "Kas diperkirakan di bawah batas / Cash that is expected to fall below its limit", Route: "GET /finance/forecasting", Private: true},
		{Type: TypeJournalsDue, Name: "Setiap pagi: jurnal berulang yang menunggu / Every morning: repeating journals that wait", Route: "GET /accounting/journals/repeating"},
		{Type: TypeBankFeedFailed, Name: "Setiap pagi: mutasi bank gagal diambil / Every morning: transactions that could not be fetched", Route: "GET /finance/bankfeeds", Private: true},
		{Type: TypeFinancePaymentRecovery, Name: "Pembayaran lewat penyedia perlu ditinjau / Payments through a provider that need a look", Route: "GET /finance/treasury/operations", Private: true},
		{Type: TypePaymentReconciliationUnmatched, Name: "Pembayaran online perlu ditindaklanjuti / Online payments that need attention", Route: "GET /finance/ar/online-payments", Private: true},
	}},
	{"Integrasi / Integrations", []Kind{
		{Type: TypeSignInException, Name: "Password darurat dipakai, atau tidak ada jalan masuk darurat / An emergency password was used, or there is no way in for emergencies", Route: "GET /settings/integrations/{id}", Always: true, Private: true},
		{Type: TypeConnectorDeadLetter, Name: "Perintah ke penyedia berhenti / Commands to a provider that have stopped", Route: "GET /settings/integrations/{id}"},
		{Type: TypeConnectionFails, Name: "Integrasi tidak bekerja / Integrations that do not work", Route: "GET /settings/integrations/{id}"},
		{Type: TypeEventsParked, Name: "Berita antar modul berhenti / News between modules that has stopped", Route: "GET /settings/integrations/{id}"},
	}},
}

// ToPhones says whether a kind can go to phones at all: those that say that messages do not get through would not either.
func ToPhones(kind string) bool { return !aboutMessages[kind] }

// Private says whether a kind goes to phones only if a company has said so for it.
func Private(kind string) bool {
	return slices.ContainsFunc(Kinds, func(g Group) bool {
		return slices.ContainsFunc(g.Kinds, func(k Kind) bool { return k.Type == kind && k.Private })
	})
}

// always are the kinds that nobody can switch off.
var always = func() map[string]bool {
	kinds := map[string]bool{}
	for _, group := range Kinds {
		for _, kind := range group.Kinds {
			if kind.Always {
				kinds[kind.Type] = true
			}
		}
	}
	return kinds
}()
