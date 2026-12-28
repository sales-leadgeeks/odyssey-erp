package portal

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/documents"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/choices"
	"github.com/odyssey-erp/odyssey-erp/internal/rbac"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

type Handler struct {
	pool *pgxpool.Pool
	rbac rbac.Middleware
	docs Documents

	templates *view.Engine
	csrf      *shared.CSRFManager
	signIn    *signin.Checker

	// For the pages of staff (see staff.go).
	mailer    Mailer
	publicURL string
	choices   *choices.Service
	staffed   bool // the release profile serves the pages of staff, so somebody reads what is written
	payslip   func(ctx context.Context, companyID, payslipID, userID int64) ([]byte, error)
	payments  Payments
	bound     func(ctx context.Context, tx pgx.Tx, userID, companyID int64) (bool, error)
	given     func(ctx context.Context, userID int64) // somebody has a new password from staff

	// Employee self-service dependencies (see employee_selfservice.go).
	leave           LeaveService
	overtime        OvertimeService
	expenses        ExpenseService
	profileChanges  ProfileChangeService
	holidays        HolidayService
	employeeProfile EmployeeProfileService

	// resolveEmployee overrides the hr_employees lookup used by
	// access(r, "EMPLOYEE"); nil uses the database.
	resolveEmployee func(ctx context.Context, userID, companyID int64) (int64, error)
}

// SetSignIn connects the check of passwords, without which an invitation cannot be
// accepted by somebody who has an account.
func (h *Handler) SetSignIn(checker *signin.Checker) { h.signIn = checker }

// SetBound says who works in a company that has its people sign in with its identity provider only. A portal elsewhere would
// lift that, so they do not get one with the same account.
func (h *Handler) SetBound(bound func(ctx context.Context, tx pgx.Tx, userID, companyID int64) (bool, error)) {
	h.bound = bound
}

// OnNewPassword is called when staff have given somebody a new password.
func (h *Handler) OnNewPassword(tell func(ctx context.Context, userID int64)) { h.given = tell }

var errBound = shared.NewValidationError("", "Perusahaan tempat orang ini bekerja memakai penyedia identitasnya untuk masuk. Pakai email lain untuk portal ini / The company where this person works signs in with its identity provider. Use another email for this portal")

func (h *Handler) mayJoin(ctx context.Context, tx pgx.Tx, userID, companyID int64) error {
	if h.bound == nil {
		return nil
	}
	if bound, err := h.bound(ctx, tx, userID, companyID); err != nil || !bound {
		return err
	}
	return errBound
}

// NewHandler builds the portal handler. csrf issues the token rendered into
// /portal/app so its JSON writes can send X-CSRF-Token.
func NewHandler(pool *pgxpool.Pool, templates *view.Engine, csrf *shared.CSRFManager, middleware ...rbac.Middleware) *Handler {
	var m rbac.Middleware
	if len(middleware) > 0 {
		m = middleware[0]
	}
	return &Handler{pool: pool, templates: templates, csrf: csrf, rbac: m}
}

// Documents keeps what is uploaded in a portal. *documents.Service is one.
type Documents interface {
	Prepare(ctx context.Context, companyID, actorID int64) error
	CreateWithFile(ctx context.Context, req documents.CreateDocumentRequest, file io.Reader, size int64, mimeType, name, summary string) (documents.Document, error)
}

// SetDocumentsService connects the module for documents.
func (h *Handler) SetDocumentsService(docs Documents) { h.docs = docs }

func (h *Handler) MountRoutes(r chi.Router) {
	r.Route("/portal", func(r chi.Router) {
		r.Get("/app", h.app)
		r.Post("/company", h.selectCompany)

		r.Group(func(r chi.Router) {
			r.Use(h.rbac.RequireAny("portal.manage"))
			r.Post("/admin/invitations", h.createInvitation)
		})
		r.With(invitationRateLimiter()).Post("/invitations/accept", h.acceptInvitation)
		r.Group(h.mountStaff)
		r.Get("/customer", h.customer)
		r.Get("/customer/orders", h.customerOrders)
		r.Get("/customer/payments", h.customerPayments)
		r.Get("/customer/credit-notes", h.customerCreditNotes)
		r.Post("/customer/invoices/{id}/pay", h.payInvoice)
		r.Post("/customer/documents", h.uploadCustomerDocument)
		r.Get("/supplier", h.supplier)
		r.Get("/supplier/orders", h.supplierOrders)
		r.Get("/supplier/deliveries", h.supplierDeliveries)
		r.Post("/supplier/documents", h.uploadSupplierDocument)
		r.Get("/supplier/debit-notes", h.supplierDebitNotes)
		r.Get("/employee", h.employee)
		r.Get("/employee/payslips", h.employeePayslips)
		r.Get("/employee/payslips/{id}.pdf", h.employeePayslip)
		r.Get("/employee/leave", h.employeeLeave)
		r.Get("/employee/attendance", h.employeeAttendance)
		r.Post("/employee/leave", h.employeeLeaveSubmit)
		r.Post("/employee/leave/{id}/cancel", h.employeeLeaveCancel)
		r.Get("/employee/overtime", h.employeeOvertimeList)
		r.Post("/employee/overtime", h.employeeOvertimeSubmit)
		r.Post("/employee/overtime/{id}/cancel", h.employeeOvertimeCancel)
		r.Get("/employee/expenses", h.employeeExpenseList)
		r.Post("/employee/expenses", h.employeeExpenseSubmit)
		r.Post("/employee/expenses/{id}/cancel", h.employeeExpenseCancel)
		r.Get("/employee/profile", h.employeeProfileGet)
		r.Get("/employee/profile-changes", h.employeeProfileChangeList)
		r.Post("/employee/profile-changes", h.employeeProfileChangeSubmit)
		r.Post("/employee/profile-changes/{id}/cancel", h.employeeProfileChangeCancel)
		r.Get("/employee/holidays", h.employeeHolidays)

		// Advanced Portal Features
		r.Put("/profile", h.updateProfile)
		r.Post("/chat", h.sendChatMessage)
		r.Get("/chat", h.getChatMessages)
		r.Post("/rfq/negotiate", h.negotiateRFQ)
		r.Post("/analytics/event", h.recordAnalyticsEvent)
	})
}

func invitationToken() (string, string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	plain := hex.EncodeToString(b)
	sum := sha256.Sum256([]byte(plain))
	return plain, hex.EncodeToString(sum[:]), nil
}
func (h *Handler) createInvitation(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		http.Error(w, "portal database is unavailable", http.StatusServiceUnavailable)
		return
	}
	uid, cid, ok := portalUser(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var in newInvitation
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON", http.StatusBadRequest)
		return
	}
	id, token, err := h.asked(r.Context(), cid, uid, in)
	if invalid := (*shared.ValidationError)(nil); errors.As(err, &invalid) {
		http.Error(w, invalid.Error(), http.StatusBadRequest)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	answer := map[string]any{"id": id, "email": in.address(), "portal_type": in.PortalType, "expires_in_hours": in.hours()}
	// Whoever holds the token becomes the invited person, so it goes to them alone if that is possible.
	if h.mails() {
		if err := h.send(r.Context(), cid, id, in, token); err != nil {
			shared.WriteErrorStatus(w, http.StatusBadGateway, err)
			return
		}
		answer["sent"] = true
	} else {
		answer["token"] = token
	}
	portalJSON(w, answer)
}

func (h *Handler) acceptInvitation(w http.ResponseWriter, r *http.Request) {
	if h.pool == nil {
		http.Error(w, "portal database is unavailable", http.StatusServiceUnavailable)
		return
	}
	var in struct{ Token, Password string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Password) < 12 || len(in.Password) > maxPassword {
		http.Error(w, "Kata sandi 12 sampai 72 karakter / token and password of at least 12 characters are required, 72 at most", http.StatusBadRequest)
		return
	}
	if signin.Published(in.Password) {
		http.Error(w, signin.PublishedText, http.StatusBadRequest)
		return
	}
	sum := sha256.Sum256([]byte(in.Token))
	hash := hex.EncodeToString(sum[:])
	tx, err := h.pool.Begin(r.Context())
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	defer func() { _ = tx.Rollback(r.Context()) }()
	var inv struct {
		ID, CompanyID                  int64
		Email, DisplayName, PortalType string
		CustomerID, SupplierID         *int64
	}
	err = tx.QueryRow(r.Context(), `SELECT id,company_id,email,display_name,portal_type,customer_id,supplier_id FROM portal_invitations WHERE token_hash=$1 AND accepted_at IS NULL AND expires_at>NOW() AND failed_attempts<$2 FOR UPDATE`, hash, maxInvitationAttempts).Scan(&inv.ID, &inv.CompanyID, &inv.Email, &inv.DisplayName, &inv.PortalType, &inv.CustomerID, &inv.SupplierID)
	if err != nil {
		http.Error(w, "Undangan ini tidak berlaku lagi / invalid or expired invitation", http.StatusBadRequest)
		return
	}
	uid, err := h.invitedUser(r.Context(), tx, inv.Email, inv.DisplayName, in.Password, shared.ClientNetwork(r.RemoteAddr))
	if errors.Is(err, errInvitedAccount) {
		// Kept although the acceptance fails: an invitation must not be a way to
		// try passwords.
		if _, err := tx.Exec(r.Context(), `UPDATE portal_invitations SET failed_attempts=failed_attempts+1 WHERE id=$1`, inv.ID); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		if err := tx.Commit(r.Context()); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		http.Error(w, "Email ini sudah mempunyai akun; pakai kata sandi akun itu / this email already has an account; accept with that account's password", http.StatusConflict)
		return
	}
	if errors.Is(err, errChooseFirst) {
		http.Error(w, "Masuk sekali dan pilih kata sandi Anda sendiri, lalu terima undangan dengan itu / sign in once and choose your own password, then accept the invitation with it", http.StatusConflict)
		return
	}
	if errors.Is(err, signin.ErrTooManyAttempts) || errors.Is(err, signin.ErrNetworkBusy) {
		shared.WriteErrorStatus(w, http.StatusTooManyRequests, err)
		return
	}
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	if err := h.mayJoin(r.Context(), tx, uid, inv.CompanyID); errors.Is(err, errBound) {
		http.Error(w, errBound.Error(), http.StatusConflict)
		return
	} else if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	_, err = tx.Exec(r.Context(), `INSERT INTO portal_users(company_id,user_id,portal_type,customer_id,supplier_id) VALUES($1,$2,$3,$4,$5) ON CONFLICT(user_id,portal_type,company_id) DO UPDATE SET customer_id=EXCLUDED.customer_id,supplier_id=EXCLUDED.supplier_id,active=TRUE`, inv.CompanyID, uid, inv.PortalType, inv.CustomerID, inv.SupplierID)
	if err != nil {
		shared.WriteErrorStatus(w, 400, err)
		return
	}
	if _, err = tx.Exec(r.Context(), `UPDATE portal_invitations SET accepted_at=NOW() WHERE id=$1`, inv.ID); err == nil {
		// An earlier mail that arrives late must not open again what staff have closed since.
		err = dropInvitations(r.Context(), tx, inv.CompanyID, inv.PortalType, inv.Email)
	}
	var address string
	if err == nil {
		err = tx.QueryRow(r.Context(), `SELECT email FROM users WHERE id=$1`, uid).Scan(&address)
	}
	if err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	if err = tx.Commit(r.Context()); err != nil {
		shared.WriteErrorStatus(w, 500, err)
		return
	}
	portalJSON(w, map[string]any{"user_id": uid, "email": address, "portal_type": inv.PortalType})
}

// portalUser returns the user and the company they work in, for what staff do
// in the portal. Customers, suppliers and employees go through access.
func portalUser(r *http.Request) (int64, int64, bool) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		return 0, 0, false
	}
	uid, err := strconv.ParseInt(sess.User(), 10, 64)
	if err != nil || uid <= 0 {
		return 0, 0, false
	}
	cid, err := strconv.ParseInt(sess.Get("company_id"), 10, 64)
	if err != nil || cid <= 0 {
		return 0, 0, false
	}
	return uid, cid, true
}

// access returns the user, the company and the customer, supplier or employee
// they are there. Anyone who is none gets shared.ErrUnauthorized.
func (h *Handler) access(r *http.Request, kind string) (userID, companyID, partyID int64, err error) {
	userID, err = portalUserID(r)
	if err != nil {
		return 0, 0, 0, err
	}
	companies, err := h.portalCompanies(r, userID, kind)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, company := range companies {
		party, err := h.partyIn(r.Context(), userID, company, kind)
		if err != nil {
			return 0, 0, 0, err
		}
		if party > 0 {
			return userID, company, party, nil
		}
	}
	return 0, 0, 0, shared.ErrUnauthorized
}

// partyIn returns the id under which the user is known to the company, or 0.
func (h *Handler) partyIn(ctx context.Context, userID, companyID int64, kind string) (int64, error) {
	if kind == "EMPLOYEE" && h.resolveEmployee != nil {
		return h.resolveEmployee(ctx, userID, companyID)
	}
	if h.pool == nil {
		return 0, nil
	}
	query := map[string]string{
		"CUSTOMER": `SELECT c.id FROM portal_users pu JOIN customers c ON c.id=pu.customer_id AND c.company_id=pu.company_id WHERE pu.user_id=$1 AND pu.company_id=$2 AND pu.portal_type='CUSTOMER' AND pu.active`,
		"SUPPLIER": `SELECT s.id FROM portal_users pu JOIN suppliers s ON s.id=pu.supplier_id AND s.company_id=pu.company_id WHERE pu.user_id=$1 AND pu.company_id=$2 AND pu.portal_type='SUPPLIER' AND pu.active`,
		"EMPLOYEE": `SELECT id FROM hr_employees WHERE user_id=$1 AND company_id=$2 AND status='ACTIVE'`,
	}[kind]
	if query == "" {
		return 0, nil
	}
	var id int64
	err := h.pool.QueryRow(ctx, query, userID, companyID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

func portalJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}
func (h *Handler) customer(w http.ResponseWriter, r *http.Request) {
	_, cid, id, err := h.access(r, "CUSTOMER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT i.number,i.total::float8,i.status FROM ar_invoices i JOIN customers c ON c.id=i.customer_id WHERE i.customer_id=$1 AND c.company_id=$2 AND (i.status::text IN ('POSTED','PAID') OR i.status::text='VOID' AND i.posted_at IS NOT NULL) ORDER BY i.id DESC LIMIT 100`, id, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type invoice struct {
		Number string  `json:"number"`
		Total  float64 `json:"total"`
		Status string  `json:"status"`
	}
	invoices := []invoice{}
	for rows.Next() {
		var x invoice
		if err := rows.Scan(&x.Number, &x.Total, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		invoices = append(invoices, x)
	}
	portalJSON(w, map[string]any{"portal": "customer", "company_id": cid, "customer_id": id, "invoices": invoices, "internal_routes": "unavailable"})
}
func (h *Handler) supplier(w http.ResponseWriter, r *http.Request) {
	_, cid, id, err := h.access(r, "SUPPLIER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT i.number,i.total::float8,i.status FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id WHERE i.supplier_id=$1 AND s.company_id=$2 AND (i.status::text IN ('POSTED','PAID') OR i.status::text='VOID' AND i.posted_at IS NOT NULL) ORDER BY i.id DESC LIMIT 100`, id, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type invoice struct {
		Number string  `json:"number"`
		Total  float64 `json:"total"`
		Status string  `json:"status"`
	}
	invoices := []invoice{}
	for rows.Next() {
		var x invoice
		if err := rows.Scan(&x.Number, &x.Total, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		invoices = append(invoices, x)
	}
	portalJSON(w, map[string]any{"portal": "supplier", "company_id": cid, "supplier_id": id, "invoices": invoices, "internal_routes": "unavailable"})
}
func (h *Handler) employee(w http.ResponseWriter, r *http.Request) {
	uid, cid, employeeID, err := h.access(r, "EMPLOYEE")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	// timesheets.employee_id references users(id) (000055), so timesheets are
	// keyed by the session user; employee_id in the response is the resolved
	// hr_employees id.
	rows, err := h.pool.Query(r.Context(), `SELECT id,project_id,task_id,work_date::text,hours::float8,status FROM timesheets WHERE company_id=$1 AND employee_id=$2 ORDER BY work_date DESC LIMIT 100`, cid, uid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type sheet struct {
		ID, ProjectID, TaskID int64
		WorkDate              string `json:"work_date"`
		Hours                 float64
		Status                string
	}
	sheets := []sheet{}
	for rows.Next() {
		var x sheet
		if err := rows.Scan(&x.ID, &x.ProjectID, &x.TaskID, &x.WorkDate, &x.Hours, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		sheets = append(sheets, x)
	}
	portalJSON(w, map[string]any{"portal": "employee", "company_id": cid, "employee_id": employeeID, "user_id": uid, "timesheets": sheets, "internal_routes": "unavailable"})
}

func (h *Handler) customerOrders(w http.ResponseWriter, r *http.Request) {
	_, cid, customerID, err := h.access(r, "CUSTOMER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT o.id,o.doc_number,o.order_date::text,o.status::text,o.currency,o.total_amount,COALESCE(string_agg(d.status::text,',' ORDER BY d.id),'') FROM sales_orders o LEFT JOIN delivery_orders d ON d.sales_order_id=o.id WHERE o.company_id=$1 AND o.customer_id=$2 AND o.status<>'DRAFT' AND (o.status<>'CANCELLED' OR o.confirmed_at IS NOT NULL) GROUP BY o.id ORDER BY o.id DESC LIMIT 100`, cid, customerID)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type order struct {
		ID                             int64 `json:"id"`
		Number, Date, Status, Currency string
		Total                          float64
		DeliveryStatus                 string `json:"delivery_status"`
	}
	items := []order{}
	for rows.Next() {
		var x order
		if err := rows.Scan(&x.ID, &x.Number, &x.Date, &x.Status, &x.Currency, &x.Total, &x.DeliveryStatus); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "customer", "orders": items, "internal_routes": "unavailable"})
}

func (h *Handler) customerPayments(w http.ResponseWriter, r *http.Request) {
	_, cid, customerID, err := h.access(r, "CUSTOMER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT p.number,p.amount,p.paid_at::text,p.method FROM ar_payments p LEFT JOIN ar_invoices i ON i.id=p.ar_invoice_id JOIN customers c ON c.id=COALESCE(p.customer_id,i.customer_id) WHERE c.id=$1 AND c.company_id=$2 AND p.opening_id IS NULL ORDER BY p.paid_at DESC LIMIT 100`, customerID, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type payment struct {
		Number, Date, Method string
		Amount               float64
	}
	items := []payment{}
	for rows.Next() {
		var x payment
		if err := rows.Scan(&x.Number, &x.Amount, &x.Date, &x.Method); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "customer", "payments": items, "internal_routes": "unavailable"})
}

func (h *Handler) employeePayslips(w http.ResponseWriter, r *http.Request) {
	uid, cid, _, err := h.access(r, "EMPLOYEE")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT p.id,p.document_key,p.generated_at::text,l.net_pay FROM payroll_payslips p JOIN payroll_run_lines l ON l.id=p.run_line_id JOIN payroll_runs r ON r.id=l.run_id AND r.status='POSTED' JOIN hr_employees e ON e.id=l.employee_id WHERE e.user_id=$1 AND e.company_id=$2 ORDER BY p.generated_at DESC LIMIT 100`, uid, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type slip struct {
		ID                       int64 `json:"id"`
		DocumentKey, GeneratedAt string
		NetPay                   float64
	}
	items := []slip{}
	for rows.Next() {
		var x slip
		if err := rows.Scan(&x.ID, &x.DocumentKey, &x.GeneratedAt, &x.NetPay); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "employee", "payslips": items, "internal_routes": "unavailable"})
}

// employeePayslip prints a payslip for the person whose it is. It needs no permission of its own.
func (h *Handler) employeePayslip(w http.ResponseWriter, r *http.Request) {
	uid, company, _, err := h.access(r, "EMPLOYEE")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if h.payslip == nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	pdf, err := h.payslip(r.Context(), company, id, uid)
	switch {
	case errors.Is(err, shared.ErrNotFound):
		http.NotFound(w, r)
	case err != nil:
		slog.Error("print a payslip for the portal", slog.Int64("payslip_id", id), slog.Any("error", err))
		http.Error(w, "Slip gaji tidak dapat dicetak sekarang / The payslip cannot be printed now", http.StatusBadGateway)
	default:
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Disposition", "inline; filename=payslip.pdf")
		_, _ = w.Write(pdf)
	}
}

func (h *Handler) employeeLeave(w http.ResponseWriter, r *http.Request) {
	if h.leave != nil {
		h.employeeLeaveList(w, r)
		return
	}
	uid, cid, _, err := h.access(r, "EMPLOYEE")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT l.id,t.code,l.start_date::text,l.end_date::text,l.days,l.status FROM hr_leave_requests l JOIN hr_employees e ON e.id=l.employee_id JOIN hr_leave_types t ON t.id=l.leave_type_id WHERE e.user_id=$1 AND e.company_id=$2 ORDER BY l.start_date DESC LIMIT 100`, uid, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type leave struct {
		ID                       int64 `json:"id"`
		Type, Start, End, Status string
		Days                     float64
	}
	items := []leave{}
	for rows.Next() {
		var x leave
		if err := rows.Scan(&x.ID, &x.Type, &x.Start, &x.End, &x.Days, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "employee", "leave": items, "internal_routes": "unavailable"})
}

func (h *Handler) employeeAttendance(w http.ResponseWriter, r *http.Request) {
	uid, cid, _, err := h.access(r, "EMPLOYEE")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT a.attendance_date::text,a.check_in,a.check_out,a.status FROM hr_attendance a JOIN hr_employees e ON e.id=a.employee_id WHERE e.user_id=$1 AND e.company_id=$2 ORDER BY a.attendance_date DESC LIMIT 100`, uid, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type attendance struct {
		Date, Status      string
		CheckIn, CheckOut *time.Time
	}
	items := []attendance{}
	for rows.Next() {
		var x attendance
		if err := rows.Scan(&x.Date, &x.CheckIn, &x.CheckOut, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "employee", "attendance": items, "internal_routes": "unavailable"})
}

func (h *Handler) customerCreditNotes(w http.ResponseWriter, r *http.Request) {
	_, cid, customerID, err := h.access(r, "CUSTOMER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT n.number,n.total::float8,n.status FROM ar_credit_notes n JOIN customers c ON c.id=n.customer_id WHERE n.customer_id=$1 AND c.company_id=$2 AND (n.status::text IN ('POSTED','PAID') OR n.status::text='VOID' AND n.posted_at IS NOT NULL) ORDER BY n.id DESC LIMIT 100`, customerID, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type note struct {
		Number string  `json:"number"`
		Total  float64 `json:"total"`
		Status string  `json:"status"`
	}
	items := []note{}
	for rows.Next() {
		var x note
		if err := rows.Scan(&x.Number, &x.Total, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "customer", "credit_notes": items, "internal_routes": "unavailable"})
}

func (h *Handler) supplierOrders(w http.ResponseWriter, r *http.Request) {
	_, cid, supplierID, err := h.access(r, "SUPPLIER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT p.number,p.status,p.currency FROM pos p JOIN suppliers s ON s.id=p.supplier_id WHERE p.supplier_id=$1 AND s.company_id=$2 AND p.status IN ('APPROVED','CLOSED') ORDER BY p.id DESC LIMIT 100`, supplierID, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type order struct{ Number, Status, Currency string }
	items := []order{}
	for rows.Next() {
		var x order
		if err := rows.Scan(&x.Number, &x.Status, &x.Currency); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "supplier", "orders": items, "internal_routes": "unavailable"})
}

func (h *Handler) supplierDeliveries(w http.ResponseWriter, r *http.Request) {
	_, cid, supplierID, err := h.access(r, "SUPPLIER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT g.number,g.status,g.received_at::text,g.warehouse_id FROM grns g JOIN suppliers s ON s.id=g.supplier_id WHERE g.supplier_id=$1 AND s.company_id=$2 AND g.status='POSTED' ORDER BY g.id DESC LIMIT 100`, supplierID, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type delivery struct {
		Number, Status, ReceivedAt string
		WarehouseID                int64 `json:"warehouse_id"`
	}
	items := []delivery{}
	for rows.Next() {
		var x delivery
		if err := rows.Scan(&x.Number, &x.Status, &x.ReceivedAt, &x.WarehouseID); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "supplier", "deliveries": items, "internal_routes": "unavailable"})
}

func (h *Handler) uploadCustomerDocument(w http.ResponseWriter, r *http.Request) {
	h.uploadDocument(w, r, "CUSTOMER")
}
func (h *Handler) uploadSupplierDocument(w http.ResponseWriter, r *http.Request) {
	h.uploadDocument(w, r, "SUPPLIER")
}
func (h *Handler) uploadDocument(w http.ResponseWriter, r *http.Request, kind string) {
	uid, cid, _, err := h.access(r, kind)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	if err := r.ParseMultipartForm(10 << 20); err != nil {
		http.Error(w, "Dokumen paling besar 10 MB / multipart form must be <= 10 MB", http.StatusBadRequest)
		return
	}
	defer shared.RemoveUploads(r)
	// Another company may have been chosen since the page was opened, or this one has closed the access.
	if named := r.FormValue("company_id"); named != "" && named != strconv.FormatInt(cid, 10) {
		http.Error(w, "Halaman ini milik perusahaan lain; muat ulang, lalu kirim lagi / This page belongs to another company; reload it and send the document again", http.StatusConflict)
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "Pilih dokumennya / file is required", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, 10<<20+1))
	if err != nil || len(content) > 10<<20 {
		http.Error(w, "Dokumen paling besar 10 MB / file must be <= 10 MB", http.StatusBadRequest)
		return
	}
	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if h.docs != nil {
		var classID int64
		if err := h.docs.Prepare(r.Context(), cid, uid); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}
		if err := h.pool.QueryRow(r.Context(), `SELECT id FROM document_classifications WHERE company_id=$1 AND active ORDER BY code='INTERNAL' DESC,sort_order,id LIMIT 1`, cid).Scan(&classID); err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}

		var catID int64
		err := h.pool.QueryRow(r.Context(), `SELECT id FROM document_categories WHERE company_id = $1 AND code = 'PORTAL'`, cid).Scan(&catID)
		if err != nil {
			_ = h.pool.QueryRow(r.Context(), `INSERT INTO document_categories (company_id, code, name, created_by) VALUES ($1, 'PORTAL', 'Portal Uploads', $2) ON CONFLICT DO NOTHING RETURNING id`, cid, uid).Scan(&catID)
			if catID == 0 {
				_ = h.pool.QueryRow(r.Context(), `SELECT id FROM document_categories WHERE company_id = $1 AND code = 'PORTAL'`, cid).Scan(&catID)
			}
		}

		docReq := documents.CreateDocumentRequest{
			CompanyID:        cid,
			Title:            header.Filename,
			Description:      "Uploaded via portal: " + kind,
			CategoryID:       catID,
			ClassificationID: classID,
			OwnerID:          uid,
			ActorID:          uid,
		}
		doc, err := h.docs.CreateWithFile(r.Context(), docReq, bytes.NewReader(content), int64(len(content)), contentType, header.Filename, "Initial upload")
		if errors.Is(err, documents.ErrFileType) || errors.Is(err, documents.ErrFileSize) {
			shared.WriteErrorStatus(w, http.StatusUnprocessableEntity, err)
			return
		}
		if err != nil {
			shared.WriteErrorStatus(w, 500, err)
			return
		}

		portalJSON(w, map[string]any{"id": doc.ID, "filename": header.Filename, "content_type": contentType})
		return
	}

	var id int64
	if err := h.pool.QueryRow(r.Context(), `INSERT INTO portal_documents(company_id,user_id,portal_type,filename,content_type,content) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, cid, uid, kind, header.Filename, contentType, content).Scan(&id); err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	portalJSON(w, map[string]any{"id": id, "filename": header.Filename, "content_type": contentType})
}

func (h *Handler) supplierDebitNotes(w http.ResponseWriter, r *http.Request) {
	_, cid, supplierID, err := h.access(r, "SUPPLIER")
	if err != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	rows, err := h.pool.Query(r.Context(), `SELECT n.number,n.total::float8,n.status FROM ap_debit_notes n JOIN suppliers s ON s.id=n.supplier_id WHERE n.supplier_id=$1 AND s.company_id=$2 AND (n.status::text IN ('POSTED','PAID') OR n.status::text='VOID' AND n.posted_at IS NOT NULL) ORDER BY n.id DESC LIMIT 100`, supplierID, cid)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	defer rows.Close()
	type note struct {
		Number string  `json:"number"`
		Total  float64 `json:"total"`
		Status string  `json:"status"`
	}
	items := []note{}
	for rows.Next() {
		var x note
		if err := rows.Scan(&x.Number, &x.Total, &x.Status); err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		items = append(items, x)
	}
	portalJSON(w, map[string]any{"portal": "supplier", "debit_notes": items, "internal_routes": "unavailable"})
}
