package prices

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/importfile"
)

// mostPrices is how many rows a file can have.
const mostPrices = 20000

func fileColumns() []importfile.Column {
	return []importfile.Column{
		{Key: "product", Indonesian: "Kode produk", English: "Product code", Also: []string{"SKU", "Kode", "Code"}, Needed: true, Example: "PRD-001"},
		{Key: "from", Indonesian: "Mulai jumlah", English: "From quantity", Kind: importfile.Quantity, Digits: 10, Example: "10", Help: "Kosong: berapa pun jumlahnya / Empty: whatever the quantity"},
		{Key: "price", Indonesian: "Harga", English: "Price", Kind: importfile.Money, Needed: true, Example: "125000", Help: "Tanpa PPN, untuk satu satuan / Without VAT, for one unit"},
	}
}

// Fill writes the prices of a file into a draft, over those that are there for the same product and quantity; with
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
	products, err := s.codes(ctx, companyID)
	if err != nil {
		return table, err
	}
	ids, quantities, prices := make([]int64, len(table.Rows)), make([]string, len(table.Rows)), make([]string, len(table.Rows))
	type step struct {
		product  int64
		quantity string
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
		switch ids[i] = products[code]; {
		case code == "":
			row.Refuse("Isi kode produk", "Enter the product code")
		case ids[i] == 0:
			row.Refuse("Produk "+code+" tidak ditemukan atau tidak dijual lagi", "There is no product "+code+", or it is not sold any more")
		case strings.Trim(prices[i], "0.") == "":
			row.Refuse("Isi harga di atas nol", "Enter a price above zero")
		case seen[step{ids[i], quantities[i]}] != 0:
			row.Refuse("Produk dan jumlah ini sudah ada di berkas", "This product and quantity are in the file already")
		}
		seen[step{ids[i], quantities[i]}] = row.Line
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
		if _, err := tx.Exec(ctx, `INSERT INTO price_list_lines(company_id,period_id,product_id,min_quantity,price) SELECT $1,$2,x.product,x.quantity::numeric,x.price::numeric FROM UNNEST($3::bigint[],$4::text[],$5::text[]) x(product,quantity,price)
			ON CONFLICT ON CONSTRAINT price_list_lines_once DO UPDATE SET price=EXCLUDED.price`, companyID, id, ids, quantities, prices); err != nil {
			return err
		}
		return audit(ctx, tx, companyID, actorID, "price_list.filled_from_file", "price_list", list, map[string]any{"validity_id": id, "file": name, "prices": len(ids), "removed_before": removed})
	})
}

// codes are the products that a company sells by code. If one of its own has the code of a shared one, it is its own.
func (s *Lists) codes(ctx context.Context, companyID int64) (map[string]int64, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,sku FROM products WHERE is_active AND deleted_at IS NULL AND (company_id=$1 OR company_id IS NULL) ORDER BY company_id NULLS FIRST,id`, companyID)
	if err != nil {
		return nil, err
	}
	codes := map[string]int64{}
	var id int64
	var sku string
	_, err = pgx.ForEachRow(rows, []any{&id, &sku}, func() error {
		codes[sku] = id
		return nil
	})
	return codes, err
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
