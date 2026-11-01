//go:build integration

package e2e

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/ar"
	deliveryorders "github.com/odyssey-erp/odyssey-erp/internal/delivery/orders"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// arScopeAllPerms grants every AR permission to one user id.
type arScopeAllPerms struct{ userID int64 }

func (p arScopeAllPerms) EffectivePermissions(_ context.Context, userID int64) ([]string, error) {
	if userID != p.userID {
		return nil, nil
	}
	return []string{
		shared.PermFinanceARView, shared.PermFinanceAREdit,
		shared.PermFinanceARCreditNoteView, shared.PermFinanceARCreditNoteCreate,
		shared.PermFinanceARCreditNotePost, shared.PermFinanceARCreditNoteVoid,
	}, nil
}

// arScopeClient mounts the AR routes behind a session of company c and
// returns a request function plus the session (whose flash the handlers set).
func arScopeClient(t *testing.T, f o2cFixture, c o2cCompany) (func(method, path string, values url.Values) *httptest.ResponseRecorder, *shared.Session) {
	t.Helper()
	templates, err := view.NewEngine()
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	sess := c.Session(t)
	handler := ar.NewHandler(logger, f.ar, templates, shared.NewCSRFManager("o2c-secret"), nil,
		rbac.Middleware{Service: arScopeAllPerms{userID: c.UserID}, Logger: logger}, nil, nil)

	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(w, req.WithContext(shared.ContextWithSession(req.Context(), sess)))
		})
	})
	r.Route("/finance/ar", handler.MountRoutes)

	return func(method, path string, values url.Values) *httptest.ResponseRecorder {
		t.Helper()
		var body io.Reader
		if values != nil {
			body = strings.NewReader(values.Encode())
		}
		req := httptest.NewRequest(method, path, body)
		if values != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}, sess
}

// arScopeDraftInvoice creates a DRAFT total-only invoice for company c's
// customer through the AR service.
func arScopeDraftInvoice(t *testing.T, f o2cFixture, c o2cCompany, number string) int64 {
	t.Helper()
	inv, err := f.ar.CreateARInvoice(context.Background(), c.ID, ar.CreateARInvoiceInput{
		CustomerID: c.CustomerID, Number: number, Currency: "IDR", Total: 1500,
		DueDate: time.Now().AddDate(0, 0, 30), CreatedBy: c.UserID,
	})
	require.NoError(t, err)
	return inv.ID
}

// TestARScopeInvoiceInvisibleToOtherCompany: company A's invoices cannot be
// read, listed, posted or paid from a session whose active company is B,
// and the same requests succeed from A's session.
func TestARScopeInvoiceInvisibleToOtherCompany(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()

	draftNumber := "ARSCOPE-A-DRAFT-" + f.RC11.Suffix
	draftID := arScopeDraftInvoice(t, f, f.A, draftNumber)
	postedID := f.createARInvoice(t, f.A, f.A.CustomerID, 900)
	var postedNumber string
	require.NoError(t, p.QueryRow(ctx, `SELECT number FROM ar_invoices WHERE id=$1`, postedID).Scan(&postedNumber))

	status := func(id int64) string {
		t.Helper()
		var s string
		require.NoError(t, p.QueryRow(ctx, `SELECT status FROM ar_invoices WHERE id=$1`, id).Scan(&s))
		return s
	}
	allocations := func(id int64) int {
		t.Helper()
		var n int
		require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM ar_payment_allocations WHERE ar_invoice_id=$1`, id).Scan(&n))
		return n
	}
	draftPath := "/finance/ar/invoices/" + strconv.FormatInt(draftID, 10)

	// Company B's session.
	doB, sessB := arScopeClient(t, f, f.B)

	rec := doB(http.MethodGet, draftPath, nil)
	require.Equal(t, http.StatusNotFound, rec.Code, "B must not see A's invoice")
	require.NotContains(t, rec.Body.String(), draftNumber)

	rec = doB(http.MethodGet, "/finance/ar/invoices", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), draftNumber, "B's invoice list must not include A's invoices")
	require.NotContains(t, rec.Body.String(), postedNumber)

	rec = doB(http.MethodPost, draftPath+"/post", url.Values{})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	flash := sessB.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "error", flash.Kind, flash.Message)
	require.Equal(t, "DRAFT", status(draftID), "B must not post A's invoice")

	rec = doB(http.MethodPost, draftPath+"/void", url.Values{"reason": {"not ours"}})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	flash = sessB.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "error", flash.Kind, flash.Message)
	require.Equal(t, "DRAFT", status(draftID), "B must not void A's invoice")

	rec = doB(http.MethodPost, "/finance/ar/payments", url.Values{
		"ar_invoice_id": {strconv.FormatInt(postedID, 10)}, "amount": {"100"}, "paid_at": {"2026-10-01"}, "method": {"transfer"},
	})
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Zero(t, allocations(postedID), "B must not pay A's invoice")

	// Company A's session: the same requests succeed.
	doA, sessA := arScopeClient(t, f, f.A)
	rec = doA(http.MethodGet, draftPath, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), draftNumber)

	rec = doA(http.MethodPost, draftPath+"/post", url.Values{})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	flash = sessA.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "success", flash.Kind, flash.Message)
	require.Equal(t, "POSTED", status(draftID))

	rec = doA(http.MethodPost, "/finance/ar/payments", url.Values{
		"ar_invoice_id": {strconv.FormatInt(postedID, 10)}, "amount": {"100"}, "paid_at": {"2026-10-01"}, "method": {"transfer"},
	})
	require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
	require.Equal(t, 1, allocations(postedID))
}

// TestARScopeRepositoryAndServiceAgainstPostgres: the company of an invoice
// and of a payment is resolved through the customer, list queries filter on
// it, and the service refuses payments, invoices and invoices-from-delivery
// that cross companies.
func TestARScopeRepositoryAndServiceAgainstPostgres(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	repo := ar.NewRepository(p)
	f.ar.SetDeliveryService(deliveryorders.NewInvoicingAdapter(p))

	invoiceID := f.createARInvoice(t, f.A, f.A.CustomerID, 800)
	payment, err := f.ar.RegisterARPayment(ctx, f.A.ID, ar.CreateARPaymentInput{
		Amount: 100, PaidAt: time.Now(), Method: "transfer", CreatedBy: f.A.UserID,
		Allocations: []ar.PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 100}},
	})
	require.NoError(t, err)

	owner, err := repo.InvoiceCompanyID(ctx, invoiceID)
	require.NoError(t, err)
	require.Equal(t, f.A.ID, owner)
	owner, err = repo.PaymentCompanyID(ctx, payment.ID)
	require.NoError(t, err)
	require.Equal(t, f.A.ID, owner)
	_, err = repo.InvoiceCompanyID(ctx, -1)
	require.ErrorIs(t, err, ar.ErrInvoiceNotFound)

	hasInvoice := func(list []ar.ARInvoice) bool {
		for _, inv := range list {
			if inv.ID == invoiceID {
				return true
			}
		}
		return false
	}
	hasPayment := func(list []ar.ARPayment) bool {
		for _, pay := range list {
			if pay.ID == payment.ID {
				return true
			}
		}
		return false
	}
	listA, err := repo.ListARInvoices(ctx, ar.ListARInvoicesRequest{CompanyID: f.A.ID, Limit: 10000})
	require.NoError(t, err)
	require.True(t, hasInvoice(listA))
	listB, err := repo.ListARInvoices(ctx, ar.ListARInvoicesRequest{CompanyID: f.B.ID, Limit: 10000})
	require.NoError(t, err)
	require.False(t, hasInvoice(listB), "B's invoice list must not contain A's invoice")
	outstandingB, err := repo.ListAROutstanding(ctx, f.B.ID)
	require.NoError(t, err)
	require.False(t, hasInvoice(outstandingB))
	paymentsA, err := repo.ListARPayments(ctx, f.A.ID)
	require.NoError(t, err)
	require.True(t, hasPayment(paymentsA))
	paymentsB, err := repo.ListARPayments(ctx, f.B.ID)
	require.NoError(t, err)
	require.False(t, hasPayment(paymentsB), "B's payment list must not contain A's payment")

	_, err = f.ar.RegisterARPayment(ctx, f.B.ID, ar.CreateARPaymentInput{
		Amount: 50, PaidAt: time.Now(), Method: "transfer", CreatedBy: f.B.UserID,
		Allocations: []ar.PaymentAllocationInput{{ARInvoiceID: invoiceID, Amount: 50}},
	})
	require.ErrorIs(t, err, ar.ErrInvoiceNotFound)
	_, err = f.ar.CreateARInvoice(ctx, f.B.ID, ar.CreateARInvoiceInput{
		CustomerID: f.A.CustomerID, Currency: "IDR", Total: 10, DueDate: time.Now(), CreatedBy: f.B.UserID,
	})
	require.ErrorIs(t, err, ar.ErrCustomerNotFound)

	// A delivered order of A: B cannot invoice it, A can.
	soID, lineIDs := f.createSalesOrder(t, p, f.A, o2cLine{ProductID: f.A.ProductID, Qty: 2, UnitPrice: 100})
	doID := f.createDeliveryOrder(t, p, f.A, soID, map[int64]float64{lineIDs[0]: 2})
	f.deliverDeliveryOrder(t, f.A, doID)
	_, err = f.ar.CreateARInvoiceFromDelivery(ctx, f.B.ID, ar.CreateARInvoiceFromDeliveryInput{DeliveryOrderID: doID, DueDate: time.Now(), CreatedBy: f.B.UserID})
	require.ErrorIs(t, err, ar.ErrDeliveryOrderNotFound)
	var invoices int
	require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM ar_invoices WHERE delivery_order_id=$1`, doID).Scan(&invoices))
	require.Zero(t, invoices)
	inv, err := f.ar.CreateARInvoiceFromDelivery(ctx, f.A.ID, ar.CreateARInvoiceFromDeliveryInput{DeliveryOrderID: doID, DueDate: time.Now(), CreatedBy: f.A.UserID})
	require.NoError(t, err)
	require.Equal(t, f.A.CustomerID, inv.CustomerID)
}

// arScopePDFFake renders every credit note to a fixed body and records the
// numbers it rendered.
type arScopePDFFake struct{ rendered []string }

func (p *arScopePDFFake) Render(_ context.Context, note ar.ARCreditNoteWithDetails) ([]byte, error) {
	p.rendered = append(p.rendered, note.Number)
	return []byte("%PDF-fake"), nil
}

// arScopeConfirmedReturn builds, for company c, a DELIVERED order with a
// posted invoice and a CONFIRMED return of the whole delivery, and returns
// the return id.
func arScopeConfirmedReturn(t *testing.T, p *pgxpool.Pool, f o2cFixture, c o2cCompany) int64 {
	t.Helper()
	ctx := context.Background()
	soID, lineIDs := f.createSalesOrder(t, p, c, o2cLine{ProductID: c.ProductID, Qty: 2, UnitPrice: 100})
	doID := f.createDeliveryOrder(t, p, c, soID, map[int64]float64{lineIDs[0]: 2})
	f.deliverDeliveryOrder(t, c, doID)
	inv, err := f.ar.CreateARInvoiceFromDelivery(ctx, c.ID, ar.CreateARInvoiceFromDeliveryInput{DeliveryOrderID: doID, DueDate: time.Now().AddDate(0, 0, 30), CreatedBy: c.UserID})
	require.NoError(t, err)
	require.NoError(t, f.ar.PostARInvoice(ctx, c.ID, ar.PostARInvoiceInput{InvoiceID: inv.ID, PostedBy: c.UserID}))
	rdoID := f.createReturn(t, p, c, doID)
	_, err = p.Exec(ctx, `UPDATE return_delivery_orders SET status='CONFIRMED' WHERE id=$1`, rdoID)
	require.NoError(t, err)
	return rdoID
}

// TestARScopeCreditNoteRoutes: company A's credit note cannot be read,
// printed, posted, voided or listed from company B's session, a return of A
// cannot be credited from B, and every one of those succeeds for A.
func TestARScopeCreditNoteRoutes(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	f.ar.SetDeliveryService(deliveryorders.NewInvoicingAdapter(p))
	f.ar.SetReturnDeliveryService(deliveryorders.NewInvoicingAdapter(p))

	returnID := arScopeConfirmedReturn(t, p, f, f.A)
	returnPath := "/finance/ar/credit-notes/from-return/" + strconv.FormatInt(returnID, 10)
	noteCount := func() int {
		t.Helper()
		var n int
		require.NoError(t, p.QueryRow(ctx, `SELECT COUNT(*) FROM ar_credit_notes WHERE return_delivery_order_id=$1`, returnID).Scan(&n))
		return n
	}
	requireErrorFlash := func(sess *shared.Session) {
		t.Helper()
		flash := sess.PopFlash()
		require.NotNil(t, flash)
		require.Equal(t, "error", flash.Kind, flash.Message)
	}

	// B cannot credit A's return, through the route or the service.
	doB, sessB := arScopeClient(t, f, f.B)
	rec := doB(http.MethodPost, returnPath, url.Values{"reason": {"not ours"}})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	requireErrorFlash(sessB)
	require.Zero(t, noteCount(), "B must not create a credit note from A's return")
	_, err := f.ar.CreateARCreditNoteFromReturn(ctx, f.B.ID, ar.CreateARCreditNoteFromReturnInput{ReturnDeliveryOrderID: returnID, Reason: "not ours", CreatedBy: f.B.UserID})
	require.ErrorIs(t, err, ar.ErrReturnNotFound)
	require.Zero(t, noteCount())

	// A can.
	doA, sessA := arScopeClient(t, f, f.A)
	rec = doA(http.MethodPost, returnPath, url.Values{"reason": {"damaged"}})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	flash := sessA.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "success", flash.Kind, flash.Message)
	require.Equal(t, 1, noteCount())
	var noteID int64
	var noteNumber string
	require.NoError(t, p.QueryRow(ctx, `SELECT id, number FROM ar_credit_notes WHERE return_delivery_order_id=$1`, returnID).Scan(&noteID, &noteNumber))
	notePath := "/finance/ar/credit-notes/" + strconv.FormatInt(noteID, 10)
	status := func() string {
		t.Helper()
		var s string
		require.NoError(t, p.QueryRow(ctx, `SELECT status FROM ar_credit_notes WHERE id=$1`, noteID).Scan(&s))
		return s
	}

	repo := ar.NewRepository(p)
	owner, err := repo.CreditNoteCompanyID(ctx, noteID)
	require.NoError(t, err)
	require.Equal(t, f.A.ID, owner)
	_, err = repo.CreditNoteCompanyID(ctx, -1)
	require.ErrorIs(t, err, ar.ErrCreditNoteNotFound)

	// B's session cannot reach A's note.
	rec = doB(http.MethodGet, notePath, nil)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.NotContains(t, rec.Body.String(), noteNumber)

	rec = doB(http.MethodGet, "/finance/ar/credit-notes", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotContains(t, rec.Body.String(), noteNumber, "B's credit-note list must not include A's notes")

	rec = doB(http.MethodPost, notePath+"/post", url.Values{})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	requireErrorFlash(sessB)
	require.Equal(t, "DRAFT", status(), "B must not post A's credit note")

	rec = doB(http.MethodPost, notePath+"/void", url.Values{"reason": {"not ours"}})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	requireErrorFlash(sessB)
	require.Equal(t, "DRAFT", status(), "B must not void A's credit note")

	listB, err := f.ar.ListARCreditNotes(ctx, f.B.ID, ar.ListARCreditNotesRequest{Limit: 10000})
	require.NoError(t, err)
	for _, n := range listB {
		require.NotEqual(t, noteID, n.ID)
	}
	_, err = f.ar.GetARCreditNoteWithDetails(ctx, f.B.ID, noteID)
	require.ErrorIs(t, err, ar.ErrCreditNoteNotFound)

	// A's session: read, list, print, post.
	rec = doA(http.MethodGet, notePath, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), noteNumber)
	rec = doA(http.MethodGet, "/finance/ar/credit-notes", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), noteNumber)

	rec = doA(http.MethodPost, notePath+"/post", url.Values{})
	require.Equal(t, http.StatusSeeOther, rec.Code)
	flash = sessA.PopFlash()
	require.NotNil(t, flash)
	require.Equal(t, "success", flash.Kind, flash.Message)
	require.Equal(t, "POSTED", status())
}

// TestARScopeCreditNotePDF: the PDF route renders only the session company's
// notes.
func TestARScopeCreditNotePDF(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	f.ar.SetDeliveryService(deliveryorders.NewInvoicingAdapter(p))
	f.ar.SetReturnDeliveryService(deliveryorders.NewInvoicingAdapter(p))

	returnID := arScopeConfirmedReturn(t, p, f, f.A)
	note, err := f.ar.CreateARCreditNoteFromReturn(ctx, f.A.ID, ar.CreateARCreditNoteFromReturnInput{ReturnDeliveryOrderID: returnID, Reason: "damaged", CreatedBy: f.A.UserID})
	require.NoError(t, err)
	notePath := "/finance/ar/credit-notes/" + strconv.FormatInt(note.ID, 10) + "/pdf"

	pdfClient := func(c o2cCompany) (func(string) *httptest.ResponseRecorder, *arScopePDFFake) {
		pdf := &arScopePDFFake{}
		templates, err := view.NewEngine()
		require.NoError(t, err)
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := ar.NewHandler(logger, f.ar, templates, shared.NewCSRFManager("o2c-secret"), nil,
			rbac.Middleware{Service: arScopeAllPerms{userID: c.UserID}, Logger: logger}, nil, nil)
		h.SetCreditNotePDFRenderer(pdf)
		sess := c.Session(t)
		r := chi.NewRouter()
		r.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				next.ServeHTTP(w, req.WithContext(shared.ContextWithSession(req.Context(), sess)))
			})
		})
		r.Route("/finance/ar", h.MountRoutes)
		return func(path string) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			return rec
		}, pdf
	}

	getB, pdfB := pdfClient(f.B)
	rec := getB(notePath)
	require.Equal(t, http.StatusNotFound, rec.Code)
	require.Empty(t, pdfB.rendered, "B must not render A's credit note")

	getA, pdfA := pdfClient(f.A)
	rec = getA(notePath)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, []string{note.Number}, pdfA.rendered)
}

// TestARScopeCreditNoteReportsAgainstPostgres: aging and the customer
// statement are restricted to the session company's invoices.
func TestARScopeCreditNoteReportsAgainstPostgres(t *testing.T) {
	p, f := newO2CFixture(t)
	ctx := context.Background()
	invoiceA := f.createARInvoice(t, f.A, f.A.CustomerID, 4321)
	invoiceB := f.createARInvoice(t, f.B, f.B.CustomerID, 8765)
	var numberA, numberB string
	require.NoError(t, p.QueryRow(ctx, `SELECT number FROM ar_invoices WHERE id=$1`, invoiceA).Scan(&numberA))
	require.NoError(t, p.QueryRow(ctx, `SELECT number FROM ar_invoices WHERE id=$1`, invoiceB).Scan(&numberB))

	repo := ar.NewRepository(p)
	contains := func(list []ar.ARInvoice, id int64) bool {
		for _, inv := range list {
			if inv.ID == id {
				return true
			}
		}
		return false
	}
	outA, err := repo.ListAROutstanding(ctx, f.A.ID)
	require.NoError(t, err)
	outB, err := repo.ListAROutstanding(ctx, f.B.ID)
	require.NoError(t, err)
	require.True(t, contains(outA, invoiceA))
	require.False(t, contains(outA, invoiceB), "A's aging must not include B's invoice")
	require.True(t, contains(outB, invoiceB))
	require.False(t, contains(outB, invoiceA), "B's aging must not include A's invoice")

	doB, _ := arScopeClient(t, f, f.B)
	rec := doB(http.MethodGet, "/finance/ar/customer-statement", nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), numberB)
	require.NotContains(t, rec.Body.String(), numberA, "B's statement must not include A's invoice")
	rec = doB(http.MethodGet, "/finance/ar/aging", nil)
	require.Equal(t, http.StatusOK, rec.Code)
}
