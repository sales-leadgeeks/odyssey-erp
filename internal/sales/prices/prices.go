// Package prices knows what a product costs whom: the price lists of a company, and the one function that quotations,
// orders and the till ask.
package prices

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Where a price comes from, as the lines of documents store it.
const (
	OfCustomer = "CUSTOMER" // the list of the customer
	OfGroup    = "GROUP"    // that of their group
	OfCompany  = "DEFAULT"  // that for everybody
	OfProduct  = "PRODUCT"  // no list, the price of the product
	Typed      = "TYPED"
	OfShop     = "SHOP" // paid in a web shop
)

// Terms are what a price depends on besides the product and its quantity.
type Terms struct {
	CompanyID, CustomerID int64 // no customer is zero, as at the till
	Currency              string
	Day                   time.Time
}

// Basis is where the price of a line comes from. The zero value says that nobody knows.
type Basis struct {
	Source   string   `json:"price_source,omitempty"`
	PeriodID *int64   `json:"-"`
	List     string   `json:"price_list,omitempty"`
	Listed   *float64 `json:"price_listed,omitempty"` // the price that held when somebody typed another
	Reason   string   `json:"price_reason,omitempty"`
}

// Stored reads it from the columns of a line.
func Stored(source string, period pgtype.Int8, list string, listed pgtype.Numeric, reason string) Basis {
	b := Basis{Source: source, List: list, Reason: reason}
	if period.Valid {
		b.PeriodID = &period.Int64
	}
	if listed.Valid {
		n, _ := listed.Float64Value()
		b.Listed = &n.Float64
	}
	return b
}

// OfList says whether a price list has it.
func (b Basis) OfList() bool { return b.PeriodID != nil && b.Source != Typed }

// Name says where the price comes from, "Indonesian / English".
func (b Basis) Name() string {
	switch b.Source {
	case OfCustomer:
		return "Daftar harga pelanggan / Price list of the customer"
	case OfGroup:
		return "Daftar harga kelompok pelanggan / Price list of the customer group"
	case OfCompany:
		return "Daftar harga umum / General price list"
	case OfProduct:
		return "Harga produk / Price of the product"
	case Typed:
		return "Diketik / Typed"
	case OfShop:
		return "Harga di toko / Price in the shop"
	}
	return ""
}

// Held is the price that holds. Without one, Price is zero.
type Held struct {
	Price float64 // for one of the unit that was asked about
	Basis
}

// Asked is a product with its quantity, and the unit that it is sold in: Quantity of that, which are Pieces of the base unit.
type Asked struct {
	ProductID        int64
	Unit             units.Unit
	Quantity, Pieces float64
}

// Find is the one function that decides prices. For each product with its quantity it goes through the list of the
// customer, that of their group and the one for everybody, and takes the first that is in the currency, valid on the day
// and has the product from that quantity on. Of several validities of a list the one that began last counts, and of its
// lines the one with the highest quantity that is reached. Without any it is the price of the product, if the currency is
// that of the company. No currency is converted.
//
// For a further unit each list is looked at for its price first. Without one it is the price that the list, or the product,
// has for so many pieces, times the factor and rounded: that is what stands on the document. If it rounds to nothing there is
// no price: that of the product would be another than the list says.
func Find(ctx context.Context, db sqlc.DBTX, t Terms, asked []Asked) ([]Held, error) {
	n := len(asked)
	products, unitIDs, nums, dens, quantities, pieces := make([]int64, n), make([]int64, n), make([]int64, n), make([]int64, n), make([]float64, n), make([]float64, n)
	for i, a := range asked {
		products[i], unitIDs[i], quantities[i], pieces[i], nums[i], dens[i] = a.ProductID, a.Unit.ID, a.Quantity, a.Pieces, 1, 1
		if !a.Unit.Base() {
			nums[i], dens[i] = a.Unit.Num, a.Unit.Den
		}
	}
	rows, err := db.Query(ctx, `WITH lists AS (
			SELECT l.id,l.name,x.source,x.place FROM (
				SELECT price_list_id AS id,'CUSTOMER' AS source,1 AS place FROM customers WHERE id=$2 AND company_id=$1
				UNION ALL SELECT g.price_list_id,'GROUP',2 FROM customers c JOIN customer_groups g ON g.id=c.customer_group_id AND g.company_id=c.company_id WHERE c.id=$2 AND c.company_id=$1
				UNION ALL SELECT id,'DEFAULT',3 FROM price_lists WHERE company_id=$1 AND is_default) x
			JOIN price_lists l ON l.id=x.id AND l.company_id=$1 AND l.currency=UPPER($3)
		), valid AS MATERIALIZED ( -- once, not for each product

			SELECT DISTINCT ON (l.place) l.source,l.place,l.name,p.id FROM lists l JOIN price_list_periods p ON p.price_list_id=l.id AND p.company_id=$1
			WHERE p.released_at IS NOT NULL AND p.valid_from<=$4 AND (p.valid_to IS NULL OR p.valid_to>=$4) ORDER BY l.place,p.valid_from DESC,p.released_at DESC,p.id DESC
		)
		SELECT COALESCE(x.price,b.price,0)::float8,CASE WHEN x.price IS NOT NULL THEN x.source WHEN b.price IS NOT NULL THEN 'PRODUCT' ELSE '' END,CASE WHEN x.price IS NOT NULL THEN x.id END,COALESCE(x.name,'')
		FROM UNNEST($5::bigint[],$6::float8[],$7::float8[],$8::bigint[],$9::numeric[],$10::numeric[]) WITH ORDINALITY a(product,quantity,pieces,unit,num,den,n)
		LEFT JOIN LATERAL (SELECT CASE WHEN l.product_unit_id IS NULL THEN NULLIF(ROUND(l.price*a.num/a.den,2),0) ELSE l.price END AS price,v.source,v.id,v.name FROM valid v JOIN price_list_lines l ON l.period_id=v.id AND l.company_id=$1
			WHERE l.product_id=a.product AND (l.product_unit_id IS NULL AND l.min_quantity<=a.pieces::numeric OR l.product_unit_id=a.unit AND l.min_quantity<=a.quantity::numeric) ORDER BY v.place,l.product_unit_id IS NULL,l.min_quantity DESC LIMIT 1) x ON TRUE
		LEFT JOIN LATERAL (SELECT NULLIF(ROUND(p.price*a.num/a.den,2),0) AS price FROM products p JOIN companies c ON c.id=$1 WHERE p.id=a.product AND p.price>0 AND c.base_currency=UPPER($3) AND (p.company_id=$1 OR p.company_id IS NULL)) b ON x.id IS NULL
		ORDER BY a.n`, t.CompanyID, t.CustomerID, t.Currency, t.Day.Format(time.DateOnly), products, quantities, pieces, unitIDs, nums, dens)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (h Held, err error) {
		return h, row.Scan(&h.Price, &h.Source, &h.PeriodID, &h.List)
	})
}

// Line is a line of a quotation or an order whose price is to be settled.
type Line struct {
	ProductID       int64
	Quantity, Price float64
	Discount        float64 // in per cent
	Unit            string  // by its name. A line that a document has already has it in Of as well, and is Known.
	Of              units.Unit
	Known           bool
	Auto            bool // the price was left out
	Agreed          bool // of a line before: a quotation has promised it, whatever the day
	Basis                // in: the reason; out: where the price comes from
	Base            Base // out
}

// Base is a line in the base unit of the product, as documents store it beside what was written.
type Base struct {
	Unit            string
	Quantity, Price float64
	Written         units.Written
}

// Before is the document as it was, or the quotation that it is made from.
type Before struct {
	Currency string
	Day      time.Time
	Lines    []Line
}

// Found says whether the program has found the price, so that it is found anew when what it depends on changes.
func (b Basis) Found() bool {
	return b.Source == OfCustomer || b.Source == OfGroup || b.Source == OfCompany || b.Source == OfProduct
}

func same(a, b float64) bool { return math.Abs(a-b) < 0.005 }

// SameDay compares two days.
func SameDay(a, b time.Time) bool { return a.Format(time.DateOnly) == b.Format(time.DateOnly) }

// sold are the units of a product.
type sold struct {
	base    string
	further []units.Unit
	offered []bool // whether each of them is sold in now
}

func unitsOf(ctx context.Context, db sqlc.DBTX, companyID int64, products []int64) (map[int64]sold, error) {
	rows, err := db.Query(ctx, `SELECT p.id,b.code,COALESCE(x.id,0),COALESCE(u.code,''),COALESCE(x.num,1),COALESCE(x.den,1),COALESCE(x.sells AND x.active,FALSE)
		FROM products p JOIN units b ON b.id=p.unit_id LEFT JOIN product_units x ON x.product_id=p.id LEFT JOIN units u ON u.id=x.unit_id
		WHERE p.id=ANY($1) AND (p.company_id=$2 OR p.company_id IS NULL) ORDER BY p.id,x.num::numeric/x.den,x.id`, products, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	of := map[int64]sold{}
	for rows.Next() {
		var product int64
		var base string
		var unit units.Unit
		var offered bool
		if err := rows.Scan(&product, &base, &unit.ID, &unit.Name, &unit.Num, &unit.Den, &offered); err != nil {
			return nil, err
		}
		s := of[product]
		s.base = base
		if !unit.Base() {
			s.further, s.offered = append(s.further, unit), append(s.offered, offered)
		}
		of[product] = s
	}
	return of, rows.Err()
}

// name finds the unit of a line. One that the document has had stays, also if the product is not sold in it any more, or
// if it is a word that somebody typed when nobody looked at it.
func (l *Line) name(of sold, before []Line) error {
	if l.Known || of.base == "" { // without a product somebody else says that it is unknown
		return nil
	}
	l.Unit = strings.TrimSpace(l.Unit)
	if l.Unit == "" || strings.EqualFold(l.Unit, of.base) {
		l.Unit = of.base
		return nil
	}
	had := func(unit int64) bool {
		return slices.ContainsFunc(before, func(b Line) bool {
			return b.ProductID == l.ProductID && b.Of.ID == unit && strings.EqualFold(b.Unit, l.Unit)
		})
	}
	for i, unit := range of.further {
		if strings.EqualFold(unit.Name, l.Unit) && (of.offered[i] || had(unit.ID)) {
			l.Of, l.Unit = unit, unit.Name
			return nil
		}
	}
	if had(0) {
		return nil
	}
	names := []string{of.base}
	for i, unit := range of.further {
		if of.offered[i] {
			names = append(names, unit.Name)
		}
	}
	list, asked := strings.Join(names, ", "), shared.CleanText(l.Unit, 40)
	return shared.NewValidationError("", "produk ini dijual per "+list+", bukan "+asked+" / this product is sold by "+list+", not "+asked)
}

func hundredths(n float64) float64 { return math.Round(n*100) / 100 }

// Settle gives every line the price that holds, or keeps the one that somebody typed if they may, with a reason where a
// list has another. A discount is another price, too. What a line had before stays while its product, quantity and
// discount are the same. If the day of the document is another one, that is so only for what somebody typed and what was
// quoted: otherwise a price could be had from the day on which it is lowest.
//
// Quantities and prices are those of the unit that the line is written in. Base has them in the base unit.
func Settle(ctx context.Context, db sqlc.DBTX, t Terms, may bool, before Before, lines []Line) error {
	products := make([]int64, len(lines))
	for i, l := range lines {
		products[i] = l.ProductID
	}
	of, err := unitsOf(ctx, db, t.CompanyID, products)
	if err != nil {
		return err
	}
	asked := make([]Asked, len(lines))
	for i := range lines {
		l := &lines[i]
		err := l.name(of[l.ProductID], before.Lines)
		if err == nil {
			l.Base.Quantity, err = l.Of.ToBase(l.Quantity, of[l.ProductID].base)
		}
		if err != nil {
			indonesian, english, _ := strings.Cut(shared.UserMessage(err), " / ")
			return problem(i, indonesian, english)
		}
		asked[i] = Asked{ProductID: l.ProductID, Unit: l.Of, Quantity: l.Quantity, Pieces: l.Base.Quantity}
		// As they are stored, so that the total is that of the line.
		l.Price, l.Discount = hundredths(l.Price), hundredths(l.Discount)
	}
	if err := settle(ctx, db, t, may, before, lines, asked); err != nil {
		return err
	}
	for i := range lines {
		l := &lines[i]
		quantity, price, written, err := l.Of.Write(l.Quantity, l.Price, of[l.ProductID].base, 2)
		if err != nil {
			indonesian, english, _ := strings.Cut(shared.UserMessage(err), " / ")
			return problem(i, indonesian, english)
		}
		l.Base = Base{Unit: l.Unit, Quantity: quantity, Price: price, Written: written}
		if !l.Of.Base() {
			l.Base.Unit = of[l.ProductID].base
		}
	}
	return nil
}

func settle(ctx context.Context, db sqlc.DBTX, t Terms, may bool, before Before, lines []Line, asked []Asked) error {
	held, err := Find(ctx, db, t, asked)
	if err != nil {
		return err
	}
	if !strings.EqualFold(before.Currency, t.Currency) {
		before.Lines = nil
	}
	sameDay := SameDay(before.Day, t.Day)
	used := make([]bool, len(before.Lines))
	take := func(fits func(b Line) bool) *Line {
		for i, b := range before.Lines {
			if !used[i] && fits(b) {
				used[i] = true
				return &before.Lines[i]
			}
		}
		return nil
	}
	for i := range lines {
		l, h := &lines[i], held[i]
		reason := strings.TrimSpace(l.Reason)
		old := take(func(b Line) bool {
			return b.ProductID == l.ProductID && b.Of.ID == l.Of.ID && b.Quantity == l.Quantity && (l.Auto || same(b.Price, l.Price)) && same(b.Discount, l.Discount) &&
				(reason == "" || reason == b.Reason) && (sameDay || b.Agreed || !b.Found())
		})
		if old != nil {
			l.Price, l.Discount, l.Basis = old.Price, old.Discount, old.Basis
			continue
		}
		// A form sends back the price that it has shown. Nobody has typed it.
		if !l.Auto && reason == "" && l.Discount == 0 && (!may || h.OfList()) {
			l.Auto = take(func(b Line) bool {
				return b.ProductID == l.ProductID && b.Of.ID == l.Of.ID && b.Found() && same(b.Price, l.Price)
			}) != nil
		}
		if l.Auto {
			if h.Source == "" {
				return problem(i, fmt.Sprintf("tidak ada harga dalam %s; isi harganya", t.Currency), fmt.Sprintf("there is no price in %s; enter it", t.Currency))
			}
			l.Price = h.Price
		}
		if h.Source != "" && same(l.Price, h.Price) && l.Discount == 0 {
			l.Price, l.Basis = h.Price, h.Basis
			continue
		}
		if !may {
			if h.Source == "" {
				return problem(i, fmt.Sprintf("tidak ada harga dalam %s, dan Anda tidak boleh menentukannya", t.Currency), fmt.Sprintf("there is no price in %s, and you may not set one", t.Currency))
			}
			amount := fmt.Sprintf("%s %.2f", t.Currency, h.Price)
			return problem(i, "harganya "+amount+" tanpa diskon; Anda tidak boleh mengubahnya", "the price is "+amount+" without a discount; you may not change it")
		}
		if h.OfList() && reason == "" {
			return problem(i, fmt.Sprintf("daftar harga %s menyebut %.2f; tuliskan alasan harga lain atau diskon", h.List, h.Price), fmt.Sprintf("price list %s has %.2f; say why another price or a discount", h.List, h.Price))
		}
		if len([]rune(reason)) > 500 {
			return problem(i, "alasannya terlalu panjang", "the reason is too long")
		}
		l.Basis = Basis{Source: Typed, PeriodID: h.PeriodID, List: h.List, Reason: reason}
		if h.Source != "" {
			l.Listed = &h.Price
		}
	}
	return nil
}

func problem(line int, indonesian, english string) error {
	return shared.NewValidationError("", fmt.Sprintf("Baris %d: %s / Line %d: %s", line+1, indonesian, line+1, english))
}
