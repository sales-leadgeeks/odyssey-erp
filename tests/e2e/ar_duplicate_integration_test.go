//go:build integration

package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
)

// arDuplicateInvoice inserts a DRAFT total-only invoice for doID through the
// AR service, which does not run the CountInvoicesByDelivery check (that is in
// CreateARInvoiceFromDelivery), so only the database index can refuse it.
func arDuplicateInvoice(f o2cFixture, c o2cCompany, doID int64) (*ar.ARInvoice, error) {
	return f.ar.CreateARInvoice(context.Background(), c.ID, ar.CreateARInvoiceInput{
		CustomerID: c.CustomerID, DeliveryOrderID: doID, Currency: "IDR", Total: 300,
		DueDate: time.Now().AddDate(0, 0, 30), CreatedBy: c.UserID,
	})
}

// TestARScopeDuplicateInvoice: a second live invoice for a delivery order is
// ErrAlreadyInvoiced through the unique index even with the count check
// bypassed; a VOID invoice neither counts nor blocks a new one.
func TestARScopeDuplicateInvoice(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	c := f.A
	repo := ar.NewRepository(p)

	soID, lineIDs := f.createSalesOrder(t, p, c, o2cLine{ProductID: c.ProductID, Qty: 3, UnitPrice: 100})
	doID := f.createDeliveryOrder(t, p, c, soID, map[int64]float64{lineIDs[0]: 3})
	f.deliverDeliveryOrder(t, c, doID)

	first, err := arDuplicateInvoice(f, c, doID)
	require.NoError(t, err)
	n, err := repo.CountInvoicesByDelivery(ctx, c.ID, doID)
	require.NoError(t, err)
	require.Equal(t, 1, n)

	_, err = arDuplicateInvoice(f, c, doID)
	require.ErrorIs(t, err, ar.ErrAlreadyInvoiced)

	require.NoError(t, f.ar.VoidARInvoice(ctx, c.ID, ar.VoidARInvoiceInput{InvoiceID: first.ID, VoidedBy: c.UserID, VoidReason: "re-invoice"}))
	n, err = repo.CountInvoicesByDelivery(ctx, c.ID, doID)
	require.NoError(t, err)
	require.Zero(t, n, "a VOID invoice must not count")

	second, err := arDuplicateInvoice(f, c, doID)
	require.NoError(t, err, "a VOID invoice must not block re-invoicing")
	require.NotEqual(t, first.ID, second.ID)

	_, err = arDuplicateInvoice(f, c, doID)
	require.ErrorIs(t, err, ar.ErrAlreadyInvoiced)
}

// TestARScopeDuplicateCreditNote: a second live credit note for one return is
// ErrCreditNoteExists; voiding the first allows a new one. A return that is
// not CONFIRMED gets no credit note at all.
func TestARScopeDuplicateCreditNote(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	c := f.A
	repo := ar.NewRepository(p)

	soID, lineIDs := f.createSalesOrder(t, p, c, o2cLine{ProductID: c.ProductID, Qty: 3, UnitPrice: 100})
	doID := f.createDeliveryOrder(t, p, c, soID, map[int64]float64{lineIDs[0]: 3})
	f.deliverDeliveryOrder(t, c, doID)
	returnID := f.createReturn(t, c, doID)
	invoiceID := f.createARInvoice(t, c, c.CustomerID, 300)

	n := 0
	create := func() (*ar.ARCreditNote, error) {
		n++
		return repo.CreateARCreditNote(ctx, ar.CreateARCreditNoteInput{
			CustomerID: c.CustomerID, ARInvoiceID: invoiceID, ReturnDeliveryOrderID: returnID,
			Number: "ARDUP-CN-" + f.RC11.Suffix + "-" + string(rune('0'+n)), Currency: "IDR", Reason: "dup", CreatedBy: c.UserID,
			Lines: []ar.CreateARCreditNoteLineInput{{ProductID: c.ProductID, Description: "x", Quantity: 1, UnitPrice: 100}},
		})
	}

	// The return is DRAFT: CreateARCreditNote locks the return row and
	// requires it CONFIRMED (S13).
	_, err := create()
	require.ErrorIs(t, err, ar.ErrReturnNotConfirmed)
	_, err = p.Exec(ctx, `UPDATE return_delivery_orders SET status='CONFIRMED' WHERE id=$1`, returnID)
	require.NoError(t, err)

	first, err := create()
	require.NoError(t, err)
	_, err = create()
	require.ErrorIs(t, err, ar.ErrCreditNoteExists)

	require.NoError(t, repo.VoidARCreditNote(ctx, c.ID, first.ID, c.UserID, "redo"))
	_, err = create()
	require.NoError(t, err, "a VOID credit note must not block a new one")
	_, err = create()
	require.ErrorIs(t, err, ar.ErrCreditNoteExists)
}
