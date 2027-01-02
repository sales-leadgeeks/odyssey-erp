package access

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Template is a suggestion for a role. Nobody holds anything by it: a role made from it is an ordinary role, which
// does not follow the template afterwards.
type Template struct {
	Key, Name string
	Without   string // what is left out on purpose
	Rights    []string
}

func rights(names ...string) (list []string) {
	for _, group := range names {
		list = append(list, strings.Fields(group)...)
	}
	return list
}

// Templates are written out right by right: a new right joins one only when somebody has thought about it.
var Templates = []Template{
	{"company-administrator", "Administrator perusahaan / Company administrator", "Uang, gaji, dan catatan usaha / Money, payroll and business records",
		rights("org.view org.edit users.view users.edit roles.view roles.edit permissions.view permissions.assign permissions.review master.view approvals.policy.admin approvals.delegate finance.view_audit")},
	{"auditor", "Auditor (hanya membaca) / Auditor, read only", "Mengubah apa pun, gaji, dan data pribadi / Any change, payroll and personal data",
		rights("org.view users.view roles.view permissions.view master.view report.view finance.gl.view finance.ar.view finance.ar.credit_note.view finance.ap.view finance.ap.debit_note.view finance.payment.view finance.forecast.view finance.fx.view finance.view_analytics finance.view_audit finance.view_consolidation finance.view_insights tax.view",
			"procurement.view procurement.contract.view procurement.rfq.view procurement.supplier_rating.view procurement.return.view procurement.p2p_exception.view procurement.variance.view sales.customer.view sales.quotation.view sales.order.view delivery.order.view delivery.return.view inventory.view documents.view qms.audit.view")},
	{"finance-controller", "Pengendali keuangan / Finance controller", "Pembayaran, dan melewati kunci periode / Payments, and overriding the lock of a period",
		rights("master.view report.view finance.gl.view finance.gl.edit finance.period.close finance.fx.view finance.fx.override finance.fx.revalue finance.ar.view finance.ar.credit_note.view finance.ar.credit_note.post finance.ar.credit_note.void finance.ap.view finance.ap.debit_note.view finance.payment.view finance.forecast.view finance.automation.manage finance.boardpack finance.view_analytics finance.export_analytics finance.view_audit finance.view_consolidation finance.export_consolidation finance.manage_consolidation finance.post_elimination finance.view_insights finance.export_insights",
			"tax.view tax.config.manage tax.period.lock tax.report.export procurement.view procurement.p2p_exception.view approvals.inbox")},
	{"payables", "Staf hutang / Accounts payable clerk", "Menyetujui dan melaksanakan pembayaran, kunci periode / Releasing payments, locking periods",
		rights("master.view finance.ap.view finance.ap.create finance.ap.edit finance.ap.post finance.ap.void finance.ap.debit_note.view finance.ap.debit_note.create finance.ap.debit_note.post finance.ap.debit_note.void finance.payment.view finance.payment.propose procurement.view procurement.return.view procurement.p2p_exception.view procurement.p2p_exception.resolve tax.view approvals.inbox")},
	{"receivables", "Staf piutang / Accounts receivable clerk", "Menjual, membukukan nota kredit, dan kunci periode / Selling, posting credit notes, and locking periods",
		rights("master.view finance.ar.view finance.ar.edit finance.ar.credit_note.view finance.ar.credit_note.create sales.customer.view sales.order.view delivery.order.view delivery.return.view tax.view approvals.inbox")},
	{"treasurer", "Bendahara / Treasurer", "Mengusulkan dan menyetujui pembayaran, mencocokkan rekening bank / Proposing and approving payments, reconciling the bank",
		rights("finance.payment.view finance.payment.export finance.payment.execute finance.forecast.view finance.forecast.manage finance.fx.view finance.gl.view")},
	{"payment-approver", "Penyetuju pembayaran / Payment approver", "Mengusulkan dan melaksanakan pembayaran / Proposing and executing payments",
		rights("finance.payment.view finance.payment.approve finance.ap.view procurement.view finance.forecast.view approvals.inbox")},
	{"tax-officer", "Staf pajak / Tax officer", "Buku besar dan pembayaran / Ledger and payments",
		rights("tax.view tax.document.correct tax.report.export finance.ar.view finance.ap.view finance.gl.view")},
	{"buyer", "Pembeli / Buyer", "Mencatat penerimaan, memilih pemenang, menyetujui kontrak dan selisih / Receipts, awards, approval of contracts and differences",
		rights("master.view inventory.view procurement.view procurement.edit procurement.contract.view procurement.contract.create procurement.contract.submit procurement.rfq.view procurement.rfq.manage procurement.supplier_rating.view procurement.supplier_rating.create procurement.return.view procurement.return.create procurement.variance.view approvals.inbox")},
	{"purchasing-approver", "Penyetuju pembelian / Purchasing approver", "Menulis pesanan, kontrak, dan penawaran / Writing orders, contracts and offers",
		rights("master.view procurement.view procurement.contract.view procurement.contract.approve procurement.contract.terminate procurement.rfq.view procurement.rfq.award procurement.supplier_rating.view procurement.supplier_rating.publish procurement.variance.view procurement.variance.approve procurement.p2p_exception.view approvals.inbox")},
	{"warehouse-operator", "Staf gudang / Warehouse operator", "Koreksi stok dan memesan; kartu stok menampilkan biaya barang / Corrections of stock, and ordering; the stock card does show what goods cost",
		rights("inventory.view procurement.receive wms.view wms.manage delivery.order.view delivery.order.confirm delivery.order.ship delivery.order.complete delivery.order.print delivery.return.view delivery.return.create distribution.transfers.view distribution.transfers.dispatch distribution.transfers.receive")},
	{"inventory-manager", "Manajer persediaan / Inventory manager", "Membuat transfer dan mengubah pemasok / Creating transfers and changing suppliers",
		rights("master.view inventory.view inventory.edit wms.view wms.manage procurement.view delivery.order.view delivery.return.view delivery.return.post distribution.transfers.view distribution.transfers.approve distribution.transfers.close report.view approvals.inbox")},
	{"logistics-planner", "Perencana logistik / Logistics planner", "Memberangkatkan, dan menyetujui transfer / Dispatch, and approving transfers",
		rights("master.view inventory.view delivery.order.view logistics.carrier.view logistics.carrier.manage logistics.fleet.view logistics.fleet.manage logistics.freight.view logistics.plan.view logistics.plan.manage distribution.loads.view distribution.loads.create distribution.planning.view distribution.planning.manage distribution.routes.view distribution.routes.create distribution.routes.optimize distribution.transfers.view distribution.transfers.create")},
	{"dispatcher", "Petugas pengiriman / Dispatcher", "Tarif dan biaya angkut / Rates and freight charges",
		rights("delivery.order.view delivery.order.ship delivery.order.complete logistics.carrier.view logistics.fleet.view logistics.plan.view logistics.dispatch.manage distribution.loads.view distribution.loads.dispatch distribution.routes.view distribution.transfers.view distribution.transfers.dispatch")},
	{"freight-clerk", "Staf biaya angkut / Freight clerk", "Memesan dan membayar / Ordering and paying",
		rights("logistics.carrier.view logistics.plan.view logistics.freight.view logistics.freight.manage procurement.view finance.ap.view")},
	{"production-planner", "Perencana produksi / Production planner", "Melepas barang yang ditahan / Releasing goods on hold",
		rights("master.view inventory.view procurement.view sales.order.view mrp.view mrp.manage qms.inspection.view qms.hold.view")},
	{"quality-inspector", "Pemeriksa mutu / Quality inspector", "Keputusan atas ketidaksesuaian / Decisions about non-conformities",
		rights("inventory.view mrp.view qms.specification.view qms.inspection.view qms.inspection.execute qms.ncr.view qms.ncr.create qms.hold.view qms.complaint.view qms.capa.view")},
	{"quality-manager", "Manajer mutu / Quality manager", "Mengatur produksi, dan memverifikasi tindakannya sendiri / Running production, and verifying their own actions",
		rights("inventory.view mrp.view mrp.quality.approve qms.specification.view qms.specification.manage qms.inspection.view qms.ncr.view qms.ncr.manage qms.hold.view qms.hold.manage qms.goods.decide qms.capa.view qms.capa.create qms.capa.manage qms.complaint.view qms.complaint.manage qms.audit.view qms.audit.manage qms.supplier_quality.view qms.supplier_quality.manage documents.view approvals.inbox")},
	{"maintenance-planner", "Perencana pemeliharaan / Maintenance planner", "Mengerjakan perintah kerja / Carrying out work orders",
		rights("inventory.view cmms.asset.view cmms.asset.manage cmms.plan.view cmms.plan.manage cmms.request.create cmms.request.triage cmms.work_order.view cmms.work_order.release cmms.work_order.close cmms.cost.view cmms.cost.approve approvals.inbox")},
	{"technician", "Teknisi / Technician", "Menutup perintah kerja dan menyetujui biaya / Closing work orders and approving their cost",
		rights("inventory.view cmms.asset.view cmms.plan.view cmms.request.create cmms.work_order.view cmms.work_order.execute")},
	{"project-manager", "Manajer proyek / Project manager", "Buku besar dan pembelian / Ledger and purchasing",
		rights("projects.view projects.manage projects.schedule.view projects.schedule.manage projects.time sales.customer.view approvals.inbox")},
	{"project-member", "Anggota proyek / Project member", "Anggaran dan anggota / Budgets and members",
		rights("projects.time")},
	{"store-manager", "Manajer toko / Store manager", "Mengubah stok dan buku besar / Changing stock and the ledger",
		rights("master.view inventory.view pos.view pos.sell pos.manage")},
	{"cashier", "Kasir / Cashier", "Terminal, dan penutupan orang lain / Terminals, and tills of others",
		rights("pos.sell")},
	{"hr-administrator", "Administrator SDM / HR administrator", "Gaji dan penilaian kinerja / Payroll and performance reviews",
		rights("hr.employee.view hr.employee.admin hr.employee.sensitive hr.checklist.admin hr.leave.admin hr.leave.request hr.overtime.admin hr.schedule.admin hr.attendance.import hr.profile_change.admin hr.expense.admin hr.reports.view portal.manage approvals.inbox")},
	{"payroll-operator", "Staf penggajian / Payroll operator", "Membukukan dan membayar gaji / Posting and paying payroll",
		rights("hr.employee.view hr.compensation.view payroll.view payroll.process")},
	{"payroll-approver", "Penyetuju penggajian / Payroll approver", "Menghitung gaji dan mengubahnya / Preparing payroll and changing pay",
		rights("payroll.view payroll.post hr.expense.pay finance.gl.view approvals.inbox")},
	{"performance-administrator", "Administrator kinerja / Performance administrator", "Gaji / Payroll",
		rights("hr.employee.view hr.performance.view hr.performance.admin")},
	{"employee", "Karyawan / Employee", "Data orang lain / Anything about others",
		rights("hr.leave.request hr.overtime.request payroll.payslip.own projects.time")},
	{"sales-representative", "Tenaga penjualan / Sales representative", "Batas kredit (pelanggan yang berasal dari prospek belum memilikinya), persetujuan penawaran, dan piutang / Credit limits (a customer who was a lead has none yet), approval of quotations, and receivables",
		rights("inventory.view crm.view crm.create crm.edit crm.convert sales.customer.view sales.quotation.view sales.quotation.create sales.quotation.edit sales.quotation.convert sales.order.view sales.order.create sales.order.edit sales.order.confirm sales.price.override delivery.order.view")},
	{"sales-manager", "Manajer penjualan / Sales manager", "Menulis penawaran dan pesanan sendiri / Writing quotations and orders",
		rights("inventory.view crm.view crm.team.view crm.manage sales.customer.view sales.customer.create sales.customer.edit sales.customer.delete sales.quotation.view sales.quotation.approve sales.quotation.reject sales.order.view sales.order.cancel sales.order.credit sales.price.manage delivery.order.view delivery.return.view finance.ar.view finance.view_analytics report.view approvals.inbox")},
	{"integration-administrator", "Administrator integrasi / Integration administrator", "Data usaha dan orang / Business records and people",
		rights("org.view org.edit api.manage")},
	{"document-controller", "Pengelola dokumen / Document controller", "Menyetujui dokumennya sendiri / Approving their own documents",
		rights("documents.view documents.upload documents.version documents.review documents.share documents.retention.manage documents.hold.manage documents.admin")},
}

// TemplatePage is a template as the actor sees it.
type TemplatePage struct {
	Template
	Missing []string // rights the actor does not hold, and so cannot give
}

// Suggestions lists the templates with what the actor lacks for each.
func (s *Service) Suggestions(ctx context.Context, actor Actor) ([]TemplatePage, error) {
	mine, err := s.Rights(ctx, actor)
	if err != nil {
		return nil, err
	}
	list := make([]TemplatePage, len(Templates))
	for i, t := range Templates {
		list[i] = TemplatePage{Template: t, Missing: without(t.Rights, mine)}
	}
	return list, nil
}

func without(list, other []string) (rest []string) {
	for _, name := range list {
		if !slices.Contains(other, name) {
			rest = append(rest, name)
		}
	}
	return rest
}

// RoleFrom makes a role from a template, with rights that the actor holds.
func (s *Service) RoleFrom(ctx context.Context, actor Actor, key, name string) (roleID int64, err error) {
	i := slices.IndexFunc(Templates, func(t Template) bool { return t.Key == key })
	if i < 0 {
		return 0, ErrNotFound
	}
	template := Templates[i]
	if name = strings.TrimSpace(name); name == "" || len([]rune(name)) > 100 {
		return 0, ErrInvalid
	}
	err = s.begin(ctx, actor, shared.PermPermissionsAssign, func(tx pgx.Tx) error {
		switch {
		case !actor.Organization:
			return ErrEveryCompany
		case s.isGlobal(name):
			return ErrGlobalRole
		}
		mine, err := s.rights(ctx, tx, actor)
		if err != nil {
			return err
		}
		if len(without(template.Rights, mine)) > 0 || !slices.Contains(mine, shared.PermRolesEdit) {
			return ErrMoreRights
		}
		err = tx.QueryRow(ctx, `INSERT INTO roles(name,description) SELECT $1::text,$2 WHERE NOT EXISTS (SELECT 1 FROM roles WHERE LOWER(TRIM(name))=LOWER($1::text)) RETURNING id`, name, template.Suggested()).Scan(&roleID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrRoleName
		}
		if err != nil {
			return err
		}
		given, err := tx.Exec(ctx, `INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=ANY($2)`, roleID, template.Rights)
		if err != nil {
			return err
		}
		if int(given.RowsAffected()) != len(template.Rights) {
			return errors.New("access: a right of the template does not exist")
		}
		return s.audit.RecordTx(ctx, tx, shared.AuditLog{CompanyID: shared.NoCompany, ActorID: actor.UserID, Action: "roles.created", Entity: "role", EntityID: strconv.FormatInt(roleID, 10),
			Meta: map[string]any{"role": name, "template": key, "given": template.Rights}})
	})
	return roleID, err
}

// Suggested is the name of a role made from the template, unless somebody chooses another.
func (t Template) Suggested() string {
	_, english, _ := strings.Cut(t.Name, " / ")
	return english
}

// Side is one of two sets of rights that are compared: a role, or a template.
type Side struct {
	Value, Name string // in the form
	Rights      []string
	Template    bool
}

// Difference is a right that one of the sides has and the other lacks.
type Difference struct {
	Right, Text string
	One         bool // the first side has it
}

// Comparison is what two roles have in common, and what not.
type Comparison struct {
	Choices     []Side
	One, Other  *Side
	Differences []Difference
	Shared      int
}

// Compare lists the roles and templates, and the differences between two of them if both are chosen.
func (s *Service) Compare(ctx context.Context, one, other string) (page Comparison, err error) {
	rows, err := s.pool.Query(ctx, `SELECT 'r'||r.id,r.name,COALESCE(ARRAY_AGG(p.name) FILTER (WHERE p.name IS NOT NULL),'{}'),FALSE FROM roles r LEFT JOIN role_permissions rp ON rp.role_id=r.id LEFT JOIN permissions p ON p.id=rp.permission_id GROUP BY r.id,r.name ORDER BY r.name,r.id`)
	if err != nil {
		return page, err
	}
	if page.Choices, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Side]); err != nil {
		return page, err
	}
	for _, t := range Templates {
		page.Choices = append(page.Choices, Side{Value: t.Key, Name: t.Name, Rights: t.Rights, Template: true})
	}
	for i := range page.Choices {
		if side := &page.Choices[i]; side.Value == one {
			page.One = side
		}
		if side := &page.Choices[i]; side.Value == other {
			page.Other = side
		}
	}
	if page.One == nil || page.Other == nil {
		return page, nil
	}
	rows, err = s.pool.Query(ctx, `SELECT name,COALESCE(description,''),name=ANY($1) FROM permissions WHERE (name=ANY($1))<>(name=ANY($2)) ORDER BY name`, page.One.Rights, page.Other.Rights)
	if err != nil {
		return page, err
	}
	page.Differences, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Difference])
	page.Shared = len(page.One.Rights) - len(without(page.One.Rights, page.Other.Rights))
	return page, err
}
