package orders

import (
	"context"
	"fmt"
	"strings"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// Sold are the units of a product: its base unit, and those that it is sold in or was ordered in.
type Sold struct {
	Base    string
	Further []units.Unit
}

// Units returns them for the products of lines of sales orders, by product.
func (f *Forms) Units(ctx context.Context, companyID int64, salesLines []int64) (map[int64]Sold, error) {
	rows, err := f.pool.Query(ctx, `SELECT p.id,b.code,COALESCE(x.id,0),COALESCE(u.code,''),COALESCE(x.num,1),COALESCE(x.den,1)
		FROM (SELECT DISTINCT l.product_id FROM sales_order_lines l JOIN sales_orders o ON o.id=l.sales_order_id WHERE l.id=ANY($1) AND o.company_id=$2) s JOIN products p ON p.id=s.product_id JOIN units b ON b.id=p.unit_id
		LEFT JOIN product_units x ON x.product_id=p.id AND (x.sells AND x.active OR x.id IN (SELECT written_unit_id FROM sales_order_lines WHERE id=ANY($1) UNION ALL SELECT written_unit_id FROM delivery_order_lines WHERE sales_order_line_id=ANY($1)))
		LEFT JOIN units u ON u.id=x.unit_id ORDER BY p.id,x.num::numeric/x.den,x.id`, salesLines, companyID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	of := map[int64]Sold{}
	for rows.Next() {
		var product int64
		var base string
		var unit units.Unit
		if err := rows.Scan(&product, &base, &unit.ID, &unit.Name, &unit.Num, &unit.Den); err != nil {
			return nil, err
		}
		s := of[product]
		s.Base = base
		if !unit.Base() {
			s.Further = append(s.Further, unit)
		}
		of[product] = s
	}
	return of, rows.Err()
}

// write reads a quantity in the unit that somebody has chosen for a line, by its name; empty is the base unit.
func (s Sold) write(line int, name string, quantity float64) (float64, units.Written, error) {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, s.Base) {
		if len(s.Further) == 0 { // as it was before there were units
			return quantity, units.Written{}, nil
		}
		_, err := units.Unit{}.ToBase(quantity, s.Base)
		return quantity, units.Written{}, atLine(line, err)
	}
	for _, unit := range s.Further {
		if strings.EqualFold(name, unit.Name) {
			base, _, written, err := unit.Write(quantity, 0, s.Base, 2)
			return base, written, atLine(line, err)
		}
	}
	name = shared.CleanText(name, 40)
	return 0, units.Written{}, atLine(line, shared.NewValidationError("", "produk ini tidak dijual per "+name+" / this product is not sold by "+name))
}

func atLine(line int, err error) error {
	if err == nil {
		return nil
	}
	indonesian, english, _ := strings.Cut(shared.UserMessage(err), " / ")
	return shared.NewValidationError("", fmt.Sprintf("Baris %d: %s / Line %d: %s", line, indonesian, line, english))
}

// priced gives what is written the price of the line that it comes from, for its own unit.
func priced(w, from units.Written, basePrice float64) units.Written {
	switch {
	case w.Base():
	case w.ID == from.ID:
		w.Price = from.Price
	default:
		w.Price = w.PriceFrom(from.Unit, fx.Exact(from.Or(0, basePrice).Price), 2).Float64()
	}
	return w
}
