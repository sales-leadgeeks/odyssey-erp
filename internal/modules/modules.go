// Package modules lets a company switch off the parts of the program that it does not use. Their data stays, and is there
// again when they are switched on.
package modules

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Module is a part of the program that a company can do without.
type Module struct {
	Key  string // as in company_module_features and company_uses()
	Name string // "Indonesian / English"
	Note string
	// Paths are the addresses that belong to it, with all below them.
	Paths []string
	Needs []string // modules without which it does not work
	// Stops is a statement about a company, $1, that counts what would be left behind where nobody reaches it, and Stuck says so.
	Stops, Stuck string
}

// All are the parts that can be switched off. Sales, purchasing, stock, the ledger and its invoices are always there: the
// others post into them.
var All = []Module{
	{Key: "crm", Name: "CRM", Note: "Prospek, peluang dan kontak / Leads, opportunities and contacts", Paths: []string{"/crm"}},
	{Key: "pos", Name: "Kasir / Point of sale", Note: "Sif, penjualan dan pengembalian di kasir / Shifts, sales and refunds at the till", Paths: []string{"/pos"},
		Stops: `SELECT COUNT(*) FROM pos_sessions WHERE company_id=$1 AND status='OPEN'`, Stuck: "Masih ada sif kasir yang terbuka; tutup dahulu / A shift of the till is still open; close it first"},
	{Key: "hr", Name: "Kepegawaian / Personnel", Note: "Karyawan, cuti, kehadiran, klaim biaya / Employees, leave, attendance, expense claims", Paths: []string{"/hr", "/files/expense-claim"},
		Stops: `SELECT COUNT(*) FROM hr_expense_claims WHERE company_id=$1 AND (status='PENDING' OR status='APPROVED' AND payment_id IS NULL AND settled_at IS NULL)`, Stuck: "Masih ada klaim biaya yang belum diputuskan atau belum dibayar; selesaikan dahulu / Expense claims are not decided or not paid yet; settle them first"},
	{Key: "payroll", Name: "Penggajian / Payroll", Note: "Gaji, THR dan slip / Salaries, holiday allowance and payslips", Paths: []string{"/payroll"}, Needs: []string{"hr"},
		Stops: `SELECT COUNT(*) FROM payroll_runs r LEFT JOIN payroll_payment_batches b ON b.run_id=r.id WHERE r.company_id=$1 AND (r.status='APPROVAL' OR r.status='POSTED' AND b.status IN ('READY','EXPORTED') AND b.total_amount>0)`,
		Stuck: "Masih ada penggajian yang menunggu persetujuan atau pembayaran; catat pembayarannya dahulu / Payroll still waits for approval or payment; record its payment first"},
	{Key: "projects", Name: "Proyek / Projects", Note: "Tugas, tonggak dan jam kerja / Tasks, milestones and hours", Paths: []string{"/projects"}},
	{Key: "mrp", Name: "Produksi / Production", Note: "Resep, perencanaan dan perintah produksi / Recipes, planning and production orders", Paths: []string{"/mrp"},
		Stops: `SELECT COUNT(*) FROM mrp_work_orders WHERE company_id=$1 AND status IN ('RELEASED','IN_PROGRESS','COMPLETED')`, Stuck: "Masih ada perintah produksi yang belum ditutup atau dibatalkan / Production orders are not closed or cancelled yet"},
	{Key: "qms", Name: "Mutu / Quality", Note: "Pemeriksaan, ketidaksesuaian, tindakan perbaikan / Inspections, nonconformities, corrective actions", Paths: []string{"/qms"},
		Stops: `SELECT (SELECT COUNT(*) FROM qms_holds WHERE company_id=$1 AND status='ACTIVE')+(SELECT COUNT(*) FROM qms_inspections WHERE company_id=$1 AND status IN ('PLANNED','IN_PROGRESS'))`,
		Stuck: "Masih ada barang yang ditahan atau pemeriksaan yang menunggu; selesaikan dahulu / Goods are still on hold, or inspections wait; settle them first"},
	{Key: "cmms", Name: "Pemeliharaan / Maintenance", Note: "Aset, perintah kerja, sensor / Assets, work orders, sensors", Paths: []string{"/cmms"}},
	{Key: "logistics", Name: "Pengangkutan / Transport", Note: "Kendaraan, perjalanan, muatan dan transfer antargudang / Vehicles, trips, loads and transfers between warehouses", Paths: []string{"/logistics", "/distribution"},
		Stops: `SELECT (SELECT COUNT(*) FROM transfer_orders WHERE company_id=$1 AND status='IN_TRANSIT')+(SELECT COUNT(*) FROM v_loads WHERE company_id=$1 AND state='IN_TRANSIT')+(SELECT COUNT(*) FROM carrier_bookings b JOIN v_loads v ON v.id=b.load_id WHERE b.company_id=$1 AND (b.state IN ('WAITING','ASKING','UNCLEAR') OR b.state='BOOKED' AND v.state='PLANNED' OR b.pickup='CANCELLING'))+(SELECT COUNT(*) FROM freight_charges c WHERE c.company_id=$1 AND (c.status='CALCULATED' OR c.status='POSTED' AND c.source<>'TRIP'
			AND NOT EXISTS (SELECT 1 FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id WHERE l.freight_charge_id=c.id AND i.status NOT IN ('VOID','DRAFT') AND l.quantity>0)))`,
		Stuck: "Masih ada barang di jalan atau yang dipesankan ekspedisi, atau biaya angkut yang belum selesai / Goods are still on their way or booked with a carrier, or freight charges are not settled"},
	{Key: "documents", Name: "Dokumen / Documents", Note: "Pustaka, tinjauan, tanda tangan dan masa simpan / Library, reviews, signatures and retention; also the receipts of expense claims", Paths: []string{"/documents"}},
}

func find(key string) (Module, bool) {
	i := slices.IndexFunc(All, func(m Module) bool { return m.Key == key })
	if i < 0 {
		return Module{}, false
	}
	return All[i], true
}

// Of returns the module of an address, and none for one that is always there.
func Of(path string) (Module, bool) {
	for _, m := range All {
		for _, p := range m.Paths {
			if path == p || strings.HasPrefix(path, p+"/") {
				return m, true
			}
		}
	}
	return Module{}, false
}

// Off are the keys of what a company has switched off.
type Off []string

// Hides says whether an address belongs to one of them.
func (o Off) Hides(path string) bool {
	m, ok := Of(path)
	return ok && slices.Contains(o, m.Key)
}

// Store knows what each company uses.
type Store struct{ pool *pgxpool.Pool }

// NewStore returns a store.
func NewStore(pool *pgxpool.Pool) *Store { return &Store{pool: pool} }

// Off returns what a company has switched off.
func (s *Store) Off(ctx context.Context, companyID int64) (Off, error) {
	rows, err := s.pool.Query(ctx, `SELECT module FROM company_module_features WHERE company_id=$1 AND NOT enabled`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// OffEverywhere returns what every company has switched off.
func (s *Store) OffEverywhere(ctx context.Context) (map[int64]Off, error) {
	rows, err := s.pool.Query(ctx, `SELECT company_id,ARRAY_AGG(module::text) FROM company_module_features WHERE NOT enabled GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	all := map[int64]Off{}
	var company int64
	var off []string
	_, err = pgx.ForEachRow(rows, []any{&company, &off}, func() error {
		all[company] = off
		return nil
	})
	return all, err
}

func names(keys []string) (indonesian, english string) {
	var a, b []string
	for _, key := range keys {
		m, _ := find(key)
		one, other, both := strings.Cut(m.Name, " / ")
		if !both {
			other = one
		}
		a, b = append(a, one), append(b, other)
	}
	return strings.Join(a, ", "), strings.Join(b, ", ")
}

// Switch turns a module of a company on or off. What needs it, or would be left where nobody reaches it, keeps it on.
func (s *Store) Switch(ctx context.Context, companyID, actorID int64, key string, on bool) error {
	module, ok := find(key)
	if !ok {
		return shared.ErrNotFound
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// One change at a time in a company, so that two do not take away what the other needs.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, companyID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT module FROM company_module_features WHERE company_id=$1 AND NOT enabled`, companyID)
		if err != nil {
			return err
		}
		off, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		if slices.Contains(off, key) != on {
			return nil // it is so already
		}
		var other []string // that stand against it
		for _, m := range All {
			if on && slices.Contains(module.Needs, m.Key) && slices.Contains(off, m.Key) || !on && slices.Contains(m.Needs, key) && !slices.Contains(off, m.Key) {
				other = append(other, m.Key)
			}
		}
		if len(other) > 0 {
			a, b := names(other)
			if on {
				return shared.NewValidationError("", "Aktifkan dahulu: "+a+" / Switch this on first: "+b)
			}
			return shared.NewValidationError("", "Masih dipakai oleh: "+a+" / Still needed by: "+b)
		}
		if !on && module.Stops != "" {
			var left int64
			if err := tx.QueryRow(ctx, module.Stops, companyID).Scan(&left); err != nil {
				return fmt.Errorf("modules: what is left of %s: %w", key, err)
			}
			if left > 0 {
				return shared.NewValidationError("", module.Stuck)
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO company_module_features(company_id,module,enabled,enabled_at,enabled_by) VALUES($1,$2,$3,NOW(),$4)
			ON CONFLICT (company_id,module) DO UPDATE SET enabled=EXCLUDED.enabled,enabled_at=EXCLUDED.enabled_at,enabled_by=EXCLUDED.enabled_by`, companyID, key, on, actorID); err != nil {
			return err
		}
		action := "company.module.off"
		if on {
			action = "company.module.on"
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: "company", EntityID: fmt.Sprint(companyID), Meta: map[string]any{"module": key}})
	})
}
