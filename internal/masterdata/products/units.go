package products

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/units"
)

// FurtherUnit is a unit that a product is bought or sold in besides its base unit.
type FurtherUnit struct {
	units.Unit
	Buys, Sells, Active, Used bool
	Barcode                   string // of the company
}

func readUnits(ctx context.Context, pool *pgxpool.Pool, companyID, product int64) ([]FurtherUnit, error) {
	rows, err := pool.Query(ctx, `SELECT x.id,u.code,x.num,x.den,x.buys,x.sells,x.active,x.used,COALESCE((SELECT MIN(b.barcode) FROM wms_barcode_aliases b WHERE b.product_unit_id=x.id AND b.company_id=$1),'')
		FROM product_units x JOIN units u ON u.id=x.unit_id JOIN products p ON p.id=x.product_id WHERE x.product_id=$2 AND (p.company_id=$1 OR p.company_id IS NULL) ORDER BY x.num::numeric/x.den,x.id`, companyID, product)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (u FurtherUnit, err error) {
		return u, row.Scan(&u.ID, &u.Name, &u.Num, &u.Den, &u.Buys, &u.Sells, &u.Active, &u.Used, &u.Barcode)
	})
}

// SetUnits gives the pages of products their further units.
func (h *Handler) SetUnits(pool *pgxpool.Pool) { h.pool = pool }

func said(indonesian, english string) error {
	return internalShared.NewValidationError("", indonesian+" / "+english)
}

// factorOf reads "12", "0.5" or "1/3" as a fraction.
func factorOf(text string) (num, den int64, err error) {
	wrong := said("Tulis isinya sebagai angka atau pecahan di atas nol, misalnya 12 atau 1/3", "Write how much it is as a number or a fraction above zero, such as 12 or 1/3")
	above, below, fraction := strings.Cut(strings.TrimSpace(text), "/")
	value, err := internalShared.ParseAmountText(above)
	if err != nil {
		return 0, 0, wrong
	}
	if below = strings.TrimSpace(below); !fraction {
		below = "1"
	}
	whole, err := strconv.ParseInt(below, 10, 64)
	of, ok := new(big.Rat).SetString(value)
	if err != nil || !ok || whole <= 0 || of.Sign() <= 0 {
		return 0, 0, wrong
	}
	of.Quo(of, new(big.Rat).SetInt64(whole))
	const most = 1_000_000_000
	if !of.Num().IsInt64() || !of.Denom().IsInt64() || of.Num().Int64() > most || of.Denom().Int64() > most {
		return 0, 0, said("Isi satuan ini terlalu besar atau terlalu kecil", "This unit is too large or too small")
	}
	return of.Num().Int64(), of.Denom().Int64(), nil
}

// changeUnits runs change for a product that the request may change, or for one that it sees if ofCompany says that only
// something of the company changes, and writes down what was done.
func (h *Handler) changeUnits(done string, ofCompany bool, change func(ctx context.Context, tx pgx.Tx, r *http.Request, product int64) (map[string]any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		product, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		scope := shared.ScopeFrom(r.Context())
		err := pgx.BeginFunc(r.Context(), h.pool, func(tx pgx.Tx) error {
			if err := shared.Find(r.Context(), tx, shared.Products, product, !ofCompany); err != nil {
				return err
			}
			meta, err := change(r.Context(), tx, r, product)
			if err != nil {
				return units.Refused(err)
			}
			return internalShared.RecordAudit(r.Context(), tx, internalShared.AuditLog{CompanyID: scope.CompanyID, ActorID: scope.UserID, Action: "product.unit", Entity: "product", EntityID: strconv.FormatInt(product, 10), Meta: meta})
		})
		if errors.Is(err, shared.ErrNotFound) || errors.Is(err, pgx.ErrNoRows) {
			internalShared.WriteHTTPError(w, http.StatusNotFound, "")
			return
		}
		kind, message := "success", done
		if err != nil {
			h.logger.Warn("unit of a product", slog.Int64("product", product), slog.Any("error", err))
			kind, message = "error", internalShared.UserMessage(err)
		}
		h.redirectWithFlash(w, r, "/masterdata/products/"+strconv.FormatInt(product, 10)+"#units", kind, message)
	}
}

func checked(r *http.Request, name string) bool { return r.PostFormValue(name) == "1" }

func addUnit(ctx context.Context, tx pgx.Tx, r *http.Request, product int64) (map[string]any, error) {
	unit, _ := strconv.ParseInt(r.PostFormValue("unit_id"), 10, 64)
	num, den, err := factorOf(r.PostFormValue("factor"))
	if err != nil {
		return nil, err
	}
	var id int64
	var name string
	err = tx.QueryRow(ctx, `INSERT INTO product_units(product_id,unit_id,num,den,buys,sells,created_by) SELECT p.id,u.id,$3,$4,$5,$6,$7 FROM products p,units u WHERE p.id=$1 AND u.id=$2 AND u.id<>p.unit_id RETURNING id,(SELECT code FROM units WHERE id=$2)`,
		product, unit, num, den, checked(r, "buys"), checked(r, "sells"), shared.ScopeFrom(ctx).UserID).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, said("Pilih satuan selain satuan dasarnya", "Choose a unit other than the base unit")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"added": name, "num": num, "den": den}, setBarcode(ctx, tx, product, id, r.PostFormValue("barcode"))
}

// setBarcode replaces the barcode that a unit has in the company.
func setBarcode(ctx context.Context, tx pgx.Tx, product, unit int64, barcode string) error {
	barcode = strings.TrimSpace(barcode)
	if strings.ContainsAny(barcode, " ·") || utf8.RuneCountInString(barcode) > 100 {
		return said("Barcode paling banyak 100 karakter, tanpa spasi", "A barcode has at most 100 characters and no spaces")
	}
	company := shared.ScopeFrom(ctx).CompanyID
	if _, err := tx.Exec(ctx, `DELETE FROM wms_barcode_aliases WHERE company_id=$1 AND product_unit_id=$2 AND barcode<>$3`, company, unit, barcode); err != nil || barcode == "" {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO wms_barcode_aliases(company_id,barcode,product_id,product_unit_id) SELECT $1,$2,$3,$4 WHERE NOT EXISTS (SELECT 1 FROM wms_barcode_aliases WHERE company_id=$1 AND barcode=$2 AND product_unit_id=$4)`, company, barcode, product, unit)
	return err
}

func saveUnit(ctx context.Context, tx pgx.Tx, r *http.Request, product int64) (map[string]any, error) {
	unit, _ := strconv.ParseInt(chi.URLParam(r, "unit"), 10, 64)
	var name string
	err := tx.QueryRow(ctx, `UPDATE product_units x SET buys=$3,sells=$4,active=$5 FROM units u WHERE x.id=$1 AND x.product_id=$2 AND u.id=x.unit_id RETURNING u.code`, unit, product, checked(r, "buys"), checked(r, "sells"), checked(r, "active")).Scan(&name)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{"changed": name, "buys": checked(r, "buys"), "sells": checked(r, "sells"), "active": checked(r, "active")}
	if factor := r.PostFormValue("factor"); factor != "" { // of one that no line has used
		num, den, err := factorOf(factor)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, `UPDATE product_units SET num=$3,den=$4 WHERE id=$1 AND product_id=$2`, unit, product, num, den); err != nil {
			return nil, err
		}
		meta["num"], meta["den"] = num, den
	}
	return meta, setBarcode(ctx, tx, product, unit, r.PostFormValue("barcode"))
}

// saveBarcode is what a company may change of a unit of a product that all companies use.
func saveBarcode(ctx context.Context, tx pgx.Tx, r *http.Request, product int64) (map[string]any, error) {
	unit, _ := strconv.ParseInt(chi.URLParam(r, "unit"), 10, 64)
	var name string
	if err := tx.QueryRow(ctx, `SELECT u.code FROM product_units x JOIN units u ON u.id=x.unit_id WHERE x.id=$1 AND x.product_id=$2 FOR SHARE OF x`, unit, product).Scan(&name); err != nil {
		return nil, err
	}
	barcode := r.PostFormValue("barcode")
	return map[string]any{"changed": name, "barcode": strings.TrimSpace(barcode)}, setBarcode(ctx, tx, product, unit, barcode)
}

func removeUnit(ctx context.Context, tx pgx.Tx, r *http.Request, product int64) (map[string]any, error) {
	unit, _ := strconv.ParseInt(chi.URLParam(r, "unit"), 10, 64)
	var name string
	var used bool
	err := tx.QueryRow(ctx, `SELECT u.code,x.used FROM product_units x JOIN units u ON u.id=x.unit_id WHERE x.id=$1 AND x.product_id=$2 FOR UPDATE OF x`, unit, product).Scan(&name, &used)
	if err != nil {
		return nil, err
	}
	if used {
		return nil, said("Satuan ini sudah dipakai di dokumen atau daftar harga; nonaktifkan saja", "Documents or price lists have used this unit; switch it off instead")
	}
	_, err = tx.Exec(ctx, `DELETE FROM product_units WHERE id=$1 AND product_id=$2`, unit, product)
	return map[string]any{"removed": name}, err
}

// unitsOf adds the further units to the page of a product.
func (h *Handler) unitsOf(r *http.Request, product Product, base string, data map[string]any) {
	if h.pool == nil {
		return
	}
	further, err := readUnits(r.Context(), h.pool, shared.ScopeFrom(r.Context()).CompanyID, product.ID)
	choices, _, err2 := h.unitService.List(r.Context(), shared.ListFilters{})
	granted, err3 := h.rbac.Granted(r)
	if err := cmp.Or(err, err2, err3); err != nil {
		h.logger.Error("units of a product", slog.Any("error", err))
	}
	edits := false
	for _, right := range granted {
		edits = edits || right == internalShared.PermMasterEdit
	}
	// Of a product that all companies use, a company has its own barcodes and no more.
	shares := edits && errors.Is(shared.Find(r.Context(), h.pool, shared.Products, product.ID, true), shared.ErrSharedRecord)
	data["Further"], data["Units"], data["Edits"], data["Barcodes"], data["Base"] = further, choices, edits && !shares, shares, base
}
