package tax

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

const (
	coretaxKind = "CORETAX_TAX_INVOICE"
	// perFile is what Coretax takes at once.
	perFile = 1000
	onPage  = 200
)

// Template is a file of the tax office that invoices are written like.
type Template struct {
	ID                                 int64
	Version, SourceURL, Checksum, Rate string
	From                               time.Time
	CreatedBy                          int64
	Author, Reviewer                   string
}

// InvoiceFile is a file that was written for Coretax.
type InvoiceFile struct {
	ID        int64
	At        time.Time
	By        string
	Invoices  int
	Numbered  int // invoices that have their number
	Base, VAT string
	Withdrawn bool
	Why       string
	Voided    string // invoices that were voided after the file was written, with their numbers
}

// UnitCode is a unit of ours, and what Coretax calls it.
type UnitCode struct {
	ID         int64
	Name, Code string
}

// ProductCode says what a product is for Coretax.
type ProductCode struct {
	ID         int64
	Name, Code string
	Service    bool
}

type rowsOrRow interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// waitsForNumber are the documents of invoices and advances that need a tax invoice. One without VAT has none, unless its code
// is 07 or 08; those are entered in Coretax, and their numbers can be entered here. An advance that was reversed in the same
// tax period was a mistake, and there was no money to write a tax invoice for.
const waitsForNumber = `(d.source_type='AR_INVOICE' OR d.source_type='AR_ADVANCE' AND d.sign=1) AND d.status='ISSUED' AND d.tax_number IS NULL AND ROUND(d.vat_amount)<>0
	AND NOT (d.source_type='AR_ADVANCE' AND EXISTS (SELECT 1 FROM ar_payments b JOIN tax_documents o ON o.source_type='AR_ADVANCE' AND o.source_id=b.id AND o.tax_period_id=d.tax_period_id WHERE b.reverses_id=d.source_id AND b.company_id=d.company_id))`

// openInvoices reads output invoices of a tax period that wait for a number, with what a file says about them. Those
// in a file already are left out if unwritten is set.
func openInvoices(ctx context.Context, db rowsOrRow, companyID, periodID int64, rate fx.Decimal, unwritten bool, limit int) ([]CoretaxInvoice, []cxInvoice, error) {
	rows, err := db.Query(ctx, `SELECT d.id,i.id,c.id,d.source_number,d.counterparty_name,d.issue_date::timestamptz,ROUND(d.taxable_base)::bigint,ROUND(d.vat_amount)::bigint,COALESCE(t.transaction_code,e.transaction_code),t.transaction_code IS NULL,COALESCE(t.description,''),COALESCE(t.service,FALSE),
			COALESCE(b.identity_kind,''),COALESCE(b.identity_number,''),COALESCE(b.nitku,''),COALESCE(b.country,''),d.counterparty_tax_id,CONCAT_WS(' ',c.address_line1,c.address_line2,c.city,c.state,c.postal_code),COALESCE(c.email,''),
			COALESCE(CASE WHEN i.currency='IDR' THEN 1 ELSE i.base_amount/NULLIF(i.total,0) END,0)::text,CASE WHEN i.currency='IDR' THEN '' ELSE i.tax_amount::text END,e.npwp,e.nitku,COALESCE(f.file_id,0),COALESCE((SELECT (v.rate_bps::numeric/100)::text FROM tax_codes k JOIN tax_vat_rates v ON v.id=k.vat_rate_id WHERE k.id=d.tax_code_id),''),COALESCE(u.vat,0)
		FROM v_tax_document_status d JOIN ar_invoices i ON i.id=d.source_id JOIN customers c ON c.id=i.customer_id
			JOIN LATERAL (SELECT npwp,nitku,transaction_code FROM company_tax_identities WHERE company_id=$1 AND effective_from<=d.issue_date AND (effective_to IS NULL OR effective_to>=d.issue_date) LIMIT 1) e ON TRUE
			LEFT JOIN tax_invoice_details t ON t.ar_invoice_id=i.id LEFT JOIN tax_buyer_details b ON b.customer_id=c.id
			LEFT JOIN LATERAL (SELECT SUM(a.vat_base)::bigint AS vat FROM ar_payment_allocations a WHERE a.ar_invoice_id=i.id) u ON TRUE
			LEFT JOIN LATERAL (SELECT x.file_id FROM tax_invoice_file_documents x JOIN tax_invoice_files y ON y.id=x.file_id AND y.withdrawn_at IS NULL WHERE x.tax_document_id=d.id LIMIT 1) f ON TRUE
		WHERE d.company_id=$1 AND d.tax_period_id=$2 AND d.source_type='AR_INVOICE' AND `+waitsForNumber+` AND (NOT $3 OR f.file_id IS NULL) ORDER BY d.issue_date,d.id LIMIT $4`, companyID, periodID, unwritten, limit)
	if err != nil {
		return nil, nil, err
	}
	invoices, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (i CoretaxInvoice, err error) {
		err = row.Scan(&i.DocumentID, &i.InvoiceID, &i.CustomerID, &i.Number, &i.Customer, &i.Day, &i.Base, &i.VAT, &i.Code, &i.Usual, &i.Description, &i.Service, &i.BuyerKind, &i.BuyerNumber, &i.BuyerNITKU, &i.Country, &i.TaxID, &i.Address, &i.Email, &i.Factor, &i.Tax, &i.SellerNPWP, &i.SellerNITKU, &i.FileID, &i.Rate, &i.Advances)
		return i, err
	})
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(invoices))
	place := map[int64]int{}
	for at, i := range invoices {
		ids[at], place[i.InvoiceID] = i.InvoiceID, at
	}
	if rows, err = db.Query(ctx, `SELECT l.ar_invoice_id,l.product_id,u.id,COALESCE(NULLIF(l.description,''),p.name),u.name,COALESCE(uc.code,''),COALESCE(pc.code,'000000'),COALESCE(pc.service,FALSE),TRIM_SCALE(COALESCE(l.written_qty,l.quantity))::text,COALESCE(l.written_price,l.unit_price)::text,l.subtotal::text,TRIM_SCALE(l.tax_pct)::text
		FROM ar_invoice_lines l JOIN products p ON p.id=l.product_id LEFT JOIN product_units x ON x.id=l.written_unit_id JOIN units u ON u.id=COALESCE(x.unit_id,p.unit_id) LEFT JOIN tax_unit_codes uc ON uc.unit_id=u.id LEFT JOIN tax_product_codes pc ON pc.product_id=p.id
		WHERE l.ar_invoice_id=ANY($1) AND l.quantity<>0 ORDER BY l.ar_invoice_id,l.id`, ids); err != nil {
		return nil, nil, err
	}
	lines, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (l CoretaxLine, err error) {
		err = row.Scan(&l.InvoiceID, &l.ProductID, &l.UnitID, &l.Name, &l.Unit, &l.UnitCode, &l.Code, &l.Service, &l.Quantity, &l.Price, &l.Subtotal, &l.TaxPct)
		return l, err
	})
	if err != nil {
		return nil, nil, err
	}
	for _, l := range lines {
		i := &invoices[place[l.InvoiceID]]
		i.Lines = append(i.Lines, l)
	}
	written := make([]cxInvoice, len(invoices))
	for at := range invoices {
		written[at] = invoices[at].written(rate)
	}
	return invoices, written, nil
}

// template returns the one to write files like today.
func template(ctx context.Context, db rowsOrRow) (id int64, content string, rate fx.Decimal, err error) {
	var text string
	err = db.QueryRow(ctx, `SELECT id,schema_body,TRIM_SCALE(vat_rate)::text FROM tax_export_schemas WHERE export_kind=$1 AND reviewed_at IS NOT NULL AND effective_from<=CURRENT_DATE AND (effective_to IS NULL OR effective_to>=CURRENT_DATE) ORDER BY effective_from DESC,id DESC LIMIT 1`, coretaxKind).Scan(&id, &content, &text)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", rate, ErrNoTemplate
	}
	if err != nil {
		return 0, "", rate, err
	}
	rate, err = fx.ParseDecimal(text)
	return id, content, rate, err
}

// CoretaxPage is what the page shows.
type CoretaxPage struct {
	Uses       bool // the company lets Coretax give its numbers
	WithoutVAT int  // invoices that need no number, unless their code is 07 or 08
	Ready      bool // there is a template
	Invoices   []CoretaxInvoice
	More       bool
	Advances   []Advance  // that wait for the number of their own tax invoice
	Outdated   []Outdated // whose tax invoice has other advances than they have now
	Files      []InvoiceFile
	Units      []UnitCode
	Products   []ProductCode
	Templates  []Template
}

// Coretax reads the page for a period.
func (r *Repository) Coretax(ctx context.Context, companyID, periodID int64) (page CoretaxPage, err error) {
	if err := r.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM company_tax_identities WHERE company_id=$1 AND coretax_numbers),
		(SELECT COUNT(*)::int FROM v_tax_document_status d WHERE d.company_id=$1 AND d.tax_period_id=$2 AND d.source_type='AR_INVOICE' AND d.status='ISSUED' AND d.tax_number IS NULL AND ROUND(d.vat_amount)=0)`, companyID, periodID).Scan(&page.Uses, &page.WithoutVAT); err != nil {
		return page, err
	}
	_, _, rate, err := template(ctx, r.pool)
	page.Ready = err == nil
	if errors.Is(err, ErrNoTemplate) {
		rate = fx.MustDecimal("12") // only to show what else is missing; no file is written without a template
	} else if err != nil {
		return page, err
	}
	if page.Invoices, _, err = openInvoices(ctx, r.pool, companyID, periodID, rate, false, onPage+1); err != nil {
		return page, err
	}
	if page.More = len(page.Invoices) > onPage; page.More {
		page.Invoices = page.Invoices[:onPage]
	}
	if page.Advances, err = r.advances(ctx, companyID, periodID); err != nil {
		return page, err
	}
	if page.Outdated, err = outdatedOf(ctx, r.pool, companyID, periodID, 0); err != nil {
		return page, err
	}
	units, products := []int64{}, []int64{}
	for _, i := range page.Invoices {
		for _, l := range i.Lines {
			units, products = append(units, l.UnitID), append(products, l.ProductID)
		}
	}
	rows, err := r.pool.Query(ctx, `SELECT f.id,f.created_at,COALESCE(NULLIF(u.name,''),u.email),f.invoices,(SELECT COUNT(*)::int FROM tax_invoice_file_documents x JOIN tax_document_numbers n ON n.tax_document_id=x.tax_document_id WHERE x.file_id=f.id),f.taxable_base::text,f.vat_amount::text,f.withdrawn_at IS NOT NULL,COALESCE(f.withdrawn_reason,''),
			COALESCE((SELECT STRING_AGG(d.source_number||COALESCE(' ('||d.tax_number||')',''),', ' ORDER BY d.id) FROM tax_invoice_file_documents x JOIN v_tax_document_status d ON d.id=x.tax_document_id WHERE x.file_id=f.id AND f.withdrawn_at IS NULL AND d.status='CANCELLED'),'')
		FROM tax_invoice_files f JOIN users u ON u.id=f.created_by WHERE f.company_id=$1 AND f.tax_period_id=$2 ORDER BY f.id DESC LIMIT 50`, companyID, periodID)
	if err != nil {
		return page, err
	}
	if page.Files, err = pgx.CollectRows(rows, pgx.RowToStructByPos[InvoiceFile]); err != nil {
		return page, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT u.id,u.name,COALESCE(c.code,'') FROM units u LEFT JOIN tax_unit_codes c ON c.unit_id=u.id WHERE u.id=ANY($1) ORDER BY c.code IS NOT NULL,u.name`, units); err != nil {
		return page, err
	}
	if page.Units, err = pgx.CollectRows(rows, pgx.RowToStructByPos[UnitCode]); err != nil {
		return page, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT p.id,p.sku||' — '||p.name,COALESCE(c.code,'000000'),COALESCE(c.service,FALSE) FROM products p LEFT JOIN tax_product_codes c ON c.product_id=p.id WHERE p.id=ANY($1) AND p.company_id=$2 ORDER BY c.code IS NOT NULL,p.sku LIMIT 200`, products, companyID); err != nil {
		return page, err
	}
	if page.Products, err = pgx.CollectRows(rows, pgx.RowToStructByPos[ProductCode]); err != nil {
		return page, err
	}
	if rows, err = r.pool.Query(ctx, `SELECT s.id,s.version_code,s.official_source_url,s.official_checksum,TRIM_SCALE(s.vat_rate)::text,s.effective_from,COALESCE(s.created_by,0),COALESCE(NULLIF(c.name,''),c.email,''),COALESCE(NULLIF(v.name,''),v.email,'')
		FROM tax_export_schemas s LEFT JOIN users c ON c.id=s.created_by LEFT JOIN users v ON v.id=s.reviewed_by WHERE s.export_kind=$1 ORDER BY s.effective_from DESC,s.id DESC LIMIT 20`, coretaxKind); err != nil {
		return page, err
	}
	page.Templates, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Template])
	return page, err
}

// Advance is money that a customer paid before there was an invoice, and that needs a tax invoice of its own.
type Advance struct {
	ID               int64 // of the payment
	Number, Customer string
	TaxID            string
	Day              time.Time
	Base, VAT        Money
}

// advances returns those of a period that wait for the number of their tax invoice. No file has them.
func (r *Repository) advances(ctx context.Context, companyID, periodID int64) ([]Advance, error) {
	rows, err := r.pool.Query(ctx, `SELECT d.source_id,d.source_number,d.counterparty_name,d.counterparty_tax_id,d.issue_date::timestamptz,ROUND(d.taxable_base)::bigint,ROUND(d.vat_amount)::bigint FROM v_tax_document_status d
		WHERE d.company_id=$1 AND d.tax_period_id=$2 AND d.source_type='AR_ADVANCE' AND `+waitsForNumber+` ORDER BY d.issue_date,d.id LIMIT 200`, companyID, periodID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Advance])
}

// Outdated is an invoice or an advance whose tax invoice says that advances have more VAT than they have now, or less: one was
// reversed or paid back, or a credit note gave its money back, after the tax invoice got its number.
type Outdated struct {
	DocumentID, SourceID int64
	Advance              bool
	Number, Customer     string
	Day                  time.Time
	TaxNumber            string
	Said, Now            Money
}

// outdated are those of company $1 that period $2 has or that became so in it; or document $3, whatever its period. moved is
// all that has changed the VAT of advances that a document speaks of. The tax invoice of an invoice says what there was when it
// got its number, and that of an advance all of it, as the page asks for, whatever was paid back before. Once somebody has said
// that it was replaced, it says what there was then.
const outdated = `WITH moved AS (
		SELECT 'AR_INVOICE' AS source_type,a.ar_invoice_id AS source_id,a.vat_base AS vat,a.created_at,'AR_ADVANCE_USE' AS change,a.id FROM ar_payment_allocations a JOIN ar_payments p ON p.id=a.ar_payment_id WHERE p.company_id=$1 AND a.vat_base<>0
		UNION ALL SELECT 'AR_ADVANCE',COALESCE(p.refunds_id,p.reverses_id,p.id),p.vat_base,p.created_at,'AR_ADVANCE',p.id FROM ar_payments p WHERE p.company_id=$1 AND p.vat_base<>0)
	SELECT d.id,d.source_id,d.source_type='AR_ADVANCE',d.source_number,d.counterparty_name,d.issue_date::timestamptz,d.tax_number,COALESCE(MAX(m.vat),CASE d.source_type WHEN 'AR_ADVANCE' THEN ROUND(d.vat_amount) ELSE SUM(x.vat) FILTER (WHERE x.created_at<=w.at) END,0)::bigint,SUM(x.vat)::bigint
	FROM moved x JOIN v_tax_document_status d ON d.company_id=$1 AND d.source_type=x.source_type AND d.source_id=x.source_id AND d.sign=1 AND d.status='ISSUED' AND d.tax_number IS NOT NULL
		LEFT JOIN tax_documents o ON o.source_type=x.change AND o.source_id=x.id
		CROSS JOIN LATERAL (SELECT CASE d.source_type WHEN 'AR_ADVANCE' THEN '-infinity' ELSE COALESCE((SELECT n.entered_at FROM tax_document_numbers n WHERE n.tax_document_id=d.id),d.created_at) END AS at) w
		LEFT JOIN LATERAL (SELECT r.vat,r.replaced_at FROM tax_invoice_replacements r WHERE r.tax_document_id=d.id AND r.replaced_at>=w.at ORDER BY r.id DESC LIMIT 1) m ON TRUE
	WHERE $3::bigint=0 OR d.id=$3
	GROUP BY d.id,d.source_id,d.source_type,d.source_number,d.counterparty_name,d.issue_date,d.tax_number,d.tax_period_id,d.vat_amount
	HAVING COALESCE(MAX(m.vat),CASE d.source_type WHEN 'AR_ADVANCE' THEN ROUND(d.vat_amount) ELSE SUM(x.vat) FILTER (WHERE x.created_at<=w.at) END,0)<>SUM(x.vat) AND ($3<>0 OR d.tax_period_id=$2 OR COALESCE(BOOL_OR(o.tax_period_id=$2 AND x.created_at>COALESCE(m.replaced_at,w.at)),FALSE))
	ORDER BY d.issue_date,d.id LIMIT 200`

func outdatedOf(ctx context.Context, db rowsOrRow, companyID, periodID, documentID int64) ([]Outdated, error) {
	rows, err := db.Query(ctx, outdated, companyID, periodID, documentID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Outdated])
}

// MarkReplaced notes that somebody has replaced a tax invoice in Coretax, or cancelled it, so that it says now what the page
// has shown. It changes no number and no tax, and may be said in a locked period. A later change asks for it again.
func (r *Repository) MarkReplaced(ctx context.Context, companyID, actorID, documentID int64, now string) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		found, err := outdatedOf(ctx, tx, companyID, 0, documentID)
		if err != nil {
			return err
		}
		if documentID <= 0 || len(found) != 1 || strconv.FormatInt(int64(found[0].Now), 10) != now {
			return invalid("Uang mukanya sudah berubah lagi, atau ini sudah ditandai; lihat daftarnya", "Its advances have changed again, or this was marked already; look at the list")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tax_invoice_replacements(tax_document_id,vat,replaced_by) VALUES($1,$2,$3)`, documentID, int64(found[0].Now), actorID); err != nil {
			return err
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "replaced", "tax_document", documentID, map[string]any{"number": found[0].Number, "tax_number": found[0].TaxNumber, "from": found[0].Said, "to": found[0].Now})
	})
}

// TemplateContent returns an official file as it was uploaded.
func (r *Repository) TemplateContent(ctx context.Context, id int64) (content string, err error) {
	err = r.pool.QueryRow(ctx, `SELECT schema_body FROM tax_export_schemas WHERE id=$1 AND export_kind=$2`, id, coretaxKind).Scan(&content)
	return content, err
}

// Buyer is who a customer is for Coretax.
type Buyer struct {
	CustomerID                   int64
	Kind, Number, NITKU, Country string
}

var (
	countryCode = regexp.MustCompile(`^[A-Z]{3}$`)
	unitCode    = regexp.MustCompile(`^UM\.[0-9]{4}$`)
	goodsCode   = regexp.MustCompile(`^[0-9]{6}$`)
)

// SetBuyer stores who a customer is for Coretax.
func (r *Repository) SetBuyer(ctx context.Context, companyID, actorID int64, in Buyer) error {
	in.Number, in.Country = strings.TrimSpace(in.Number), strings.ToUpper(strings.TrimSpace(in.Country))
	nitku := digits(in.NITKU, 22)
	switch {
	case !slices.Contains(BuyerKinds, in.Kind):
		return invalid("Pilih jenis identitas", "Choose the kind of identity")
	case in.Kind == "TIN" || in.Kind == "National ID":
		if in.Number = digits(in.Number, 16); in.Number == "" {
			return invalid("NPWP dan NIK terdiri dari 16 angka", "A tax number and a national ID have 16 digits")
		}
	case in.Number == "" || len(in.Number) > 50:
		return invalid("Isi nomor identitas", "Enter the number of the identity")
	}
	if in.Kind != "TIN" && in.NITKU == "" {
		nitku = "0000000000000000000000"
	}
	if nitku == "" {
		return invalid("NITKU terdiri dari 22 angka", "The NITKU has 22 digits")
	}
	if !countryCode.MatchString(in.Country) {
		return invalid("Tulis negara dengan tiga huruf, misalnya IDN", "Write the country with three letters, such as IDN")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `INSERT INTO tax_buyer_details(customer_id,identity_kind,identity_number,nitku,country,updated_by) SELECT id,$3,$4,$5,$6,$7 FROM customers WHERE id=$1 AND company_id=$2
			ON CONFLICT (customer_id) DO UPDATE SET identity_kind=$3,identity_number=$4,nitku=$5,country=$6,updated_by=$7,updated_at=NOW()`, in.CustomerID, companyID, in.Kind, in.Number, nitku, in.Country, actorID)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrInvalidInput
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "buyer", "customer", in.CustomerID, map[string]any{"kind": in.Kind, "nitku": nitku})
	})
}

func coretaxAudit(ctx context.Context, tx pgx.Tx, companyID, actorID int64, action, entity string, id int64, meta map[string]any) error {
	return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: "tax.coretax." + action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

// SetUnitCodes stores what Coretax calls some units. Every company uses them.
func (r *Repository) SetUnitCodes(ctx context.Context, companyID, actorID int64, codes map[int64]string) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		for id, code := range codes {
			if code = strings.ToUpper(strings.TrimSpace(code)); code == "" {
				continue
			}
			if !unitCode.MatchString(code) {
				return invalid("Kode satuan ditulis UM.0001: "+code, "A code of a unit is written UM.0001: "+code)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO tax_unit_codes(unit_id,code) SELECT id,$2 FROM units WHERE id=$1 ON CONFLICT (unit_id) DO UPDATE SET code=$2`, id, code); err != nil {
				return err
			}
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "units", "company", companyID, map[string]any{"units": len(codes)})
	})
}

// SetProductCodes stores what products of a company are for Coretax.
func (r *Repository) SetProductCodes(ctx context.Context, companyID, actorID int64, codes []ProductCode) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		for _, p := range codes {
			if p.Code = strings.TrimSpace(p.Code); !goodsCode.MatchString(p.Code) {
				return invalid("Kode barang atau jasa terdiri dari 6 angka: "+p.Code, "A code of goods or services has 6 digits: "+p.Code)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO tax_product_codes(product_id,service,code) SELECT id,$3,$4 FROM products WHERE id=$1 AND company_id=$2 ON CONFLICT (product_id) DO UPDATE SET service=$3,code=$4`, p.ID, companyID, p.Service, p.Code); err != nil {
				return err
			}
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "products", "company", companyID, map[string]any{"products": len(codes)})
	})
}

// SetInvoiceDetails stores the transaction code of an invoice, or the usual one if code is empty, and what one without
// lines is for.
func (r *Repository) SetInvoiceDetails(ctx context.Context, companyID, actorID, invoiceID int64, code, description string, service bool) error {
	if description = strings.TrimSpace(description); len(description) > 500 || code != "" && !slices.Contains(TransactionCodes, code) {
		return invalid("Pilih kode transaksi, dan tulis uraian paling banyak 500 huruf", "Choose a transaction code, and describe it with at most 500 letters")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `INSERT INTO tax_invoice_details(ar_invoice_id,transaction_code,description,service) SELECT i.id,NULLIF($3,''),$4,$5 FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE i.id=$1 AND c.company_id=$2 AND i.opening_id IS NULL
			ON CONFLICT (ar_invoice_id) DO UPDATE SET transaction_code=NULLIF($3,''),description=$4,service=$5`, invoiceID, companyID, code, description, service)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return ErrInvalidInput
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "invoice", "ar_invoice", invoiceID, map[string]any{"code": code})
	})
}

// period locks a tax period of a company that is open.
func openPeriod(ctx context.Context, tx pgx.Tx, companyID, periodID int64) error {
	err := tx.QueryRow(ctx, `SELECT id FROM tax_periods WHERE id=$1 AND company_id=$2 AND status='OPEN' FOR UPDATE`, periodID, companyID).Scan(&periodID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrPeriodLocked
	}
	return err
}

// WriteInvoiceFile writes the invoices of a period that are complete and in no file yet, as many as Coretax takes at
// once.
func (r *Repository) WriteInvoiceFile(ctx context.Context, companyID, periodID, actorID int64) (id int64, err error) {
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		if err := openPeriod(ctx, tx, companyID, periodID); err != nil {
			return err
		}
		schema, official, rate, err := template(ctx, tx)
		if err != nil {
			return err
		}
		if err := sameTemplate([]byte(official)); err != nil {
			return err
		}
		// Those that miss something must not keep the others back, so more are read than fit.
		invoices, written, err := openInvoices(ctx, tx, companyID, periodID, rate, true, 5*perFile)
		if err != nil {
			return err
		}
		var chosen []cxInvoice
		var documents []int64
		var base, vat fx.Decimal
		npwp := ""
		add := func(sum *fx.Decimal, text string) { *sum = sum.Add(fx.MustDecimal(text)) }
		for at, i := range invoices {
			if len(i.Problems) > 0 || len(chosen) == perFile || npwp != "" && i.SellerNPWP != npwp {
				continue
			}
			npwp = i.SellerNPWP
			chosen, documents = append(chosen, written[at]), append(documents, i.DocumentID)
			for _, good := range written[at].Goods { // what Coretax will show
				add(&base, good.TaxBase)
				add(&vat, good.VAT)
			}
		}
		if len(chosen) == 0 {
			return ErrNoneReady
		}
		content, err := renderCoretaxInvoices(npwp, chosen)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(content)
		if err := tx.QueryRow(ctx, `INSERT INTO tax_invoice_files(company_id,tax_period_id,schema_id,content,sha256,invoices,taxable_base,vat_amount,created_by) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING id`, companyID, periodID, schema, string(content), hex.EncodeToString(digest[:]), len(chosen), base.String(), vat.String(), actorID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tax_invoice_file_documents(file_id,tax_document_id) SELECT $1,UNNEST($2::bigint[])`, id, documents); err != nil {
			return err
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "file", "tax_invoice_file", id, map[string]any{"invoices": len(chosen), "sha256": hex.EncodeToString(digest[:])})
	})
	return id, err
}

// InvoiceFileContent returns a file as it was written.
func (r *Repository) InvoiceFileContent(ctx context.Context, companyID, id int64) (content string, err error) {
	err = r.pool.QueryRow(ctx, `SELECT content FROM tax_invoice_files WHERE id=$1 AND company_id=$2`, id, companyID).Scan(&content)
	return content, err
}

// WithdrawInvoiceFile says that Coretax has not taken a file: its invoices go into the next one.
func (r *Repository) WithdrawInvoiceFile(ctx context.Context, companyID, actorID, id int64, why string) error {
	if why = strings.TrimSpace(why); why == "" {
		return invalid("Tulis alasannya", "Enter the reason")
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// The period first, as for writing a file and for entering numbers.
		var period int64
		if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT tax_period_id FROM tax_invoice_files WHERE id=$1 AND company_id=$2),0)`, id, companyID).Scan(&period); err != nil {
			return err
		}
		if period == 0 {
			return ErrInvalidInput
		}
		if err := openPeriod(ctx, tx, companyID, period); err != nil {
			return err
		}
		var gone, numbered bool
		err := tx.QueryRow(ctx, `SELECT withdrawn_at IS NOT NULL,EXISTS (SELECT 1 FROM tax_invoice_file_documents x JOIN tax_document_numbers n ON n.tax_document_id=x.tax_document_id WHERE x.file_id=f.id) FROM tax_invoice_files f WHERE id=$1 AND company_id=$2 FOR UPDATE`, id, companyID).Scan(&gone, &numbered)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrInvalidInput
		case err != nil:
			return err
		case gone:
			return ErrFileGone
		case numbered:
			return ErrFileNumbers
		}
		if _, err := tx.Exec(ctx, `UPDATE tax_invoice_files SET withdrawn_by=$2,withdrawn_at=NOW(),withdrawn_reason=$3 WHERE id=$1`, id, actorID, why); err != nil {
			return err
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "file_withdrawn", "tax_invoice_file", id, map[string]any{"why": why})
	})
}

// EnterNumbers stores the numbers that Coretax gave: a line for each invoice, with our number and that of Coretax. It
// takes all lines or none, and says what is wrong with which. An invoice that was voided after its file was written gets
// its number too: somebody has to cancel it in Coretax.
func (r *Repository) EnterNumbers(ctx context.Context, companyID, periodID, actorID int64, text string, replace bool) (stored int, voided []string, err error) {
	type entry struct {
		line         int
		ours, theirs string
	}
	var entries []entry
	var wrong []string
	bad := func(line int, indonesian, english string) {
		if len(wrong) < 20 {
			wrong = append(wrong, problem(fmt.Sprintf("Baris %d: %s", line, indonesian), fmt.Sprintf("Line %d: %s", line, english)))
		}
	}
	for at, raw := range strings.Split(text, "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		cut := strings.LastIndexAny(raw, "\t;,")
		if cut < 0 {
			cut = strings.LastIndexByte(raw, ' ')
		}
		if cut < 0 {
			bad(at+1, "tulis nomor faktur kita, lalu nomor dari Coretax", "write our number, and then that of Coretax")
			continue
		}
		e := entry{at + 1, strings.Trim(strings.TrimSpace(raw[:cut]), `"`), digits(strings.Trim(strings.TrimSpace(raw[cut+1:]), `"`), 16, 17)}
		if e.theirs == "" {
			bad(e.line, "nomor dari Coretax terdiri dari 16 atau 17 angka", "a number of Coretax has 16 or 17 digits")
			continue
		}
		entries = append(entries, e)
	}
	if len(entries) > 2000 {
		return 0, nil, invalid("Paling banyak 2.000 baris sekaligus", "At most 2,000 lines at once")
	}
	if len(entries) == 0 && len(wrong) == 0 {
		return 0, nil, invalid("Tulis paling sedikit satu baris", "Enter at least one line")
	}
	err = pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		ours := make([]string, len(entries))
		for i, e := range entries {
			ours[i] = strings.ToUpper(e.ours)
		}
		// The invoices before the period, as when one is posted or voided.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM ar_invoices WHERE id=ANY(ARRAY(SELECT source_id FROM tax_documents WHERE company_id=$1 AND tax_period_id=$2 AND source_type='AR_INVOICE' AND UPPER(source_number)=ANY($3))) ORDER BY id FOR NO KEY UPDATE`, companyID, periodID, ours); err != nil {
			return err
		}
		if err := openPeriod(ctx, tx, companyID, periodID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT d.source_number,d.id,COALESCE(d.tax_number,''),EXISTS (SELECT 1 FROM tax_documents x WHERE x.id=d.id AND x.tax_number IS NOT NULL),d.status FROM v_tax_document_status d WHERE d.company_id=$1 AND d.tax_period_id=$2 AND (d.source_type='AR_INVOICE' OR d.source_type='AR_ADVANCE' AND d.sign=1) AND UPPER(d.source_number)=ANY($3) ORDER BY d.status<>'REPLACED',d.status='ISSUED',d.id`, companyID, periodID, ours)
		if err != nil {
			return err
		}
		type known struct {
			Number string
			ID     int64
			Has    string
			Fixed  bool // from a range of ours
			Status string
		}
		found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[known])
		if err != nil {
			return err
		}
		// As it is written, or in another case if only one invoice is meant then.
		exact, byNumber, alike := map[string]known{}, map[string]known{}, map[string]map[string]bool{}
		for _, k := range found {
			upper := strings.ToUpper(k.Number)
			if exact[k.Number], byNumber[upper] = k, k; alike[upper] == nil {
				alike[upper] = map[string]bool{}
			}
			alike[upper][k.Number] = true
		}
		meant := func(i int) (known, bool) {
			if k, ok := exact[entries[i].ours]; ok {
				return k, true
			}
			k, ok := byNumber[ours[i]]
			return k, ok
		}
		seen := map[int64]int{}
		// Those that change let go of their numbers first, so that two can swap theirs.
		var changing []int64
		for i, e := range entries {
			if k, ok := meant(i); ok && replace && !k.Fixed && k.Has != "" && k.Has != e.theirs {
				changing = append(changing, k.ID)
			}
		}
		if _, err := tx.Exec(ctx, `WITH gone AS (DELETE FROM tax_document_numbers WHERE tax_document_id=ANY($1)) UPDATE ar_invoices i SET faktur_number=NULL FROM tax_documents d WHERE d.id=ANY($1) AND d.source_type='AR_INVOICE' AND i.id=d.source_id`, changing); err != nil {
			return err
		}
		for i, e := range entries {
			k, ok := meant(i)
			switch {
			case ok && k.Number != e.ours && len(alike[ours[i]]) > 1:
				bad(e.line, "ada beberapa faktur yang hanya berbeda huruf besarnya; tulis "+e.ours+" persis", "some invoices differ only in capital letters; write "+e.ours+" exactly")
				continue
			case !ok:
				bad(e.line, "faktur "+e.ours+" tidak ada di masa pajak ini", "there is no invoice "+e.ours+" in this tax period")
				continue
			case k.Status == "REPLACED":
				bad(e.line, "faktur "+e.ours+" sudah diganti di catatan pajak; hapus baris ini", "invoice "+e.ours+" has been replaced in the tax records; remove this line")
				continue
			case seen[k.ID] != 0:
				bad(e.line, "faktur "+e.ours+" ditulis dua kali", "invoice "+e.ours+" is there twice")
				continue
			case k.Fixed || k.Has != "" && k.Has != e.theirs && !replace:
				bad(e.line, "faktur "+e.ours+" sudah punya nomor "+k.Has, "invoice "+e.ours+" has number "+k.Has+" already")
				continue
			}
			if seen[k.ID] = e.line; k.Has == e.theirs || len(wrong) > 0 {
				continue
			}
			var taken bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM tax_document_numbers WHERE number=$1 AND tax_document_id<>$2)`, e.theirs, k.ID).Scan(&taken); err != nil {
				return err
			}
			if taken {
				bad(e.line, "nomor "+e.theirs+" dipakai faktur lain", "number "+e.theirs+" belongs to another invoice")
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO tax_document_numbers(tax_document_id,number,entered_by) VALUES($1,$2,$3) ON CONFLICT (tax_document_id) DO UPDATE SET number=$2,entered_by=$3,entered_at=NOW()`, k.ID, e.theirs, actorID); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE ar_invoices i SET faktur_number=$2 FROM tax_documents d WHERE d.id=$1 AND d.source_type='AR_INVOICE' AND i.id=d.source_id`, k.ID, e.theirs); err != nil {
				return err
			}
			if stored++; k.Status == "CANCELLED" {
				voided = append(voided, k.Number)
			}
			if k.Has != "" {
				if err := coretaxAudit(ctx, tx, companyID, actorID, "number_replaced", "tax_document", k.ID, map[string]any{"from": k.Has, "to": e.theirs}); err != nil {
					return err
				}
			}
		}
		if len(wrong) > 0 {
			return &NumbersError{wrong}
		}
		return coretaxAudit(ctx, tx, companyID, actorID, "numbers", "tax_period", periodID, map[string]any{"stored": stored})
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return 0, nil, invalid("Satu nomor ditulis untuk dua faktur", "A number is there for two invoices")
	}
	return stored, voided, err
}

// NumbersError says which lines were wrong.
type NumbersError struct{ Lines []string }

func (e *NumbersError) Error() string { return "tax: numbers refused: " + strings.Join(e.Lines, "; ") }

// NewTemplate is a file of the tax office to be reviewed.
type NewTemplate struct {
	Version, SourceURL, Rate string
	From                     time.Time
	Content                  []byte
	ActorID                  int64
}

// AddTemplate stores the official file. Nothing is written like it until somebody else has reviewed it.
func (r *Repository) AddTemplate(ctx context.Context, companyID int64, in NewTemplate) error {
	bps, ok := basisPoints(in.Rate)
	switch {
	case !plainCode.MatchString(in.Version):
		return invalid("Isi kode versi dengan huruf, angka, titik, atau tanda hubung", "Enter a code for the version: letters, digits, dots or hyphens")
	case !strings.HasPrefix(in.SourceURL, "https://"):
		return invalid("Isi alamat https:// sumber resmi", "Enter the https:// address of the official source")
	case in.From.IsZero():
		return invalid("Isi tanggal mulai berlaku", "Enter the day from which it holds")
	case !ok:
		return invalid("Isi tarif PPN yang ditulis templat, misalnya 12", "Enter the VAT rate that the template writes, such as 12")
	}
	if err := sameTemplate(in.Content); err != nil {
		return err
	}
	digest := sha256.Sum256(in.Content)
	err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var id int64
		if err := tx.QueryRow(ctx, `INSERT INTO tax_export_schemas(export_kind,version_code,schema_body,official_source_url,official_checksum,effective_from,created_by,vat_rate) VALUES($1,$2,$3,$4,$5,$6,$7,$8::numeric/100) RETURNING id`, coretaxKind, in.Version, string(in.Content), in.SourceURL, "sha256:"+hex.EncodeToString(digest[:]), in.From, in.ActorID, bps).Scan(&id); err != nil {
			return err
		}
		return coretaxAudit(ctx, tx, companyID, in.ActorID, "template", "tax_export_schema", id, map[string]any{"version": in.Version, "sha256": hex.EncodeToString(digest[:]), "source": in.SourceURL})
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return invalid("Kode versi ini sudah dipakai", "This code of the version is taken")
	}
	return err
}

// ReviewTemplate lets a template count, or deletes one that does not yet.
func (r *Repository) ReviewTemplate(ctx context.Context, companyID, actorID, id int64, approve bool) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var author int64
		err := tx.QueryRow(ctx, `SELECT COALESCE(created_by,0) FROM tax_export_schemas WHERE id=$1 AND export_kind=$2 AND reviewed_at IS NULL FOR UPDATE`, id, coretaxKind).Scan(&author)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReviewed
		}
		if err != nil {
			return err
		}
		if !approve {
			_, err = tx.Exec(ctx, `DELETE FROM tax_export_schemas WHERE id=$1`, id)
		} else if author == actorID {
			return ErrSamePerson
		} else {
			_, err = tx.Exec(ctx, `UPDATE tax_export_schemas SET reviewed_by=$2,reviewed_at=NOW() WHERE id=$1`, id, actorID)
		}
		if err != nil {
			return err
		}
		return coretaxAudit(ctx, tx, companyID, actorID, map[bool]string{true: "template_approved", false: "template_deleted"}[approve], "tax_export_schema", id, nil)
	})
}
