// Package prices knows what a product costs whom: the price lists of a company, and the one function that quotations,
// orders and the till ask.
package prices

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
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
	Price float64
	Basis
}

// Find is the one function that decides prices. For each product with its quantity it goes through the list of the
// customer, that of their group and the one for everybody, and takes the first that is in the currency, valid on the day
// and has the product from that quantity on. Of several validities of a list the one that began last counts, and of its
// lines the one with the highest quantity that is reached. Without any it is the price of the product, if the currency is
// that of the company. Nothing is converted.
func Find(ctx context.Context, db sqlc.DBTX, t Terms, products []int64, quantities []float64) ([]Held, error) {
	rows, err := db.Query(ctx, `WITH lists AS (
			SELECT l.id,l.name,x.source,x.place FROM (
				SELECT price_list_id AS id,'CUSTOMER' AS source,1 AS place FROM customers WHERE id=$2 AND company_id=$1
				UNION ALL SELECT g.price_list_id,'GROUP',2 FROM customers c JOIN customer_groups g ON g.id=c.customer_group_id AND g.company_id=c.company_id WHERE c.id=$2 AND c.company_id=$1
				UNION ALL SELECT id,'DEFAULT',3 FROM price_lists WHERE company_id=$1 AND is_default) x
			JOIN price_lists l ON l.id=x.id AND l.company_id=$1 AND l.currency=UPPER($3)
		), valid AS (
			SELECT DISTINCT ON (l.place) l.source,l.place,l.name,p.id FROM lists l JOIN price_list_periods p ON p.price_list_id=l.id AND p.company_id=$1
			WHERE p.released_at IS NOT NULL AND p.valid_from<=$4 AND (p.valid_to IS NULL OR p.valid_to>=$4) ORDER BY l.place,p.valid_from DESC,p.released_at DESC,p.id DESC
		)
		SELECT COALESCE(x.price,b.price,0)::float8,CASE WHEN x.price IS NOT NULL THEN x.source WHEN b.price IS NOT NULL THEN 'PRODUCT' ELSE '' END,x.id,COALESCE(x.name,'')
		FROM UNNEST($5::bigint[],$6::float8[]) WITH ORDINALITY a(product,quantity,n)
		LEFT JOIN LATERAL (SELECT l.price,v.source,v.id,v.name FROM valid v JOIN price_list_lines l ON l.period_id=v.id AND l.company_id=$1
			WHERE l.product_id=a.product AND l.min_quantity<=a.quantity::numeric ORDER BY v.place,l.min_quantity DESC LIMIT 1) x ON TRUE
		LEFT JOIN LATERAL (SELECT p.price FROM products p JOIN companies c ON c.id=$1 WHERE p.id=a.product AND p.price>0 AND c.base_currency=UPPER($3) AND (p.company_id=$1 OR p.company_id IS NULL)) b ON TRUE
		ORDER BY a.n`, t.CompanyID, t.CustomerID, t.Currency, t.Day.Format(time.DateOnly), products, quantities)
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
	Auto            bool    // the price was left out
	Basis                   // in: the reason; out: where the price comes from
}

func same(a, b float64) bool { return math.Abs(a-b) < 0.005 }

// Settle gives every line the price that holds, or keeps the one that somebody typed if they may, with a reason where a
// list has another. A discount is another price, too. before are the lines that the document or its quotation had: what
// is not changed stays as it is, whatever holds today.
func Settle(ctx context.Context, db sqlc.DBTX, t Terms, may bool, before, lines []Line) error {
	products, quantities := make([]int64, len(lines)), make([]float64, len(lines))
	for i, l := range lines {
		products[i], quantities[i] = l.ProductID, l.Quantity
	}
	held, err := Find(ctx, db, t, products, quantities)
	if err != nil {
		return err
	}
	used := make([]bool, len(before))
	stays := func(l Line) *Line {
		for i, b := range before {
			if !used[i] && b.ProductID == l.ProductID && math.Abs(b.Quantity-l.Quantity) < 0.00005 && (l.Auto || same(b.Price, l.Price)) && same(b.Discount, l.Discount) {
				used[i] = true
				return &before[i]
			}
		}
		return nil
	}
	for i := range lines {
		l, h := &lines[i], held[i]
		reason := strings.TrimSpace(l.Reason)
		if old := stays(*l); old != nil && (reason == "" || reason == old.Reason) {
			l.Price, l.Basis = old.Price, old.Basis
			continue
		}
		if l.Auto {
			if h.Source == "" {
				return problem(i, fmt.Sprintf("tidak ada harga dalam %s; isi harganya", t.Currency), fmt.Sprintf("there is no price in %s; enter it", t.Currency))
			}
			l.Price = h.Price
		}
		if h.Source != "" && same(l.Price, h.Price) && l.Discount == 0 {
			l.Basis = h.Basis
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
