package units

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// against says what counts in the base unit of a product, as counts_in_base_unit() names it.
var against = map[string][2]string{
	"STOCK":      {"produk ini memiliki stok atau mutasi stok", "it has stock or movements of stock"},
	"PURCHASE":   {"produk ini ada di dokumen pembelian", "it is on purchase documents"},
	"SALE":       {"produk ini ada di dokumen atau daftar harga penjualan", "it is on sales documents or price lists"},
	"PRODUCTION": {"produk ini dipakai dalam resep atau perintah produksi", "recipes or production orders use it"},
	"UNIT":       {"produk ini memiliki satuan lain; hapus satuan itu dahulu", "it has further units; remove those first"},
}

// Refused says in words why the database refuses another base unit or another factor. Other errors stay as they are.
func Refused(err error) error {
	var problem *pgconn.PgError
	if !errors.As(err, &problem) {
		return err
	}
	switch problem.ConstraintName {
	case "products_base_unit":
		why := against[problem.Detail]
		return shared.NewValidationError("", "Satuan dasar "+problem.Hint+" tidak dapat diubah: "+why[0]+" / The base unit of "+problem.Hint+" cannot be changed: "+why[1])
	case "product_units_used":
		return shared.NewValidationError("", "Satuan ini sudah dipakai dan tetap seperti adanya; nonaktifkan, lalu tambahkan satuan lain / This unit was used and stays as it is; switch it off and add another unit")
	case "product_units_product_id_unit_id_key":
		return shared.NewValidationError("", "Produk ini sudah memiliki satuan itu / The product has this unit already")
	case "written_in_unit":
		return shared.NewValidationError("", "Isi satuan ini baru saja berubah; muat ulang halaman / The factor of this unit has just changed; load the page again")
	case "wms_barcode_aliases_company_id_barcode_key":
		return shared.NewValidationError("", "Barcode ini sudah dipakai / This barcode is in use")
	}
	return err
}
