package ap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/fx"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// The bill of a carrier is a supplier invoice for one or several freight charges that are posted. Posting the invoice
// settles them in the account in which they wait, so each is on one invoice at a time.

// What billing freight refuses.
var (
	ErrFreightNotOpen    = errors.New("ap: freight charge is not open")
	ErrFreightSupplier   = errors.New("ap: carrier has no supplier")
	ErrFreightOfTwoKinds = errors.New("ap: freight charges of two suppliers or currencies")
)

func init() {
	for err, message := range map[error]string{
		ErrFreightNotOpen:    "Biaya pengiriman ini belum dibukukan, atau sudah ada di faktur / This freight charge has not been posted, or is on an invoice already",
		ErrFreightSupplier:   "Pilih dahulu pemasok pada halaman ekspedisi ini / Choose the supplier on the page of this carrier first",
		ErrFreightOfTwoKinds: "Satu faktur hanya memuat biaya dari satu pemasok dalam satu mata uang / An invoice has charges of one supplier in one currency",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// FreightCharge is a posted charge that a carrier can bill.
type FreightCharge struct {
	ID             int64
	Number, Goods  string
	SupplierID     int64
	Currency       string
	Amount, TaxPct string
	DocumentNumber string
	Billed, Posted bool
	Carrier        string
}

// CreateAPInvoiceFromFreightInput names the charges of a bill.
type CreateAPInvoiceFromFreightInput struct {
	CompanyID, CreatedBy int64
	Charges              []int64
	DocumentNumber       string // empty for the one that a charge has
	DueDate              time.Time
}

const freightCharges = `SELECT c.id,COALESCE(c.number,'#'||c.id),CONCAT_WS(', ',o.number,x.shipment_number,(SELECT STRING_AGG(COALESCE(g.number,f.transfer_number),', ' ORDER BY y.id) FROM freight_charge_goods y LEFT JOIN grns g ON g.id=y.grn_id LEFT JOIN transfer_orders f ON f.id=y.transfer_order_id WHERE y.charge_id=c.id)),
		COALESCE(k.supplier_id,0),c.currency,ROUND(c.freight_total,2)::text,c.tax_pct::text,COALESCE(c.invoice_number,''),
		EXISTS (SELECT 1 FROM ap_invoice_lines l JOIN ap_invoices i ON i.id=l.ap_invoice_id WHERE l.freight_charge_id=c.id AND i.status<>'VOID' AND (i.status='DRAFT' OR l.quantity>0)),c.status='POSTED' AND c.source<>'TRIP',COALESCE(k.carrier_name,'')
	FROM freight_charges c LEFT JOIN carriers k ON k.id=c.carrier_id LEFT JOIN shipments x ON x.id=c.shipment_id LEFT JOIN pos o ON o.id=c.po_id WHERE c.company_id=$1 AND c.id=ANY($2) ORDER BY c.id`

func (tx *pgTxRepository) HoldFreight(ctx context.Context, companyID int64, ids []int64) ([]FreightCharge, error) {
	if _, err := tx.tx.Exec(ctx, `SELECT 1 FROM freight_charges WHERE company_id=$1 AND id=ANY($2) ORDER BY id FOR UPDATE`, companyID, ids); err != nil {
		return nil, err
	}
	rows, err := tx.tx.Query(ctx, freightCharges, companyID, ids)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[FreightCharge])
}

func (r *pgRepository) FreightFacts(ctx context.Context, companyID, invoiceID int64) (map[int64]OrderFact, error) {
	rows, err := r.pool.Query(ctx, `SELECT c.id,COALESCE(c.number,'#'||c.id),c.freight_total::text,c.tax_pct::text,
			(SELECT COUNT(*) FROM ap_invoice_lines o JOIN ap_invoices i ON i.id=o.ap_invoice_id WHERE o.freight_charge_id=c.id AND i.id<>$2 AND i.status IN ('POSTED','PAID') AND o.quantity>0)::text
		FROM freight_charges c WHERE c.company_id=$1 AND c.id IN (SELECT l.freight_charge_id FROM ap_invoice_lines l WHERE l.ap_invoice_id=$2)`, companyID, invoiceID)
	if err != nil {
		return nil, err
	}
	facts, one := map[int64]OrderFact{}, fx.MustDecimal("1")
	var id int64
	var number, price, tax, billed string
	_, err = pgx.ForEachRow(rows, []any{&id, &number, &price, &tax, &billed}, func() error {
		fact := OrderFact{Product: number, Service: true, Ordered: one, Received: one, LineOrdered: one}
		if err := parseDecimals(map[*fx.Decimal]string{&fact.Price: price, &fact.TaxPct: tax, &fact.Billed: billed}); err != nil {
			return err
		}
		fact.Price, fact.LineBilled = fact.Price.Round(2), fact.Billed
		facts[id] = fact
		return nil
	})
	return facts, err
}

// CreateAPInvoiceFromFreight creates the draft of a carrier's bill for freight charges.
func (s *Service) CreateAPInvoiceFromFreight(ctx context.Context, in CreateAPInvoiceFromFreightInput) (APInvoice, error) {
	ids := slices.Compact(slices.Sorted(slices.Values(in.Charges)))
	if in.CompanyID <= 0 || len(ids) == 0 || len(ids) > 100 {
		return APInvoice{}, ErrFreightNotOpen
	}
	if in.DueDate.IsZero() {
		in.DueDate = time.Now().AddDate(0, 0, 30)
	}
	var charges []FreightCharge
	// Whose invoice it is has to be known before its number is taken, and is asked again under the lock.
	err := s.repo.WithTx(ctx, func(ctx context.Context, tx TxRepository) (err error) {
		charges, err = tx.HoldFreight(ctx, in.CompanyID, ids)
		return err
	})
	if err != nil {
		return APInvoice{}, err
	}
	if err := billable(charges, ids); err != nil {
		return APInvoice{}, err
	}
	first := charges[0]
	if in.DocumentNumber == "" {
		in.DocumentNumber = first.DocumentNumber
	}
	invoice := CreateAPInvoiceInput{CompanyID: in.CompanyID, SupplierID: first.SupplierID, Currency: first.Currency, DueDate: in.DueDate, CreatedBy: in.CreatedBy}
	if in.DocumentNumber != "" {
		invoice.SupplierDocumentNumber = &in.DocumentNumber
	}
	return s.createInvoice(ctx, invoice, func(ctx context.Context, tx TxRepository) ([]CreateAPInvoiceLineInput, error) {
		charges, err := tx.HoldFreight(ctx, in.CompanyID, ids)
		if err != nil {
			return nil, err
		}
		if err := billable(charges, ids); err != nil {
			return nil, err
		}
		if charges[0].SupplierID != first.SupplierID || charges[0].Currency != first.Currency {
			return nil, ErrFreightNotOpen
		}
		lines := make([]CreateAPInvoiceLineInput, len(charges))
		for i, c := range charges {
			var amount, tax fx.Decimal
			if err := parseDecimals(map[*fx.Decimal]string{&amount: c.Amount, &tax: c.TaxPct}); err != nil {
				return nil, fmt.Errorf("ap: freight charge %d: %w", c.ID, err)
			}
			description := "Biaya pengiriman " + c.Number // stored, so in one language: pages split a text in two at " / "
			if c.Goods != "" {
				description += " (" + c.Goods + ")"
			}
			lines[i] = CreateAPInvoiceLineInput{FreightID: &charges[i].ID, Description: description, Quantity: 1, UnitPrice: amount.Float64(), TaxPct: tax.Float64()}
		}
		return lines, nil
	})
}

// billable says why charges cannot be on one new invoice, or nil.
func billable(charges []FreightCharge, ids []int64) error {
	if len(charges) != len(ids) {
		return ErrFreightNotOpen
	}
	for _, c := range charges {
		switch {
		case !c.Posted || c.Billed:
			return ErrFreightNotOpen
		case c.SupplierID == 0:
			return ErrFreightSupplier
		case c.SupplierID != charges[0].SupplierID || c.Currency != charges[0].Currency:
			return ErrFreightOfTwoKinds
		}
	}
	return nil
}
