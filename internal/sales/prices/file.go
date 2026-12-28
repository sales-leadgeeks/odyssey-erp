package prices

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// mostPrices is how many rows a file can have.
const mostPrices = 20000

func fileColumns() []importfile.Column {
	return []importfile.Column{
		{Key: "product", Indonesian: "Kode produk", English: "Product code", Also: []string{"SKU", "Kode", "Code"}, Needed: true, Example: "PRD-001"},
		{Key: "unit", Indonesian: "Satuan", English: "Unit", Also: []string{"UOM"}, Example: "PCS", Help: "Kosong: satuan dasar produk / Empty: the base unit of the product"},
		{Key: "from", Indonesian: "Mulai jumlah", English: "From quantity", Kind: importfile.Quantity, Digits: 10, Example: "10", Help: "Kosong: berapa pun jumlahnya / Empty: whatever the quantity"},
		{Key: "price", Indonesian: "Harga", English: "Price", Kind: importfile.Money, Needed: true, Example: "125000", Help: "Tanpa PPN, untuk satu satuan / Without VAT, for one unit"},
	}
}

// Fill writes the prices of a file into a draft, over those that are there for the same product, unit and quantity; with
// instead, all others go. If a row is wrong nothing is written, and the table says what.
func (s *Lists) Fill(ctx context.Context, companyID, actorID, list, id int64, name string, content []byte, instead bool) (table importfile.Table, err error) {
	select {
	case s.reading <- struct{}{}:
		defer func() { <-s.reading }()
	case <-time.After(3 * time.Second):
		return table, said("Berkas lain sedang dibaca; coba lagi sebentar lagi", "Another file is being read; try again in a moment")
	}
	soon, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if table, err = importfile.Read(soon, content, fileColumns(), mostPrices); err != nil {
		return table, err
	}
	products, further, err := s.codes(ctx, companyID)
	if err != nil {
		return table, err
	}
	ids, in, quantities, prices := make([]int64, len(table.Rows)), make([]int64, len(table.Rows)), make([]string, len(table.Rows)), make([]string, len(table.Rows))
	type step struct {
		product, unit int64
		quantity      string
	}
	seen := map[step]int{}
	for i := range table.Rows {
		row := &table.Rows[i]
		code := table.Get(*row, "product")
		quantities[i], prices[i] = importfile.Plain(table.Get(*row, "from")), table.Get(*row, "price")
		if quantities[i] == "" {
			quantities[i] = "0"
		}
		if len(row.Problems) > 0 {
			continue
		}
		product := products[code]
		ids[i] = product.id
		name, known := table.Get(*row, "unit"), true
		if name != "" && !strings.EqualFold(name, product.unit) {
			in[i], known = further[ofProduct{ids[i], strings.ToLower(name)}]
		}
		switch {
		case code == "":
			row.Refuse("Isi kode produk", "Enter the product code")
		case ids[i] == 0:
			row.Refuse("Produk "+code+" tidak ditemukan atau tidak dijual lagi", "There is no product "+code+", or it is not sold any more")
		case !known:
			row.Refuse("Produk "+code+" tidak dijual per "+shared.CleanText(name, 40), "Product "+code+" is not sold by "+shared.CleanText(name, 40))
		case strings.Trim(prices[i], "0.") == "":
			row.Refuse("Isi harga di atas nol", "Enter a price above zero")
		case seen[step{ids[i], in[i], quantities[i]}] != 0:
			row.Refuse("Produk dan jumlah ini sudah ada di berkas", "This product and quantity are in the file already")
		}
		seen[step{ids[i], in[i], quantities[i]}] = row.Line
	}
	if len(table.Rows) == 0 {
		return table, said("Tidak ada harga di berkas ini", "There are no prices in this file")
	}
	if table.Wrong() > 0 {
		return table, nil
	}
	return table, s.inPeriod(ctx, companyID, list, id, true, func(tx pgx.Tx, _ Period) error {
		var removed int64
		if instead {
			gone, err := tx.Exec(ctx, `DELETE FROM price_list_lines WHERE period_id=$1 AND company_id=$2`, id, companyID)
			if err != nil {
				return err
			}
			removed = gone.RowsAffected()
		}
		if _, err := tx.Exec(ctx, `INSERT INTO price_list_lines(company_id,period_id,product_id,min_quantity,price,product_unit_id) SELECT $1,$2,x.product,x.quantity::numeric,x.price::numeric,NULLIF(x.unit,0) FROM UNNEST($3::bigint[],$4::text[],$5::text[],$6::bigint[]) x(product,quantity,price,unit)
			ON CONFLICT ON CONSTRAINT price_list_lines_once DO UPDATE SET price=EXCLUDED.price`, companyID, id, ids, quantities, prices, in); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.filled_from_file", "price_list", list, map[string]any{"validity_id": id, "file": name, "prices": len(ids), "removed_before": removed})
	})
}

// coded is a product that a company sells, with its base unit; ofProduct is a further unit of one, in small letters.
type coded struct {
	id   int64
	unit string
}
type ofProduct struct {
	product int64
	unit    string
}

// codes are the products that a company sells by code, and the units that they are sold in. If one of its own has the code of
// a shared one, it is its own.
func (s *Lists) codes(ctx context.Context, companyID int64) (map[string]coded, map[ofProduct]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.id,p.sku,u.code FROM products p JOIN units u ON u.id=p.unit_id WHERE p.is_active AND p.deleted_at IS NULL AND (p.company_id=$1 OR p.company_id IS NULL) ORDER BY p.company_id NULLS FIRST,p.id`, companyID)
	if err != nil {
		return nil, nil, err
	}
	codes, further := map[string]coded{}, map[ofProduct]int64{}
	var id, unit int64
	var sku, name string
	if _, err = pgx.ForEachRow(rows, []any{&id, &sku, &name}, func() error {
		codes[sku] = coded{id, name}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if rows, err = s.pool.Query(ctx, `SELECT x.product_id,x.id,u.code FROM product_units x JOIN units u ON u.id=x.unit_id JOIN products p ON p.id=x.product_id WHERE x.sells AND x.active AND (p.company_id=$1 OR p.company_id IS NULL)`, companyID); err != nil {
		return nil, nil, err
	}
	_, err = pgx.ForEachRow(rows, []any{&id, &unit, &name}, func() error {
		further[ofProduct{id, strings.ToLower(name)}] = unit
		return nil
	})
	return codes, further, err
}

// problems are the reasons for which a file was refused, with their rows, as many as a page can show.
func problems(table importfile.Table, err error) (list []string) {
	if list = importfile.Problems(err); list != nil || err != nil {
		return list
	}
	for _, row := range table.Rows {
		for _, problem := range row.Problems {
			indonesian, english, _ := strings.Cut(problem, " / ")
			if list = append(list, rowSays(row.Line, indonesian, english)); len(list) == PageSize {
				return list
			}
		}
	}
	return list
}

func rowSays(line int, indonesian, english string) string {
	return fmt.Sprintf("Baris %d: %s / Row %d: %s", line, indonesian, line, english)
}
