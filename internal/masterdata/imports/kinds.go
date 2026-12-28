package imports

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/accounting/accounts"
	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/categories"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/products"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/suppliers"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/units"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/customers"
	salesshared "github.com/odyssey-erp/odyssey-erp/internal/sales/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	furtherunits "github.com/odyssey-erp/odyssey-erp/internal/units"
)

// ErrMeanwhile is returned when a file no longer does what somebody has looked at.
var ErrMeanwhile = errors.New("imports: somebody has changed a record meanwhile")

func init() {
	shared.RegisterUserSafeMessage(ErrMeanwhile, "Ada data yang berubah sejak pratinjau ini dibuat, jadi belum ada yang diambil alih. Periksa pratinjau yang baru / Some data have changed since this preview was made, so nothing was taken over. Look at the new preview")
}

type column = importfile.Column

func fixed(columns ...column) func(Who) []column { return func(Who) []column { return columns } }

var active = column{Key: "active", Indonesian: "Aktif", English: "Active", Kind: importfile.YesNo, Example: "Ya"}

const twentyThousand = 20000

// The columns of each kind are in the order in which its query returns them, see sql/queries/imports.sql.

var accountKind = Kind{
	Key: "accounts", Name: "Bagan akun / Chart of accounts", Most: 5000, Rights: []string{shared.PermFinanceGLEdit}, Route: "GET /accounting/coa",
	Note: "Akun induk boleh ada di berkas yang sama, di baris mana pun. / A parent can be in the same file, in any row.",
	columns: fixed(
		column{Key: "code", Indonesian: "Kode", English: "Code", Also: []string{"Kode akun", "Account code"}, Needed: true, Longest: 20, Example: "1101"},
		column{Key: "name", Indonesian: "Nama", English: "Name", Also: []string{"Nama akun", "Account name"}, Needed: true, Longest: 120, Example: "Kas kecil"},
		column{Key: "type", Indonesian: "Tipe", English: "Type", Also: []string{"Jenis akun", "Account type"}, Needed: true, Kind: importfile.Choice, Example: "Aset", Options: []importfile.Option{
			{Value: "ASSET", Label: "Aset / Asset", Also: []string{"harta", "aktiva"}}, {Value: "LIABILITY", Label: "Kewajiban / Liability", Also: []string{"utang", "liabilitas"}},
			{Value: "EQUITY", Label: "Ekuitas / Equity", Also: []string{"modal"}}, {Value: "REVENUE", Label: "Pendapatan / Revenue", Also: []string{"income"}}, {Value: "EXPENSE", Label: "Beban / Expense", Also: []string{"biaya"}}}},
		column{Key: "parent", Indonesian: "Kode induk", English: "Parent code", Longest: 20, Example: "1100", Help: "Kode akun di atasnya, dengan tipe yang sama / The code of the account above it, of the same type"},
		active,
	),
	initial: map[string]string{"active": importfile.Yes},
	find: func(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error) {
		if lock {
			if err := q.LockAccountsForImport(ctx, sqlc.LockAccountsForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")}); err != nil {
				return nil, err
			}
		}
		rows, err := q.AccountsForImport(ctx, who.CompanyID)
		k := &known{records: map[string]record{}, accounts: map[string]accountUse{}}
		for _, r := range rows {
			k.records[r.Record[0]], k.accounts[r.Record[0]] = record{r.ID, r.Shared, r.Record}, accountUse{r.Posted, r.Mapped}
		}
		return k, err
	},
	check: checkAccounts,
	save: func(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error {
		q, added, all := sqlc.New(tx), p.in(New), p.in(New, Changed)
		if err := wrote(added, q.ImportNewAccounts, sqlc.ImportNewAccountsParams{CompanyID: who.CompanyID, Codes: p.column(added, "code"), Names: p.column(added, "name"), Types: p.column(added, "type")})(ctx); err != nil {
			return err
		}
		if err := wrote(all, q.ImportAccounts, sqlc.ImportAccountsParams{CompanyID: who.CompanyID, Codes: p.column(all, "code"), Names: p.column(all, "name"), Types: p.column(all, "type"), Parents: p.column(all, "parent"), Active: p.yes(all, "active")})(ctx); err != nil {
			return err
		}
		return auditAccounts(ctx, tx, who, p, all)
	},
}

// auditAccounts writes for each account what its form writes.
func auditAccounts(ctx context.Context, tx pgx.Tx, who Who, p *Plan, entries []*Entry) error {
	rows, err := sqlc.New(tx).AccountsOfCodes(ctx, sqlc.AccountsOfCodesParams{CompanyID: who.CompanyID, Codes: p.column(entries, "code")})
	if err != nil {
		return err
	}
	ids := map[string]sqlc.AccountsOfCodesRow{}
	for _, r := range rows {
		ids[r.Code] = r
	}
	for _, e := range entries {
		action, company := "account.create", ids[e.Code].CompanyID
		if e.State == Changed {
			action = "account.update"
		}
		if company == 0 {
			company = shared.NoCompany // every company uses it
		}
		if err := shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: company, ActorID: who.UserID, Action: action, Entity: "account", EntityID: strconv.FormatInt(ids[e.Code].ID, 10),
			Meta: map[string]any{"code": e.Code, "name": p.get(e, "name"), "type": p.get(e, "type"), "active": p.get(e, "active") == importfile.Yes, "company_id": who.CompanyID, "from": "file"}}); err != nil {
			return err
		}
	}
	return nil
}

// checkAccounts looks at the chart as it will be: a parent can be in the file as well.
func checkAccounts(p *Plan, k *known) {
	type node struct{ kind, parent string }
	chart := map[string]node{}
	for code, r := range k.records {
		chart[code] = node{r.values[2], r.values[3]}
	}
	changing := p.in(New, Changed)
	for _, e := range changing {
		chart[e.Code] = node{p.get(e, "type"), p.get(e, "parent")}
	}
	for _, e := range changing {
		self := chart[e.Code]
		e.refuseFor(accounts.Validate(accounts.Account{Code: e.Code, Name: p.get(e, "name"), Type: accounts.AccountType(self.kind)}))
		if use := k.accounts[e.Code]; e.id != 0 && use.posted && k.records[e.Code].values[2] != self.kind {
			e.refuseFor(accounts.ErrTypeInUse)
		} else if use.mapped && p.get(e, "active") == importfile.No {
			e.refuseFor(accounts.ErrMappedOnly)
		}
		if self.parent == "" {
			continue
		}
		above, there := chart[self.parent]
		if !there {
			e.refuse(fmt.Sprintf("Kode induk: %q tidak ada", self.parent), fmt.Sprintf("Parent code: there is no %q", self.parent))
			continue
		}
		fits := above.kind == self.kind
		for up, steps := self.parent, 0; fits && up != "" && steps <= len(chart); up, steps = chart[up].parent, steps+1 {
			fits = up != e.Code
		}
		if !fits {
			e.refuseFor(accounts.ErrParent)
		}
	}
}

// wrote calls a statement for some records and makes sure that it has written every one of them.
func wrote[P any](entries []*Entry, statement func(context.Context, P) (int64, error), params P) func(context.Context) error {
	return func(ctx context.Context) error {
		if len(entries) == 0 {
			return nil
		}
		n, err := statement(ctx, params)
		if err == nil && n != int64(len(entries)) {
			err = ErrMeanwhile
		}
		return furtherunits.Refused(err)
	}
}

var unitKind = Kind{
	Key: "units", Name: "Satuan / Units", Most: 5000, Rights: []string{shared.PermMasterEdit}, Route: "GET /masterdata/units", everyone: true,
	Note: "Satuan dipakai semua perusahaan. / Every company uses the same units.",
	columns: fixed(
		column{Key: "code", Indonesian: "Kode", English: "Code", Needed: true, Longest: 50, Example: "PCS"},
		column{Key: "name", Indonesian: "Nama", English: "Name", Needed: true, Example: "Buah / Pieces"},
	),
	find: func(ctx context.Context, q *sqlc.Queries, _ Who, t importfile.Table, lock bool) (*known, error) {
		if lock {
			if err := q.LockUnitsForImport(ctx, codes(t, "code")); err != nil {
				return nil, err
			}
		}
		rows, err := q.UnitsForImport(ctx, codes(t, "code"))
		k := &known{records: map[string]record{}}
		for _, r := range rows {
			k.records[r.Record[0]] = record{r.ID, true, r.Record}
		}
		return k, err
	},
	check: func(p *Plan, _ *known) {
		for _, e := range p.in(New, Changed) {
			e.refuseFor(units.Validate(units.Unit{Code: e.Code, Name: p.get(e, "name")}))
		}
	},
	save: func(ctx context.Context, tx pgx.Tx, _ Who, p *Plan) error {
		q, added, changed := sqlc.New(tx), p.in(New), p.in(Changed)
		if err := wrote(added, q.ImportNewUnits, sqlc.ImportNewUnitsParams{Codes: p.column(added, "code"), Names: p.column(added, "name")})(ctx); err != nil {
			return err
		}
		return wrote(changed, q.ImportUnits, sqlc.ImportUnitsParams{Ids: ids(changed), Names: p.column(changed, "name")})(ctx)
	},
}

var categoryKind = Kind{
	Key: "categories", Name: "Kategori produk / Product categories", Most: 5000, Rights: []string{shared.PermMasterEdit}, Route: "GET /masterdata/categories",
	columns: fixed(
		column{Key: "code", Indonesian: "Kode", English: "Code", Needed: true, Longest: 50, Example: "SPARE"},
		column{Key: "name", Indonesian: "Nama", English: "Name", Needed: true, Example: "Suku cadang"},
	),
	find: func(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error) {
		if lock {
			if err := q.LockCategoriesForImport(ctx, sqlc.LockCategoriesForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")}); err != nil {
				return nil, err
			}
		}
		rows, err := q.CategoriesForImport(ctx, sqlc.CategoriesForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")})
		k := &known{records: map[string]record{}}
		for _, r := range rows {
			k.records[r.Record[0]] = record{r.ID, r.Shared, r.Record}
		}
		return k, err
	},
	check: func(p *Plan, _ *known) {
		for _, e := range p.in(New, Changed) {
			e.refuseFor(categories.Validate(categories.Category{Code: e.Code, Name: p.get(e, "name")}))
		}
	},
	save: func(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error {
		q, added, changed := sqlc.New(tx), p.in(New), p.in(Changed)
		if err := wrote(added, q.ImportNewCategories, sqlc.ImportNewCategoriesParams{CompanyID: who.CompanyID, Codes: p.column(added, "code"), Names: p.column(added, "name")})(ctx); err != nil {
			return err
		}
		return wrote(changed, q.ImportCategories, sqlc.ImportCategoriesParams{CompanyID: who.CompanyID, Ids: ids(changed), Names: p.column(changed, "name")})(ctx)
	},
}

var (
	email = column{Key: "email", Indonesian: "Email", English: "Email", Also: []string{"E-mail"}, Example: "info@example.com"}
	phone = column{Key: "phone", Indonesian: "Telepon", English: "Phone", Also: []string{"Nomor telepon", "No. HP", "No. telepon", "Phone number"}, Longest: 50, Example: "021-5550100"}
	taxID = column{Key: "tax_id", Indonesian: "NPWP", English: "Tax number", Also: []string{"Tax ID"}, Longest: 50, Example: "0123456789012000"}
)

// numbers are whole numbers that a column was read as.
func numbers(texts []string) []int32 {
	out := make([]int32, len(texts))
	for i, text := range texts {
		n, _ := strconv.ParseInt(text, 10, 32)
		out[i] = int32(n) //nolint:gosec // 32 bits were read
	}
	return out
}

func amount(text string) float64 {
	n, _ := shared.ParseOptionalAmount(text) // the column has read it
	return n
}

var customerKind = Kind{
	Key: "customers", Name: "Pelanggan / Customers", Most: twentyThousand, Rights: []string{shared.PermCustomerCreate, shared.PermCustomerEdit}, Route: "GET /sales/customers",
	columns: fixed(
		column{Key: "code", Indonesian: "Kode", English: "Code", Also: []string{"Kode pelanggan", "Customer code"}, Needed: true, Longest: 50, Example: "C-001"},
		column{Key: "name", Indonesian: "Nama", English: "Name", Also: []string{"Nama pelanggan", "Customer name"}, Needed: true, Example: "PT Contoh Jaya"},
		email, phone, taxID,
		column{Key: "credit_limit", Indonesian: "Batas kredit", English: "Credit limit", Kind: importfile.Money, Digits: 15, Example: "25000000", Help: "0 atau kosong berarti tanpa batas / 0 or empty means none"},
		column{Key: "terms", Indonesian: "Termin (hari)", English: "Payment terms (days)", Also: []string{"Termin", "Payment terms"}, Kind: importfile.Whole, Example: "30", Help: "Tanpa isi: 30 hari / 30 days if it is empty"},
		column{Key: "address1", Indonesian: "Alamat", English: "Address", Also: []string{"Alamat 1", "Address line 1"}, Example: "Jl. Melati 1"},
		column{Key: "address2", Indonesian: "Alamat 2", English: "Address line 2"},
		column{Key: "city", Indonesian: "Kota", English: "City", Longest: 100, Example: "Jakarta"},
		column{Key: "state", Indonesian: "Provinsi", English: "Province", Also: []string{"State"}, Longest: 100},
		column{Key: "postal_code", Indonesian: "Kode pos", English: "Postal code", Longest: 20, Example: "10110"},
		column{Key: "country", Indonesian: "Negara", English: "Country", Longest: 2, Example: "ID", Help: "Kode dua huruf; tanpa isi: ID / A code of two letters; ID if it is empty"},
		column{Key: "notes", Indonesian: "Catatan", English: "Notes", Longest: 2000, Lines: true},
	),
	initial: map[string]string{"credit_limit": "0", "terms": "30", "country": "ID"},
	find: func(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error) {
		if lock {
			if err := q.LockCustomersForImport(ctx, sqlc.LockCustomersForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")}); err != nil {
				return nil, err
			}
		}
		rows, err := q.CustomersForImport(ctx, sqlc.CustomersForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")})
		k := &known{records: map[string]record{}}
		for _, r := range rows {
			k.records[r.Record[0]] = record{r.ID, false, r.Record}
		}
		return k, err
	},
	check: func(p *Plan, _ *known) {
		for _, e := range p.in(New, Changed) {
			text := func(key string) *string { // the forms have nothing where there is nothing
				if value := p.get(e, key); value != "" {
					return &value
				}
				return nil
			}
			if address := p.get(e, "email"); address != "" && salesshared.Validate.Var(address, "email") != nil {
				e.refuse(fmt.Sprintf("Email: %q bukan alamat email", address), fmt.Sprintf("Email: %q is no email address", address))
				continue
			}
			if terms := amount(p.get(e, "terms")); terms > 365 {
				e.refuse("Termin paling lama 365 hari", "Payment terms are at most 365 days")
				continue
			}
			if country := p.get(e, "country"); len(country) != 2 || strings.ToUpper(country) != country {
				e.refuse(fmt.Sprintf("Negara: %q bukan kode dua huruf besar, seperti ID", country), fmt.Sprintf("Country: %q is no code of two capital letters, such as ID", country))
				continue
			}
			e.refuseFor(salesshared.Struct(customers.CreateCustomerRequest{Code: e.Code, Name: p.get(e, "name"), CompanyID: 1, Email: text("email"), Phone: text("phone"), TaxID: text("tax_id"), CreditLimit: amount(p.get(e, "credit_limit")),
				PaymentTermsDays: int(amount(p.get(e, "terms"))), AddressLine1: text("address1"), AddressLine2: text("address2"), City: text("city"), State: text("state"), PostalCode: text("postal_code"), Country: p.get(e, "country"), Notes: text("notes")}))
		}
	},
	save: func(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error {
		q, added, changed := sqlc.New(tx), p.in(New), p.in(Changed)
		c := func(key string) []string { return p.column(added, key) }
		if err := wrote(added, q.ImportNewCustomers, sqlc.ImportNewCustomersParams{CompanyID: who.CompanyID, CreatedBy: who.UserID, Codes: c("code"), Names: c("name"), Emails: c("email"), Phones: c("phone"), TaxIds: c("tax_id"), CreditLimits: c("credit_limit"),
			Terms: numbers(c("terms")), Addresses1: c("address1"), Addresses2: c("address2"), Cities: c("city"), States: c("state"), PostalCodes: c("postal_code"), Countries: c("country"), Notes: c("notes")})(ctx); err != nil {
			return err
		}
		c = func(key string) []string { return p.column(changed, key) }
		return wrote(changed, q.ImportCustomers, sqlc.ImportCustomersParams{CompanyID: who.CompanyID, Ids: ids(changed), Names: c("name"), Emails: c("email"), Phones: c("phone"), TaxIds: c("tax_id"), CreditLimits: c("credit_limit"),
			Terms: numbers(c("terms")), Addresses1: c("address1"), Addresses2: c("address2"), Cities: c("city"), States: c("state"), PostalCodes: c("postal_code"), Countries: c("country"), Notes: c("notes")})(ctx)
	},
}

var supplierKind = Kind{
	Key: "suppliers", Name: "Pemasok / Suppliers", Most: twentyThousand, Rights: []string{shared.PermMasterEdit}, Route: "GET /masterdata/suppliers",
	Note: "Rekening bank pemasok tidak ada di berkas ini: orang kedua menyetujuinya di halamannya. / Bank accounts of suppliers are not in this file: a second person accepts them on their page.",
	columns: fixed(
		column{Key: "code", Indonesian: "Kode", English: "Code", Also: []string{"Kode pemasok", "Supplier code"}, Needed: true, Longest: 50, Example: "S-001"},
		column{Key: "name", Indonesian: "Nama", English: "Name", Also: []string{"Nama pemasok", "Supplier name"}, Needed: true, Example: "CV Contoh Abadi"},
		email, phone,
		column{Key: "tax_id", Indonesian: "NPWP", English: "Tax number", Also: []string{"Tax ID"}, Longest: 50, Example: "0123456789012000", Help: "15 atau 16 angka / 15 or 16 digits"},
		column{Key: "address", Indonesian: "Alamat", English: "Address", Longest: 500, Lines: true, Example: "Jl. Kenanga 2, Bandung"},
		active,
	),
	initial: map[string]string{"active": importfile.Yes},
	find: func(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error) {
		if lock {
			if err := q.LockSuppliersForImport(ctx, sqlc.LockSuppliersForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")}); err != nil {
				return nil, err
			}
		}
		rows, err := q.SuppliersForImport(ctx, sqlc.SuppliersForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")})
		k := &known{records: map[string]record{}}
		for _, r := range rows {
			k.records[r.Record[0]] = record{r.ID, r.Shared, r.Record}
		}
		return k, err
	},
	check: func(p *Plan, _ *known) {
		for _, e := range p.in(New, Changed) {
			e.refuseFor(suppliers.Validate(suppliers.Supplier{Code: e.Code, Name: p.get(e, "name"), TaxID: p.get(e, "tax_id")}))
		}
	},
	save: func(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error {
		q, added, changed := sqlc.New(tx), p.in(New), p.in(Changed)
		c := func(key string) []string { return p.column(added, key) }
		if err := wrote(added, q.ImportNewSuppliers, sqlc.ImportNewSuppliersParams{CompanyID: who.CompanyID, Codes: c("code"), Names: c("name"), Emails: c("email"), Phones: c("phone"), TaxIds: c("tax_id"), Addresses: c("address"), Active: p.yes(added, "active")})(ctx); err != nil {
			return err
		}
		c = func(key string) []string { return p.column(changed, key) }
		return wrote(changed, q.ImportSuppliers, sqlc.ImportSuppliersParams{CompanyID: who.CompanyID, Ids: ids(changed), Names: c("name"), Emails: c("email"), Phones: c("phone"), TaxIds: c("tax_id"), Addresses: c("address"), Active: p.yes(changed, "active")})(ctx)
	},
}

// Ways in which a product is followed.
const (
	trackNone   = "NONE"
	trackLot    = "LOT"
	trackSerial = "SERIAL"
)

var productKind = Kind{
	Key: "products", Name: "Produk / Products", Most: twentyThousand, Rights: []string{shared.PermMasterEdit}, Route: "GET /masterdata/products",
	Note: "Satuan, kategori, pajak dan pemasok harus sudah ada. Barcode hanya diterima dari orang yang mengelola gudang, dan ditambahkan pada yang sudah dimiliki produk. / Units, categories, taxes and suppliers have to be there already. A barcode is only taken from people who manage the warehouse, and added to those that the product has.",
	columns: func(who Who) []column {
		if who.may(shared.PermWMSManage) {
			return productColumns
		}
		return slices.DeleteFunc(slices.Clone(productColumns), func(c column) bool { return c.Key == "barcode" })
	},
	initial: map[string]string{"min_stock": "0", "reorder_target": "0", "cost_method": "AVG", "tracking": trackNone, "weight": "0", "active": importfile.Yes},
	adds:    "barcode",
	find:    findProducts, check: checkProducts, save: saveProducts,
}

var productColumns = []column{
	{Key: "code", Indonesian: "Kode", English: "Code", Also: []string{"SKU", "Kode produk", "Product code"}, Needed: true, Longest: 100, Example: "BRG-001"},
	{Key: "name", Indonesian: "Nama", English: "Name", Also: []string{"Nama produk", "Product name"}, Needed: true, Example: "Baut M8"},
	{Key: "category", Indonesian: "Kategori", English: "Category", Also: []string{"Kode kategori", "Category code"}, Needed: true, Example: "SPARE", Help: "Kodenya / Its code"},
	{Key: "unit", Indonesian: "Satuan", English: "Unit", Also: []string{"Kode satuan", "Unit code"}, Needed: true, Example: "PCS", Help: "Kodenya / Its code"},
	{Key: "barcode", Indonesian: "Barcode", English: "Barcode", Longest: 100, Example: "8991234567890"},
	{Key: "price", Indonesian: "Harga jual", English: "Price", Also: []string{"Harga", "Selling price"}, Needed: true, Kind: importfile.Money, Example: "1250.50"},
	{Key: "min_stock", Indonesian: "Stok minimum", English: "Minimum stock", Kind: importfile.Quantity, Digits: 10, Example: "10"},
	{Key: "reorder_target", Indonesian: "Target pengisian", English: "Reorder target", Kind: importfile.Quantity, Digits: 10},
	{Key: "cost_method", Indonesian: "Metode biaya", English: "Cost method", Kind: importfile.Choice, Options: []importfile.Option{{Value: "AVG", Label: "Rata-rata / Average", Also: []string{"weighted average"}}, {Value: "FIFO", Label: "FIFO"}}, Example: "Rata-rata", Help: "Tanpa isi: rata-rata / Average if it is empty"},
	{Key: "tracking", Indonesian: "Pelacakan", English: "Tracking", Kind: importfile.Choice, Options: []importfile.Option{{Value: trackNone, Label: "Tidak / None", Also: []string{"no"}}, {Value: trackLot, Label: "Lot", Also: []string{"batch"}}, {Value: trackSerial, Label: "Nomor seri / Serial number", Also: []string{"serial"}}}, Example: "Tidak"},
	{Key: "tax", Indonesian: "Pajak", English: "Tax", Also: []string{"Kode pajak", "Tax code"}, Help: "Kodenya / Its code"},
	{Key: "supplier", Indonesian: "Pemasok utama", English: "Preferred supplier", Help: "Kodenya / Its code"},
	{Key: "weight", Indonesian: "Berat (kg)", English: "Weight (kg)", Also: []string{"Berat", "Weight"}, Kind: importfile.Quantity, Digits: 10},
	active,
}

func set(values []string, err error) (map[string]bool, error) {
	out := map[string]bool{}
	for _, value := range values {
		out[value] = true
	}
	return out, err
}

func findProducts(ctx context.Context, q *sqlc.Queries, who Who, t importfile.Table, lock bool) (*known, error) {
	if lock {
		if err := q.LockProductsForImport(ctx, sqlc.LockProductsForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")}); err != nil {
			return nil, err
		}
	}
	rows, err := q.ProductsForImport(ctx, sqlc.ProductsForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "code")})
	if err != nil {
		return nil, err
	}
	k := &known{records: map[string]record{}, choices: map[string]map[string]bool{}, barcodes: map[string]string{}}
	for _, r := range rows {
		values := r.Record
		if t.Place("barcode") < 0 {
			at := slices.IndexFunc(productColumns, func(c column) bool { return c.Key == "barcode" })
			values = slices.Delete(slices.Clone(values), at, at+1)
		}
		k.records[r.Record[0]] = record{r.ID, r.Shared, values}
	}
	if k.choices["unit"], err = set(q.UnitCodesForImport(ctx, codes(t, "unit"))); err != nil {
		return nil, err
	}
	if k.choices["tax"], err = set(q.TaxCodesForImport(ctx, codes(t, "tax"))); err != nil {
		return nil, err
	}
	if k.choices["category"], err = set(q.CategoryCodesForImport(ctx, sqlc.CategoryCodesForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "category")})); err != nil {
		return nil, err
	}
	if k.choices["supplier"], err = set(q.SupplierCodesForImport(ctx, sqlc.SupplierCodesForImportParams{CompanyID: who.CompanyID, Codes: codes(t, "supplier")})); err != nil {
		return nil, err
	}
	taken, err := q.BarcodesForImport(ctx, sqlc.BarcodesForImportParams{CompanyID: who.CompanyID, Barcodes: codes(t, "barcode")})
	for _, b := range taken {
		k.barcodes[b.Barcode] = b.Sku
	}
	return k, err
}

func checkProducts(p *Plan, k *known) {
	place, first := p.place("barcode"), map[string]string{}
	for _, e := range p.in(New, Changed, Same) {
		barcode := ""
		if place >= 0 {
			barcode = e.given[place]
		}
		if barcode == "" {
			continue
		}
		owner, taken := k.barcodes[barcode]
		if other := first[barcode]; other != "" {
			owner, taken = other, true
		}
		switch {
		case taken && owner == "":
			e.refuse(fmt.Sprintf("Barcode %s milik sebuah rak gudang", barcode), fmt.Sprintf("Barcode %s is that of a bin of the warehouse", barcode))
		case taken && owner != e.Code:
			e.refuse(fmt.Sprintf("Barcode %s milik produk %s", barcode, owner), fmt.Sprintf("Barcode %s is that of product %s", barcode, owner))
		case strings.ContainsAny(barcode, " ·"):
			e.refuse("Barcode tidak boleh berisi spasi", "A barcode has no spaces")
		}
		first[barcode] = e.Code
	}
	for _, e := range p.in(New, Changed) {
		e.refuseFor(products.Validate(products.Product{Code: e.Code, Name: p.get(e, "name"), CostMethod: p.get(e, "cost_method"), Price: amount(p.get(e, "price")), MinStock: amount(p.get(e, "min_stock")), ReorderTarget: amount(p.get(e, "reorder_target")),
			WeightKg: amount(p.get(e, "weight")), TrackBatch: p.get(e, "tracking") == trackLot, TrackSerial: p.get(e, "tracking") == trackSerial}))
	}
}

func saveProducts(ctx context.Context, tx pgx.Tx, who Who, p *Plan) error {
	q, added, changed := sqlc.New(tx), p.in(New), p.in(Changed)
	c := func(key string) []string { return p.column(added, key) }
	if err := wrote(added, q.ImportNewProducts, sqlc.ImportNewProductsParams{CompanyID: who.CompanyID, Codes: c("code"), Names: c("name"), Categories: c("category"), Units: c("unit"), Prices: c("price"), MinStocks: c("min_stock"), ReorderTargets: c("reorder_target"),
		CostMethods: c("cost_method"), Trackings: c("tracking"), Taxes: c("tax"), Suppliers: c("supplier"), Weights: c("weight"), Active: p.yes(added, "active")})(ctx); err != nil {
		return err
	}
	c = func(key string) []string { return p.column(changed, key) }
	if err := wrote(changed, q.ImportProducts, sqlc.ImportProductsParams{CompanyID: who.CompanyID, Ids: ids(changed), Names: c("name"), Categories: c("category"), Units: c("unit"), Prices: c("price"), MinStocks: c("min_stock"), ReorderTargets: c("reorder_target"),
		CostMethods: c("cost_method"), Trackings: c("tracking"), Taxes: c("tax"), Suppliers: c("supplier"), Weights: c("weight"), Active: p.yes(changed, "active")})(ctx); err != nil {
		return err
	}
	// The record names all that the product has afterwards, and the file the one that is added.
	var with []*Entry
	var barcodes []string
	for _, e := range p.in(New, Changed) {
		if slices.ContainsFunc(e.Changes, func(c Change) bool { return c.Column.Key == "barcode" }) {
			with, barcodes = append(with, e), append(barcodes, e.given[p.place("barcode")])
		}
	}
	return wrote(with, q.ImportNewBarcodes, sqlc.ImportNewBarcodesParams{CompanyID: who.CompanyID, Codes: p.column(with, "code"), Barcodes: barcodes})(ctx)
}
