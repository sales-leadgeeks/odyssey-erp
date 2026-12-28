// Package choices offers the records of a company to forms, so that nobody has to know the
// number of a row.
package choices

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Option is a record to choose from.
type Option struct {
	ID         int64
	Code, Name string
}

// Product is a product to choose from.
type Product struct {
	ID              int64
	SKU, Name, Unit string
	TaxID           int64
	Batch, Serial   bool   // whether each receipt names a lot, or every single piece
	Inactive        bool   // still in older documents, and in no new one
	Price           string // that it is sold for, in the currency of the company
	Units           []ProductUnit
}

// ProductUnit is a further unit of a product.
type ProductUnit struct {
	units.Unit
	Buys, Sells, Active bool
}

// Purpose is what a unit is chosen for.
type Purpose int

// Units are chosen to buy or to sell in.
const (
	Buying Purpose = iota
	Selling
)

func (u ProductUnit) serves(purpose Purpose) bool {
	return u.Active && (purpose == Buying && u.Buys || purpose == Selling && u.Sells)
}

// For are the units that a product can be bought or sold in, besides its base unit.
func (p Product) For(purpose Purpose) (of []units.Unit) {
	for _, u := range p.Units {
		if u.serves(purpose) {
			of = append(of, u.Unit)
		}
	}
	return of
}

// BuyingUnits and SellingUnits are for pages.
func (p Product) BuyingUnits() []units.Unit  { return p.For(Buying) }
func (p Product) SellingUnits() []units.Unit { return p.For(Selling) }

// InLine is Problem for an error that has a text for people.
func InLine(i int, err error) error {
	indonesian, english, _ := strings.Cut(shared.UserMessage(err), " / ")
	return Problem(i, indonesian, english)
}

// UnitNames are those of the further units in which some of the products can be chosen, for a form that offers them. used
// are those that its lines have already. Without any, the form need not ask.
func UnitNames(products []Product, purpose Purpose, used ...string) []string {
	var names []string
	for _, product := range products {
		for _, unit := range product.For(purpose) {
			names = append(names, unit.Name)
		}
	}
	for _, name := range used {
		if name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// UnitNamed returns the unit that a text names, the base unit for none. before are the units that the document has
// already: they stay, even if they were switched off.
func (p Product) UnitNamed(text string, purpose Purpose, before ...int64) (units.Unit, error) {
	text = strings.TrimSpace(text)
	if text == "" || strings.EqualFold(text, p.Unit) {
		return units.Unit{}, nil
	}
	for _, u := range p.Units {
		if strings.EqualFold(text, u.Name) && (u.serves(purpose) || slices.Contains(before, u.ID)) {
			return u.Unit, nil
		}
	}
	names := []string{p.Unit}
	for _, u := range p.For(purpose) {
		names = append(names, u.Name)
	}
	of := strings.Join(names, ", ")
	text = shared.CleanText(text, 40)
	if purpose == Selling {
		return units.Unit{}, shared.NewValidationError("", "Produk "+p.SKU+" dijual per "+of+", bukan "+text+" / Product "+p.SKU+" is sold by "+of+", not "+text)
	}
	return units.Unit{}, shared.NewValidationError("", "Produk "+p.SKU+" dibeli per "+of+", bukan "+text+" / Product "+p.SKU+" is bought by "+of+", not "+text)
}

// UnitOf returns a further unit by its id, and the base unit for one that the product does not have.
func (p Product) UnitOf(id int64) units.Unit {
	for _, u := range p.Units {
		if u.ID == id && id != 0 {
			return u.Unit
		}
	}
	return units.Unit{}
}

// separator stands between the code and the name of a label.
const separator = " — "

// Label is how a product is offered. Its code leads back to it.
func (p Product) Label() string { return p.SKU + separator + p.Name }

// Tax is a tax rate to choose from.
type Tax struct {
	ID         int64
	Code, Name string
	Rate       string
}

// Service reads choices.
type Service struct{ queries *sqlc.Queries }

// NewService returns a service on a database.
func NewService(db sqlc.DBTX) *Service { return &Service{queries: sqlc.New(db)} }

// Products lists the active products of a company by code.
func (s *Service) Products(ctx context.Context, companyID int64) ([]Product, error) {
	rows, err := s.queries.ListProductChoices(ctx, companyID)
	products := make([]Product, len(rows))
	for i, row := range rows {
		products[i] = Product{ID: row.ID, SKU: row.Sku, Name: row.Name, Unit: row.Unit, TaxID: row.TaxID, Batch: row.TrackBatch, Serial: row.TrackSerial, Price: row.Price}
	}
	if err != nil {
		return products, err
	}
	of, err := s.units(ctx, companyID, nil)
	for i := range products {
		products[i].Units = of[products[i].ID]
	}
	return products, err
}

func (s *Service) units(ctx context.Context, companyID int64, products []int64) (map[int64][]ProductUnit, error) {
	rows, err := s.queries.UnitsOfProducts(ctx, sqlc.UnitsOfProductsParams{CompanyID: companyID, Products: append([]int64{}, products...)})
	of := map[int64][]ProductUnit{}
	for _, row := range rows {
		of[row.ProductID] = append(of[row.ProductID], ProductUnit{units.Unit{ID: row.ID, Name: row.Name, Num: row.Num, Den: row.Den}, row.Buys, row.Sells, row.Active})
	}
	return of, err
}

// Find returns the products that texts name: by label, by code, or by id as "#12". Texts that
// name none are missing in the result.
func (s *Service) Find(ctx context.Context, companyID int64, texts []string) (map[string]Product, error) {
	var skus []string
	var ids []int64
	for _, text := range texts {
		for _, sku := range codes(text) {
			skus = append(skus, strings.ToUpper(sku))
		}
		if id, err := strconv.ParseInt(strings.TrimPrefix(text, "#"), 10, 64); err == nil && strings.HasPrefix(text, "#") {
			ids = append(ids, id)
		}
	}
	rows, err := s.queries.FindProductChoices(ctx, sqlc.FindProductChoicesParams{CompanyID: companyID, Skus: skus, Ids: ids})
	if err != nil {
		return nil, err
	}
	products := make([]int64, len(rows))
	for i, row := range rows {
		products[i] = row.ID
	}
	of := map[int64][]ProductUnit{}
	if len(products) > 0 {
		if of, err = s.units(ctx, companyID, products); err != nil {
			return nil, err
		}
	}
	found := map[string]Product{}
	for _, text := range texts {
		best := 0
		for _, row := range rows {
			product := Product{ID: row.ID, SKU: row.Sku, Name: row.Name, Unit: row.Unit, TaxID: row.TaxID, Batch: row.TrackBatch, Serial: row.TrackSerial, Inactive: !row.IsActive, Price: row.Price, Units: of[row.ID]}
			if fits := product.fits(text); fits > best {
				best, found[text] = fits, product
			}
		}
	}
	return found, nil
}

// fits says how well a text names a product: its label best, then its code as it is written, then in
// any case. Codes of two products can differ in that alone.
func (p Product) fits(text string) int {
	candidates := codes(text)
	switch {
	case text == p.Label() || text == "#"+strconv.FormatInt(p.ID, 10):
		return 3
	case slices.Contains(candidates, p.SKU):
		return 2
	case slices.ContainsFunc(candidates, func(code string) bool { return strings.EqualFold(code, p.SKU) }):
		return 1
	}
	return 0
}

// Nobody has a code or a number that is longer than this, or with more separators in it.
const (
	longestText = 400
	mostParts   = 8
)

// codes are what the code of a product can be in a text: all of it, or what stands before a separator,
// which a code can have, too.
func codes(text string) []string {
	if len(text) > longestText {
		return nil
	}
	parts := strings.SplitN(text, separator, mostParts)
	list := make([]string, len(parts))
	for i := range parts {
		list[i] = strings.TrimSpace(strings.Join(parts[:i+1], separator))
	}
	return list
}

// Suppliers lists the suppliers of a company by name.
func (s *Service) Suppliers(ctx context.Context, companyID int64) ([]Option, error) {
	rows, err := s.queries.SuppliersOfCompany(ctx, companyID)
	options := make([]Option, len(rows))
	for i, row := range rows {
		options[i] = Option{ID: row.ID, Name: row.Name}
	}
	return options, err
}

// Warehouses lists the warehouses of a company by name.
func (s *Service) Warehouses(ctx context.Context, companyID int64) ([]Option, error) {
	rows, err := s.queries.ListWarehouseChoices(ctx, companyID)
	options := make([]Option, len(rows))
	for i, row := range rows {
		options[i] = Option(row)
	}
	return options, err
}

// Customers lists the active customers of a company by name.
func (s *Service) Customers(ctx context.Context, companyID int64) ([]Option, error) {
	rows, err := s.queries.ListCustomerChoices(ctx, companyID)
	options := make([]Option, len(rows))
	for i, row := range rows {
		options[i] = Option(row)
	}
	return options, err
}

// Colleagues lists the people who work in a company by name.
func (s *Service) Colleagues(ctx context.Context, companyID int64) ([]Option, error) {
	rows, err := s.queries.ListColleagues(ctx, companyID)
	options := make([]Option, len(rows))
	for i, row := range rows {
		options[i] = Option{ID: row.ID, Name: row.Name}
	}
	return options, err
}

// errNotAColleague refuses somebody who does not work in the company, whose name nobody there should learn.
var errNotAColleague = shared.NewValidationError("", "Orang ini tidak bekerja di perusahaan ini / This person does not work in this company")

// CheckColleague refuses a user who does not work in a company now; nil is nobody.
func (s *Service) CheckColleague(ctx context.Context, companyID int64, userID *int64) error {
	if userID == nil {
		return nil
	}
	works, err := s.queries.IsColleague(ctx, sqlc.IsColleagueParams{UserID: *userID, CompanyID: companyID})
	if err == nil && !works {
		err = errNotAColleague
	}
	return err
}

// Who returns the name of a user, and nothing for nobody.
func (s *Service) Who(ctx context.Context, id *int64) (string, error) {
	if s == nil || id == nil {
		return "", nil
	}
	rows, err := s.queries.NamesOfUsers(ctx, []int64{*id})
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0].Name, nil
}

// BaseCurrency is the currency in which a company keeps its books and its prices.
func (s *Service) BaseCurrency(ctx context.Context, companyID int64) (string, error) {
	return s.queries.BaseCurrency(ctx, companyID)
}

// Taxes lists the tax rates.
func (s *Service) Taxes(ctx context.Context) ([]Tax, error) {
	rows, err := s.queries.ListTaxChoices(ctx)
	taxes := make([]Tax, len(rows))
	for i, row := range rows {
		taxes[i] = Tax(row)
	}
	return taxes, err
}

// Price is what a product cost, and how it was taxed.
type Price struct {
	Amount string
	TaxID  int64
	For    units.Unit // the one that it was for
}

// LastPrices returns what a supplier took for products the last time, by product.
func (s *Service) LastPrices(ctx context.Context, companyID, supplierID int64, currency string, products []int64) (map[int64]Price, error) {
	rows, err := s.queries.LastPurchasePrices(ctx, sqlc.LastPurchasePricesParams{CompanyID: companyID, SupplierID: supplierID, Currency: currency, Products: products})
	prices := make(map[int64]Price, len(rows))
	for _, row := range rows {
		prices[row.ProductID] = Price{Amount: row.Price, TaxID: row.TaxID, For: units.Unit{ID: row.UnitID, Num: row.Num, Den: row.Den}}
	}
	return prices, err
}

// Line is a line of a form as somebody typed it, so that a form with a mistake comes back as
// it was.
type Line struct {
	Product, Quantity, Price, TaxID, Note string
	Unit                                  string // that the quantity is in, the base unit if it is left out
	Lot, Expiry, Serials                  string
}

// Lines reads the lines of a form. Those without anything in them are left out. Programs that
// know the id of a product may send product_id instead of product.
func Lines(form map[string][]string, price string) []Line {
	at := func(name string, i int) string {
		if values := form[name]; i < len(values) {
			return strings.TrimSpace(values[i])
		}
		return ""
	}
	var lines []Line
	for i := range max(len(form["product"]), len(form["product_id"])) {
		line := Line{Product: at("product", i), Quantity: at("qty", i), Unit: at("unit", i), Price: at(price, i), TaxID: at("tax_id", i), Note: at("line_note", i),
			Lot: at("lot_number", i), Expiry: at("expiry_date", i), Serials: at("serial_numbers", i)}
		if id := at("product_id", i); line.Product == "" && id != "" && id != "0" {
			line.Product = "#" + id
		}
		if line.Product != "" || line.Quantity != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// Problem names a line and what is wrong with it, in Indonesian and English.
func Problem(line int, indonesian, english string) error {
	number := strconv.Itoa(line + 1)
	return shared.NewValidationError("", "Baris "+number+": "+indonesian+" / Line "+number+": "+english)
}

// Kinds of documents that a form can name by their number.
const (
	SalesOrder      = "SALES_ORDER"
	PurchaseOrder   = "PURCHASE_ORDER"
	GoodsReceipt    = "GOODS_RECEIPT" // that waits for its invoice, in lists
	WorkOrder       = "WORK_ORDER"
	NonConformance  = "NCR"
	SupplierInvoice = "AP_INVOICE"
	receivedGoods   = "RECEIVED_GOODS"
)

// signs tell documents of several kinds apart in one list.
var signs = map[string]string{SalesOrder: "SO", PurchaseOrder: "PO", GoodsReceipt: "GRN", receivedGoods: "GRN", WorkOrder: "WO", NonConformance: "NCR", SupplierInvoice: "AP"}

func signSet() map[string]bool {
	set := map[string]bool{}
	for _, sign := range signs {
		set[sign] = true
	}
	return set
}

// Document is one of them. Party is whom or what it is about.
type Document struct {
	ID            int64
	Number, Party string
	sign          string // if there are others of another kind
}

// Label is how a document is offered. Its number leads back to it.
func (d Document) Label() string {
	if d.sign != "" {
		return d.Number + separator + d.Party + " [" + d.sign + "]"
	}
	return d.Number + separator + d.Party
}

// Inspectable lists what quality looks at: receipts of goods, billed or not, and work orders.
func (s *Service) Inspectable(ctx context.Context, companyID int64) ([]Document, error) {
	return s.Documents(ctx, companyID, receivedGoods, WorkOrder)
}

// Documents lists those of some kinds that something can still follow, the newest first.
func (s *Service) Documents(ctx context.Context, companyID int64, kinds ...string) ([]Document, error) {
	var documents []Document
	for _, kind := range kinds {
		rows, err := s.queries.LatestDocuments(ctx, sqlc.LatestDocumentsParams{Kind: kind, CompanyID: companyID})
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			document := Document{ID: row.ID, Number: row.Number, Party: row.Party}
			if len(kinds) > 1 {
				document.sign = signs[kind]
			}
			documents = append(documents, document)
		}
	}
	return documents, nil
}

// Document returns the id and the kind of the document that a text names, by its number or its label, and whose it is.
// The first of the kinds that has one counts, unless the label says which. A text that names none, or several that
// differ in capital letters alone, is refused with a message for people.
func (s *Service) Document(ctx context.Context, companyID int64, text string, kinds ...string) (id, party int64, kind string, err error) {
	text = strings.TrimSpace(text)
	shown := shared.CleanText(text, 60)
	for sign := range signSet() {
		if rest, found := strings.CutSuffix(text, " ["+sign+"]"); found {
			text = rest // and only a kind that has this sign
			kinds = slices.DeleteFunc(slices.Clone(kinds), func(kind string) bool { return signs[kind] != sign })
			break
		}
	}
	for _, kind := range kinds {
		for _, number := range slices.Backward(codes(text)) {
			row, err := s.queries.FindDocument(ctx, sqlc.FindDocumentParams{Kind: kind, CompanyID: companyID, Number: number})
			switch {
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				return 0, 0, "", err
			case !row.Exact && row.Alike > 1:
				return 0, 0, "", shared.NewValidationError("", "Beberapa dokumen hanya berbeda huruf besarnya; tulis persis salah satunya: "+shared.CleanText(row.Numbers, 200)+" / Some documents differ only in capital letters; write one of them exactly: "+shared.CleanText(row.Numbers, 200))
			default:
				return row.ID, row.PartyID, kind, nil
			}
		}
	}
	return 0, 0, "", shared.NewValidationError("", "Dokumen "+shown+" tidak ditemukan / There is no document "+shown)
}

// Branches lists the branches of a company by name.
func (s *Service) Branches(ctx context.Context, companyID int64) ([]Option, error) {
	rows, err := s.queries.ListBranchChoices(ctx, companyID)
	options := make([]Option, len(rows))
	for i, row := range rows {
		options[i] = Option(row)
	}
	return options, err
}

// BankAccounts lists the bank accounts through which money of a company can go, in one currency or, without one, in all.
func (s *Service) BankAccounts(ctx context.Context, companyID int64, currency string) ([]sqlc.ActiveBankAccountsRow, error) {
	return s.queries.ActiveBankAccounts(ctx, sqlc.ActiveBankAccountsParams{CompanyID: companyID, Currency: currency})
}
