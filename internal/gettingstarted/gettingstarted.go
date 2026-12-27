// Package gettingstarted says what a company still needs before its first posting, and leads to where it is made.
package gettingstarted

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// Path is where the page is.
const Path = "/getting-started"

// step is something that a company needs. Names are "Indonesian / English".
type step struct {
	Key, Name, Why string
	Page           string // where it is made
	right          string // whoever holds it can do something about it
	missing        func(has has) []string
}

// has is what there is.
type has struct {
	sqlc.CompanySetupRow
	mapped map[string]bool
}

func unless(there bool, what string) []string {
	if there {
		return nil
	}
	return []string{what}
}

var steps = []step{
	{"accounts", "Bagan akun / Chart of accounts", "Dengan nama dan nomor yang dipakai akuntan Anda / With the names and numbers that your accountant uses", "/accounting/coa", shared.PermFinanceGLEdit, func(h has) (missing []string) {
		for _, kind := range []struct{ value, name string }{{"ASSET", "Aset / Asset"}, {"LIABILITY", "Kewajiban / Liability"}, {"EQUITY", "Ekuitas / Equity"}, {"REVENUE", "Pendapatan / Revenue"}, {"EXPENSE", "Beban / Expense"}} {
			missing = append(missing, unless(slices.Contains(h.AccountTypes, kind.value), kind.name)...)
		}
		return missing
	}},
	{"mappings", "Pemetaan akun / Account mappings", "Akun untuk jurnal otomatis; tanpa itu faktur tidak dapat dibukukan / Accounts for automatic journals; without them an invoice cannot be posted", "/accounting/account-mappings", shared.PermFinanceGLEdit, func(h has) (missing []string) {
		for _, p := range mappings.Postings {
			if p.First() {
				missing = append(missing, unless(h.mapped[p.Key], p.Label)...)
			}
		}
		return missing
	}},
	{"periods", "Periode / Periods", "Bulan ini harus terbuka / This month has to be open", "/accounting/periods", shared.PermFinancePeriodClose, func(h has) []string {
		return unless(h.Period, "Periode terbuka untuk hari ini / An open period for today")
	}},
	{"tax-rates", "Tarif pajak / Tax rates", "Yang dipilih pada produk dan pesanan; tidak ada yang dianggap berlaku / Those to choose on products and orders; none is assumed", "/masterdata/taxes", shared.PermMasterEdit, func(h has) []string { return unless(h.TaxRate, "Satu tarif / A rate") }},
	{"tax-settings", "Pengaturan pajak / Tax settings", "Nama, NPWP dan status PKP perusahaan / The name, tax number and VAT status of the company", "/tax/settings", shared.PermTaxConfigManage, func(h has) []string {
		return unless(h.TaxIdentity, "Identitas pajak yang berlaku hari ini / A tax identity for today")
	}},
	{"branch", "Cabang / Branch", "Dokumen dan gudang ada di sebuah cabang / Documents and warehouses are at a branch", "/masterdata/branches", shared.PermMasterEdit, func(h has) []string { return unless(h.Branch, "Satu cabang / A branch") }},
	{"warehouse", "Gudang / Warehouse", "Untuk stok / For stock", "/masterdata/warehouses", shared.PermMasterEdit, func(h has) []string { return unless(h.Warehouse, "Satu gudang / A warehouse") }},
	{"units", "Satuan / Units", "Produk dihitung dalam satuan / Products are counted in units", "/masterdata/units", shared.PermMasterEdit, func(h has) []string { return unless(h.Unit, "Satu satuan / A unit") }},
	{"people", "Orang dan peran / People and roles", "Yang meminta tidak menyetujui, jadi perlu dua orang / Whoever asks does not approve, so there have to be two", "/users", shared.PermUsersEdit, func(h has) []string {
		return unless(h.People >= 2, "Orang kedua dengan peran di perusahaan ini / A second person with a role in this company")
	}},
	{"worker", "Akun untuk pekerjaan otomatis / Account of the worker", "Atas nama siapa program bekerja di latar belakang / In whose name the program works in the background", "/users", shared.PermUsersEdit, func(h has) []string {
		return unless(h.Worker, "WORKER_SYSTEM_USER_ID di server harus menyebut akun yang aktif / WORKER_SYSTEM_USER_ID on the server has to name an active account")
	}},
}

// always says that no company does without a step.
func (s step) always() bool { return s.Key == "accounts" || s.Key == "periods" }

// Step is one of them as a page shows it.
type Step struct {
	Key, Name, Why, Page string
	Missing              []string
	NotNeeded            bool // somebody has said so
	May                  bool // the reader can do something about it
	Always               bool // no company does without it
}

// Open says whether it still has to be done.
func (s Step) Open() bool { return len(s.Missing) > 0 && !s.NotNeeded }

// Pages show them.
type Pages struct {
	pool      *pgxpool.Pool
	logger    *slog.Logger
	templates *view.Engine
	rbac      rbac.Middleware
	worker    int64
	steps     []step // those that the release serves
}

// NewPages returns the pages. Worker is the account in whose name the worker acts, 0 if none was chosen.
func NewPages(pool *pgxpool.Pool, logger *slog.Logger, templates *view.Engine, rbac rbac.Middleware, worker int64, serves func(route string) bool) *Pages {
	return &Pages{pool: pool, logger: logger, templates: templates, rbac: rbac, worker: worker,
		steps: slices.DeleteFunc(slices.Clone(steps), func(s step) bool { return !serves("GET " + s.Page) })}
}

// Rights lists those of which one opens the page.
func Rights() []string {
	var rights []string
	for _, s := range steps {
		if !slices.Contains(rights, s.right) {
			rights = append(rights, s.right)
		}
	}
	return rights
}

// MountRoutes adds the page.
func (p *Pages) MountRoutes(r chi.Router) {
	r.Use(p.rbac.RequireAny(Rights()...))
	r.Get("/", p.show)
	r.Post("/{step}/not-needed", p.say(true))
	r.Post("/{step}/needed", p.say(false))
}

func (p *Pages) load(ctx context.Context, companyID int64, may func(right string) bool) ([]Step, error) {
	q := sqlc.New(p.pool)
	row, err := q.CompanySetup(ctx, sqlc.CompanySetupParams{CompanyID: companyID, Today: pgtype.Date{Time: shared.BusinessToday(), Valid: true}, Worker: p.worker})
	if err != nil {
		return nil, err
	}
	keys, err := q.MappedPostings(ctx, companyID)
	if err != nil {
		return nil, err
	}
	h := has{row, map[string]bool{}}
	for _, key := range keys {
		h.mapped[key] = true
	}
	out := make([]Step, len(p.steps))
	for i, s := range p.steps {
		out[i] = Step{Key: s.Key, Name: s.Name, Why: s.Why, Page: s.Page, Missing: s.missing(h), NotNeeded: slices.Contains(row.NotNeeded, s.Key), May: may(s.right), Always: s.always()}
	}
	return out, nil
}

func (p *Pages) granted(r *http.Request) (func(right string) bool, error) {
	granted, err := p.rbac.Granted(r)
	return func(right string) bool {
		return slices.ContainsFunc(granted, func(held string) bool { return strings.EqualFold(held, right) })
	}, err
}

// Left is how many steps are left of those that a reader can do something about. The dashboard says so.
func (p *Pages) Left(r *http.Request) int {
	who, ok := shared.IdentityFromContext(r.Context())
	if !ok || who.CompanyID <= 0 {
		return 0
	}
	r = r.WithContext(rbac.InCompany(r.Context()))
	may, err := p.granted(r)
	if err != nil || !slices.ContainsFunc(p.steps, func(s step) bool { return may(s.right) }) {
		return 0
	}
	steps, err := p.load(r.Context(), who.CompanyID, may)
	if err != nil {
		p.logger.WarnContext(r.Context(), "what a company still needs", slog.Any("error", err))
		return 0
	}
	left := 0
	for _, s := range steps {
		if s.Open() && s.May {
			left++
		}
	}
	return left
}

func (p *Pages) failed(w http.ResponseWriter, r *http.Request, err error) {
	p.logger.ErrorContext(r.Context(), "getting started", slog.Any("error", err))
	shared.WriteHTTPError(w, http.StatusInternalServerError, "")
}

func (p *Pages) show(w http.ResponseWriter, r *http.Request) {
	who, _ := shared.IdentityFromContext(r.Context())
	may, err := p.granted(r)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	steps, err := p.load(r.Context(), who.CompanyID, may)
	if err != nil {
		p.failed(w, r, err)
		return
	}
	left := 0
	for _, s := range steps {
		if s.Open() {
			left++
		}
	}
	var flash *shared.FlashMessage
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		flash = sess.PopFlash()
	}
	if err := p.templates.Render(w, "pages/getting_started.html", view.TemplateData{Title: "Sebelum pembukuan pertama / Before the first posting", CSRFToken: shared.CSRFTokenFromContext(r.Context()), Flash: flash, CurrentPath: r.URL.Path,
		Data: map[string]any{"Steps": steps, "Left": left}}); err != nil {
		p.logger.ErrorContext(r.Context(), "render getting started", slog.Any("error", err))
	}
}

// say writes down that a company does not need a step, or that it does after all.
func (p *Pages) say(notNeeded bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		who, _ := shared.IdentityFromContext(r.Context())
		may, err := p.granted(r)
		if err != nil {
			p.failed(w, r, err)
			return
		}
		at := slices.IndexFunc(p.steps, func(s step) bool { return s.Key == chi.URLParam(r, "step") })
		if at < 0 || notNeeded && p.steps[at].always() {
			shared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		if !may(p.steps[at].right) {
			shared.WriteHTTPError(w, http.StatusForbidden, "")
			return
		}
		action, key := "setup.not_needed", p.steps[at].Key
		err = pgx.BeginFunc(r.Context(), p.pool, func(tx pgx.Tx) error {
			q := sqlc.New(tx)
			var changed int64
			if notNeeded {
				changed, err = q.SetupStepNotNeeded(r.Context(), sqlc.SetupStepNotNeededParams{CompanyID: who.CompanyID, Step: key, SaidBy: who.UserID})
			} else {
				action = "setup.needed"
				changed, err = q.SetupStepNeeded(r.Context(), sqlc.SetupStepNeededParams{CompanyID: who.CompanyID, Step: key})
			}
			if err != nil || changed == 0 {
				return err
			}
			return shared.RecordAudit(r.Context(), tx, shared.AuditLog{ActorID: who.UserID, CompanyID: who.CompanyID, Action: action, Entity: "setup_step", EntityID: key})
		})
		if err != nil {
			p.failed(w, r, err)
			return
		}
		http.Redirect(w, r, Path, http.StatusSeeOther)
	}
}
