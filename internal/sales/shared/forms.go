package shared

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/sales/prices"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// AsProduct is the tax of a line that has that of its product.
const AsProduct = "product"

// Forms offers the records of a company to the forms of quotations and orders, and understands what comes
// back. The zero value offers nothing.
type Forms struct {
	Choices *choices.Service
	// Lists says that the prices that are left out come from the price lists, when the document is saved.
	Lists bool
}

// FormLine is a line of a quotation or an order as somebody typed it, so that a form with a mistake comes
// back as it was.
type FormLine struct {
	Product, Warehouse, Quantity, Price, Discount, Tax, Note, Description string
	// Unit is what somebody typed, where products have more than one. Otherwise nobody sees it, and it is what the document
	// has for UnitOf, a product that may be sold in another unit since.
	Unit, UnitOf string
	// Reason is why somebody typed another price. From says where that of a stored line came from, and Held what it was.
	Reason, From, Held string
}

// Line is a line that has been understood.
type Line struct {
	ProductID, WarehouseID         int64
	Unit                           string
	Quantity, Price, Discount, Tax float64
	Note, Description              *string
	Number                         int
	Auto                           bool // the price is that of the lists
	Reason                         string
}

// TaxRate is a rate to choose from.
type TaxRate struct{ Rate, Names string }

// Typed returns what was typed into the fields of a form.
func Typed(form url.Values) map[string]string {
	values := map[string]string{}
	for name := range form {
		values[name] = strings.TrimSpace(form.Get(name))
	}
	return values
}

// Named says whether the lines of a form name their products, as the pages do. Programs may send the
// numbers of rows in product_id.
func Named(form url.Values) bool { return form.Has("lines") }

// FormLines reads the lines of a form. Those without anything in them are left out.
func FormLines(form url.Values) []FormLine {
	at := func(name string, i int) string { return At(form[name], i) }
	var lines []FormLine
	for i := range form["product"] {
		line := FormLine{Product: at("product", i), Warehouse: at("fulfillment_warehouse_id", i), Quantity: at("quantity", i), Price: at("unit_price", i),
			Discount: at("discount_percent", i), Tax: at("tax_percent", i), Note: at("line_note", i), Description: at("line_description", i), Unit: at("unit", i), UnitOf: at("unit_of", i), Reason: at("price_reason", i)}
		if line.Product != "" || line.Quantity != "" || line.Price != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// Data is what the form of a quotation or an order offers, with what it shows.
func (f Forms) Data(ctx context.Context, companyID int64, values map[string]string, lines []FormLine) (map[string]any, error) {
	blank := FormLine{Tax: AsProduct}
	data := map[string]any{"Form": values, "Lines": lines, "Blank": blank, "Lists": f.Lists}
	if f.Choices == nil {
		return data, nil
	}
	products, err := f.Choices.Products(ctx, companyID)
	customers, err2 := f.Choices.Customers(ctx, companyID)
	warehouses, err3 := f.Choices.Warehouses(ctx, companyID)
	taxes, err4 := f.Choices.Taxes(ctx)
	base, err5 := f.Choices.BaseCurrency(ctx, companyID)
	if len(warehouses) == 1 {
		blank.Warehouse = strconv.FormatInt(warehouses[0].ID, 10)
	}
	if len(lines) == 0 {
		lines = []FormLine{blank}
	}
	if values["currency"] == "" {
		values["currency"] = base
	}
	data["Units"] = []string(nil)
	if used := unitsOf(lines); f.Lists {
		data["Units"] = choices.UnitNames(products, choices.Selling, used...)
	}
	data["Lines"], data["Blank"], data["Products"], data["Customers"], data["Warehouses"], data["Rates"], data["Base"] = lines, blank, products, customers, warehouses, rates(taxes), base
	return data, errors.Join(err, err2, err3, err4, err5)
}

// unitsOf are the units that lines name themselves: those that a product had before are no reason to ask for one.
func unitsOf(lines []FormLine) (names []string) {
	for _, line := range lines {
		if line.UnitOf == "" {
			names = append(names, line.Unit)
		}
	}
	return names
}

// FromBasis shows where the price of a stored line came from. That of a list is not proposed as if somebody had typed it:
// it is another one for another quantity.
func FromBasis(line *FormLine, b prices.Basis) {
	line.From, line.Reason = b.Name(), b.Reason
	if b.List != "" && b.Source != prices.Typed {
		line.From += ": " + b.List
	}
	if b.OfList() {
		line.Held, line.Price = line.Price, ""
	}
}

// At returns a value of a form that need not be there.
func At(values []string, i int) string {
	if i < len(values) {
		return strings.TrimSpace(values[i])
	}
	return ""
}

// rates lists every rate once, with the names that it has.
func rates(taxes []choices.Tax) []TaxRate {
	var list []TaxRate
	for _, tax := range taxes {
		rate := Plain(tax.Rate)
		if i := slices.IndexFunc(list, func(t TaxRate) bool { return t.Rate == rate }); i >= 0 {
			list[i].Names += ", " + tax.Name
		} else {
			list = append(list, TaxRate{Rate: rate, Names: tax.Name})
		}
	}
	return list
}

// Plain writes a number as short as it is: 11 for 11.00.
func Plain(text string) string {
	if n, err := appshared.ParseAmount(text); err == nil {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return text
}

// Number writes a stored number for a form.
func Number(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }

// Understand looks up the products of lines and reads their numbers. A price that is left out is that of
// the product, in the currency of the company. Products that are not sold any more are refused, except
// those of the document as it was before.
func (f Forms) Understand(ctx context.Context, companyID int64, currency string, lines []FormLine, warehouses bool, before ...int64) ([]Line, error) {
	if len(lines) == 0 || f.Choices == nil {
		return nil, appshared.NewValidationError("", "Isi paling sedikit satu baris / Fill in at least one line")
	}
	names := make([]string, len(lines))
	for i, line := range lines {
		names[i] = line.Product
	}
	found, err := f.Choices.Find(ctx, companyID, names)
	if err != nil {
		return nil, err
	}
	taxes, err := f.Choices.Taxes(ctx)
	if err != nil {
		return nil, err
	}
	base, err := f.Choices.BaseCurrency(ctx, companyID)
	if err != nil {
		return nil, err
	}
	understood := make([]Line, 0, len(lines))
	for i, line := range lines {
		product, ok := found[line.Product]
		switch {
		case !ok:
			return nil, choices.Problem(i, fmt.Sprintf("produk %q tidak ditemukan", line.Product), fmt.Sprintf("there is no product %q", line.Product))
		case product.Inactive && !slices.Contains(before, product.ID):
			return nil, choices.Problem(i, fmt.Sprintf("produk %s tidak dijual lagi", product.SKU), fmt.Sprintf("product %s is not sold any more", product.SKU))
		}
		l := Line{ProductID: product.ID, Unit: product.Unit, Number: i + 1, Note: text(line.Note), Description: text(line.Description)}
		if line.Unit != "" && (line.UnitOf == line.Product || line.UnitOf == "" && f.Lists) {
			l.Unit = line.Unit
		}
		if l.WarehouseID, err = strconv.ParseInt(line.Warehouse, 10, 64); warehouses && (err != nil || l.WarehouseID <= 0) {
			return nil, choices.Problem(i, "pilih gudangnya", "choose the warehouse")
		}
		read := func(typed, indonesian, english string, parse func(string) (float64, error), limit float64) (float64, error) {
			n, err := parse(typed)
			if err != nil {
				id, en, _ := strings.Cut(appshared.UserSafeMessage(err), " / ")
				return 0, choices.Problem(i, indonesian+": "+id, english+": "+en)
			}
			if n < 0 || n > limit {
				return 0, choices.Problem(i, fmt.Sprintf("%s antara 0 dan %s", indonesian, Number(limit)), fmt.Sprintf("the %s is between 0 and %s", english, Number(limit)))
			}
			return n, nil
		}
		if l.Quantity, err = read(line.Quantity, "jumlah", "quantity", appshared.ParseOptionalAmount, MaxQuantity); err != nil {
			return nil, err
		}
		if l.Quantity == 0 {
			return nil, choices.Problem(i, "isi jumlah di atas nol", "enter a quantity above zero")
		}
		if l.Price, err = read(line.Price, "harga", "price", appshared.ParseOptionalMoney, MaxAmount); err != nil {
			return nil, err
		}
		l.Auto, l.Reason = f.Lists && line.Price == "", line.Reason
		if line.Price == "" && !l.Auto {
			if !strings.EqualFold(currency, base) {
				return nil, choices.Problem(i, "isi harganya; harga produk dalam "+base, "enter the price; prices of products are in "+base)
			}
			if l.Price, _ = appshared.ParseAmount(product.Price); l.Price == 0 {
				return nil, choices.Problem(i, fmt.Sprintf("isi harganya; produk %s tidak mempunyai harga", product.SKU), fmt.Sprintf("enter the price; product %s has none", product.SKU))
			}
		}
		if l.Discount, err = read(line.Discount, "diskon", "discount", appshared.ParseOptionalAmount, 100); err != nil {
			return nil, err
		}
		rate := line.Tax
		if rate == AsProduct {
			rate = "0"
			if j := slices.IndexFunc(taxes, func(tax choices.Tax) bool { return tax.ID == product.TaxID }); j >= 0 {
				rate = Plain(taxes[j].Rate)
			}
		}
		if l.Tax, err = read(rate, "pajak", "tax", appshared.ParseOptionalAmount, 100); err != nil {
			return nil, err
		}
		understood = append(understood, l)
	}
	return understood, nil
}

func text(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
