package portal

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

// column is a heading of a list. Its kind decides how the values are written: text, state, day, moment,
// number, money or file.
type column struct{ Title, Kind string }

// cell is a value of a list.
type cell struct {
	Kind, Currency string
	Value          any
}

// kindPay is a column with the invoice that can be paid online, or zero.
const kindPay = "pay"

// list is what a customer, a supplier or an employee can look at. Its query gets the company and the
// customer, supplier or employee. It returns a value for each column and, at the end, the currency of the
// amounts in the row.
type list struct {
	Kind, Name, Title string
	Columns           []column
	query             string
	byUser            bool // the query gets the user in place of the employee
	Rows              [][]cell
}

var (
	columnNumber = column{"Nomor / Number", "text"}
	columnDate   = column{"Tanggal / Date", "day"}
	columnDue    = column{"Jatuh tempo / Due", "day"}
	columnState  = column{"Status", "state"}
	columnAmount = column{"Jumlah / Amount", "money"}
)

// lists are in the order of the menu. Nobody outside sees a draft, nor one that was dropped: cancelled or
// voided papers are shown only if they had been sent.
var lists = []list{
	{Kind: "CUSTOMER", Name: "invoices", Title: "Faktur / Invoices", Columns: []column{columnNumber, columnDate, columnDue, columnState, columnAmount, {"Belum dibayar / Unpaid", "money"}, {"Bayar / Pay", kindPay}},
		query: `SELECT x.number,x.sent,x.due,CASE WHEN x.open>0 AND x.received THEN 'RECEIVED' ELSE x.status END,x.total,x.open,CASE WHEN x.open>0 AND NOT x.received THEN x.id ELSE 0 END,x.currency FROM (
				SELECT i.id,i.number,(COALESCE(i.posted_at,i.created_at) AT TIME ZONE 'Asia/Jakarta')::date AS sent,(i.due_at AT TIME ZONE 'Asia/Jakarta')::date AS due,CASE i.status WHEN 'POSTED' THEN 'UNPAID' ELSE i.status END AS status,i.total::float8 AS total,
					CASE WHEN i.status='POSTED' THEN GREATEST(i.total-COALESCE((SELECT SUM(a.amount) FROM ar_payment_allocations a WHERE a.ar_invoice_id=i.id),0)-COALESCE((SELECT SUM(n.amount) FROM ar_credit_note_allocations n WHERE n.ar_invoice_id=i.id),0),0) ELSE 0 END::float8 AS open,i.currency::text AS currency,
					EXISTS (SELECT 1 FROM payment_intents o WHERE o.company_id=$1 AND o.source_type='ar_invoice' AND o.source_id=i.id AND o.status IN ('AUTHORIZED','CAPTURED','SETTLED','PARTIALLY_REFUNDED','DISPUTED') AND NOT EXISTS (SELECT 1 FROM ar_payments p WHERE p.company_id=$1 AND starts_with(p.number,'PAY-ONL-'||o.provider_reference))) AS received
				FROM ar_invoices i JOIN customers c ON c.id=i.customer_id AND c.company_id=$1 WHERE i.customer_id=$2 AND (i.status::text IN ('POSTED','PAID') OR i.status::text='VOID' AND i.posted_at IS NOT NULL) ORDER BY i.id DESC LIMIT 200) x ORDER BY x.id DESC`},
	{Kind: "CUSTOMER", Name: "orders", Title: "Pesanan / Orders", Columns: []column{columnNumber, columnDate, columnState, {"Pengiriman / Delivery", "state"}, columnAmount},
		query: `SELECT o.doc_number,o.order_date,o.status::text,COALESCE((SELECT d.status::text FROM delivery_orders d WHERE d.sales_order_id=o.id AND d.status<>'CANCELLED' ORDER BY d.id DESC LIMIT 1),''),o.total_amount::float8,o.currency::text
			FROM sales_orders o WHERE o.company_id=$1 AND o.customer_id=$2 AND o.status<>'DRAFT' AND (o.status<>'CANCELLED' OR o.confirmed_at IS NOT NULL) ORDER BY o.id DESC LIMIT 200`},
	{Kind: "CUSTOMER", Name: "payments", Title: "Pembayaran / Payments", Columns: []column{columnNumber, columnDate, {"Cara / Method", "text"}, columnAmount},
		query: `SELECT p.number,(p.paid_at AT TIME ZONE 'Asia/Jakarta')::date,COALESCE(p.method,''),p.amount::float8,p.currency::text
			FROM ar_payments p LEFT JOIN ar_invoices i ON i.id=p.ar_invoice_id JOIN customers c ON c.id=COALESCE(p.customer_id,i.customer_id) AND c.company_id=$1 WHERE c.id=$2 AND p.opening_id IS NULL ORDER BY p.id DESC LIMIT 200`},
	{Kind: "CUSTOMER", Name: "credit-notes", Title: "Nota kredit / Credit notes", Columns: []column{columnNumber, columnDate, columnState, columnAmount},
		query: `SELECT n.number,(COALESCE(n.posted_at,n.created_at) AT TIME ZONE 'Asia/Jakarta')::date,n.status::text,n.total::float8,n.currency::text
			FROM ar_credit_notes n JOIN customers c ON c.id=n.customer_id AND c.company_id=$1 WHERE n.customer_id=$2 AND (n.status::text IN ('POSTED','PAID') OR n.status::text='VOID' AND n.posted_at IS NOT NULL) ORDER BY n.id DESC LIMIT 200`},
	{Kind: "SUPPLIER", Name: "purchase-orders", Title: "Pesanan kami / Our orders", Columns: []column{columnNumber, {"Diharapkan tiba / Expected on", "day"}, columnState, columnAmount},
		query: `SELECT p.number,p.expected_date,CASE p.status WHEN 'APPROVED' THEN 'OPEN' ELSE p.status END,COALESCE((SELECT SUM(COALESCE(l.written_qty*l.written_price,l.qty*l.price)) FROM po_lines l WHERE l.po_id=p.id),0)::float8,p.currency::text
			FROM pos p JOIN suppliers s ON s.id=p.supplier_id AND s.company_id=$1 WHERE p.supplier_id=$2 AND p.status IN ('APPROVED','CLOSED') ORDER BY p.id DESC LIMIT 200`},
	{Kind: "SUPPLIER", Name: "receipts", Title: "Barang yang kami terima / Goods we received", Columns: []column{columnNumber, {"Diterima / Received", "day"}, {"Gudang / Warehouse", "text"}, columnState},
		query: `SELECT g.number,(g.received_at AT TIME ZONE 'Asia/Jakarta')::date,COALESCE(w.name,''),g.status,''
			FROM grns g JOIN suppliers s ON s.id=g.supplier_id AND s.company_id=$1 LEFT JOIN warehouses w ON w.id=g.warehouse_id WHERE g.supplier_id=$2 AND g.status='POSTED' ORDER BY g.id DESC LIMIT 200`},
	{Kind: "SUPPLIER", Name: "supplier-invoices", Title: "Tagihan Anda / Your invoices", Columns: []column{{"Nomor kami / Our number", "text"}, {"Nomor Anda / Your number", "text"}, columnDue, columnState, columnAmount},
		query: `SELECT i.number,COALESCE(i.supplier_document_number,''),(i.due_at AT TIME ZONE 'Asia/Jakarta')::date,i.status,i.total::float8,i.currency::text
			FROM ap_invoices i JOIN suppliers s ON s.id=i.supplier_id AND s.company_id=$1 WHERE i.supplier_id=$2 AND (i.status::text IN ('POSTED','PAID') OR i.status::text='VOID' AND i.posted_at IS NOT NULL) ORDER BY i.id DESC LIMIT 200`},
	{Kind: "SUPPLIER", Name: "debit-notes", Title: "Nota debit / Debit notes", Columns: []column{columnNumber, columnDate, columnState, columnAmount},
		query: `SELECT n.number,(COALESCE(n.posted_at,n.created_at) AT TIME ZONE 'Asia/Jakarta')::date,n.status::text,n.total::float8,n.currency::text
			FROM ap_debit_notes n JOIN suppliers s ON s.id=n.supplier_id AND s.company_id=$1 WHERE n.supplier_id=$2 AND (n.status::text IN ('POSTED','PAID') OR n.status::text='VOID' AND n.posted_at IS NOT NULL) ORDER BY n.id DESC LIMIT 200`},
	{Kind: "EMPLOYEE", Name: "payslips", Title: "Slip gaji / Payslips", Columns: []column{{"Masa / Period", "text"}, {"Dibayar / Paid on", "day"}, {"Diterima / Received", "money"}, {"Slip / Payslip", "file"}},
		query: `SELECT p.code,p.pay_date,l.net_pay::float8,s.id,(SELECT c.base_currency::text FROM companies c WHERE c.id=r.company_id)
			FROM payroll_payslips s JOIN payroll_run_lines l ON l.id=s.run_line_id JOIN payroll_runs r ON r.id=l.run_id AND r.status='POSTED' AND r.company_id=$1 JOIN payroll_periods p ON p.id=r.period_id WHERE l.employee_id=$2 ORDER BY p.pay_date DESC,s.id DESC LIMIT 120`},
	{Kind: "EMPLOYEE", Name: "attendance", Title: "Kehadiran / Attendance", Columns: []column{columnDate, {"Masuk / In", "moment"}, {"Keluar / Out", "moment"}, columnState},
		query: `SELECT a.attendance_date,a.check_in,a.check_out,a.status,'' FROM hr_attendance a JOIN hr_employees e ON e.id=a.employee_id AND e.company_id=$1 WHERE a.employee_id=$2 ORDER BY a.attendance_date DESC LIMIT 200`},
	// Hours are kept by user, not by employee (000055).
	{Kind: "EMPLOYEE", Name: "timesheets", byUser: true, Title: "Jam proyek / Project hours", Columns: []column{columnDate, {"Proyek / Project", "text"}, {"Jam / Hours", "number"}, columnState},
		query: `SELECT t.work_date,p.name,t.hours::float8,t.status,'' FROM timesheets t JOIN projects p ON p.id=t.project_id WHERE t.company_id=$1 AND t.employee_id=$2 ORDER BY t.work_date DESC,t.id DESC LIMIT 200`},
}

// states are the states of documents in the words of people outside.
var states = map[string]string{
	"UNPAID": "Belum lunas / Unpaid", "RECEIVED": "Pembayaran diterima, sedang dicatat / Payment received, being recorded", "POSTED": "Tercatat / Recorded", "PAID": "Lunas / Paid", "VOID": "Dibatalkan / Void", "CANCELLED": "Dibatalkan / Cancelled",
	"CONFIRMED": "Dikonfirmasi / Confirmed", "PROCESSING": "Diproses / In progress", "COMPLETED": "Selesai / Completed", "OPEN": "Terbuka / Open", "CLOSED": "Selesai / Closed",
	"DRAFT": "Disiapkan / Being prepared", "IN_TRANSIT": "Dalam perjalanan / On its way", "DELIVERED": "Terkirim / Delivered",
	"PRESENT": "Hadir / Present", "ABSENT": "Tidak hadir / Absent", "LEAVE": "Cuti / Leave",
	"SUBMITTED": "Diajukan / Submitted", "APPROVED": "Disetujui / Approved", "REJECTED": "Ditolak / Rejected", "LOCKED": "Dikunci / Locked",
}

// read fills a list in.
func (h *Handler) read(ctx context.Context, l list, company, party, user int64) (list, error) {
	if l.byUser {
		party = user
	}
	rows, err := h.pool.Query(ctx, l.query, company, party)
	if err != nil {
		return l, err
	}
	l.Rows, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) ([]cell, error) {
		values, err := row.Values()
		if err != nil {
			return nil, err
		}
		if len(values) != len(l.Columns)+1 {
			return nil, fmt.Errorf("portal: %s has %d columns and %d values", l.Name, len(l.Columns), len(values))
		}
		currency, _ := values[len(l.Columns)].(string)
		cells := make([]cell, len(l.Columns))
		for i, c := range l.Columns {
			cells[i] = cell{Kind: c.Kind, Currency: currency, Value: values[i]}
			if state, ok := values[i].(string); ok && c.Kind == "state" && states[state] != "" {
				cells[i].Value = states[state]
			}
		}
		return cells, nil
	})
	return l, err
}

// section is an entry of the menu of the portal. Company is set if it is another one than the rest.
type section struct{ Name, Title, Company string }

// request is a request for quotation that a supplier can answer.
type request struct {
	ID       int64
	Number   string
	Due      time.Time
	Currency string
	Terms    string
	Goods    string
	Offer    *float64 // the last one
	Open     bool
}

// upload is a document that somebody sent through the portal.
type upload struct {
	Title, Status string
	At            time.Time
}

type portalPage struct {
	Memberships          []membership
	CompanyID            int64
	Company, Name, Phone string
	Sections             []section
	Current              string // the section that is open
	View, UploadTo       string // how it is shown
	Thread               string // of the messages that are shown
	List                 *list
	Ways                 []PaymentWay // to pay the invoices of the list
	Messages             []chatMessage
	Requests             []request
	Uploads              []upload
}

const (
	viewHR       = "hr"
	viewMessages = "messages" // or "messages:customer" and "messages:supplier" for whoever is both
	viewUploads  = "documents"
	viewRequests = "requests"
	viewProfile  = "profile"
)

// app is the page of customers, suppliers and employees. It shows one thing at a time.
func (h *Handler) app(w http.ResponseWriter, r *http.Request) {
	token := shared.CSRFTokenFromContext(r.Context())
	var flash *shared.FlashMessage
	if h.csrf != nil {
		if sess := shared.SessionFromContext(r.Context()); sess != nil {
			flash = sess.PopFlash()
			if t, err := h.csrf.EnsureToken(r.Context(), sess); err == nil {
				token = t
			}
		}
	}
	page, err := h.page(r)
	if err != nil {
		slog.Error("portal page", slog.Any("error", err))
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
		return
	}
	if err := h.templates.Render(w, "pages/portal_app.html", view.TemplateData{Title: "Portal", CSRFToken: token, Flash: flash, Data: page}); err != nil {
		shared.WriteErrorStatus(w, http.StatusInternalServerError, err)
	}
}

func (h *Handler) page(r *http.Request) (page portalPage, err error) {
	user, err := portalUserID(r)
	if err != nil {
		return page, nil // the template says that there is nothing
	}
	if page.Memberships, err = h.memberships(r, user); err != nil {
		return page, err
	}
	if page.CompanyID, err = h.openPortal(r); err != nil || page.CompanyID == 0 {
		return page, err
	}
	// Customer and supplier in the company that the page is about, employee where they are employed.
	type role struct{ company, party int64 }
	roles := map[string]role{}
	for _, kind := range []string{"CUSTOMER", "SUPPLIER"} {
		party, err := h.partyIn(r.Context(), user, page.CompanyID, kind)
		if err != nil {
			return page, err
		}
		if party > 0 {
			roles[kind] = role{page.CompanyID, party}
		}
	}
	if _, company, party, err := h.access(r, "EMPLOYEE"); err == nil {
		roles["EMPLOYEE"] = role{company, party}
	} else if !errors.Is(err, shared.ErrUnauthorized) {
		return page, err
	}
	customer, buys := roles["CUSTOMER"]
	supplier, sells := roles["SUPPLIER"]
	employee, works := roles["EMPLOYEE"]
	names := map[int64]string{}
	if h.pool != nil {
		if err := h.pool.QueryRow(r.Context(), `SELECT COALESCE(name,''),COALESCE(phone,'') FROM users WHERE id=$1`, user).Scan(&page.Name, &page.Phone); err != nil {
			return page, err
		}
		companies, err := collect[membership](r.Context(), h, `SELECT id,name FROM companies WHERE id=ANY($1)`, []int64{page.CompanyID, employee.company})
		if err != nil {
			return page, err
		}
		for _, c := range companies {
			names[c.CompanyID] = c.Company
		}
	}
	page.Company = names[page.CompanyID]
	add := func(name, title string) { page.Sections = append(page.Sections, section{Name: name, Title: title}) }
	if works {
		add(viewHR, "Cuti dan klaim / Leave and claims")
	}
	if h.pool != nil {
		for _, l := range lists {
			if _, ok := roles[l.Kind]; ok {
				add(l.Name, l.Title)
			}
		}
		if sells && h.staffed {
			add(viewRequests, "Permintaan penawaran / Requests for quotation")
		}
		if buys || sells {
			add(viewUploads, "Dokumen / Documents")
		}
		switch {
		case !h.staffed:
		case buys && sells:
			add(viewMessages+":customer", "Pesan sebagai pelanggan / Messages as a customer")
			add(viewMessages+":supplier", "Pesan sebagai pemasok / Messages as a supplier")
		case buys:
			add(viewMessages+":customer", "Pesan / Messages")
		case sells:
			add(viewMessages+":supplier", "Pesan / Messages")
		}
		add(viewProfile, "Data Anda / Your details")
	}
	employed := func(name string) bool {
		return name == viewHR || slices.ContainsFunc(lists, func(l list) bool { return l.Name == name && l.Kind == "EMPLOYEE" })
	}
	if (buys || sells) && works && employee.company != page.CompanyID {
		for i := range page.Sections {
			if employed(page.Sections[i].Name) {
				page.Sections[i].Company = names[employee.company]
			}
		}
	}
	page.Current = page.Sections[0].Name
	for _, s := range page.Sections {
		if wanted := r.URL.Query().Get("view"); s.Name == wanted || wanted == viewMessages && strings.HasPrefix(s.Name, wanted) {
			page.Current = s.Name
			break
		}
	}
	page.View = page.Current
	if employed(page.View) {
		page.Company = names[employee.company]
	}
	switch page.View {
	case viewHR, viewProfile:
	case viewMessages + ":customer", viewMessages + ":supplier":
		conversation := chat{page.CompanyID, fmt.Sprintf("customer:%d", customer.party)}
		if page.View == viewMessages+":supplier" {
			conversation.thread = fmt.Sprintf("supplier:%d", supplier.party)
		}
		page.View, page.Thread = viewMessages, conversation.thread
		page.Messages, err = h.messages(r.Context(), conversation, user)
	case viewUploads:
		if page.UploadTo = "/portal/customer/documents"; !buys {
			page.UploadTo = "/portal/supplier/documents"
		}
		page.Uploads, err = h.uploads(r.Context(), page.CompanyID, user)
	case viewRequests:
		page.Requests, err = h.requests(r.Context(), supplier.company, supplier.party)
	default:
		i := slices.IndexFunc(lists, func(l list) bool { return l.Name == page.View })
		filled, failed := h.read(r.Context(), lists[i], roles[lists[i].Kind].company, roles[lists[i].Kind].party, user)
		if page.List, err = &filled, failed; err == nil {
			err = h.payable(r.Context(), &page)
		}
	}
	return page, err
}

// payable offers a way to pay for the invoices of a list, or takes the column for it away.
func (h *Handler) payable(ctx context.Context, page *portalPage) (err error) {
	i := slices.IndexFunc(page.List.Columns, func(c column) bool { return c.Kind == kindPay })
	if i < 0 {
		return nil
	}
	if h.payments != nil {
		if page.Ways, err = h.payments.Ways(ctx, page.CompanyID); err != nil {
			return err
		}
	}
	if len(page.Ways) == 0 {
		page.List.Columns = slices.Delete(slices.Clone(page.List.Columns), i, i+1)
		for j := range page.List.Rows {
			page.List.Rows[j] = slices.Delete(page.List.Rows[j], i, i+1)
		}
	}
	return nil
}

// uploads lists what somebody has sent to a company.
func (h *Handler) uploads(ctx context.Context, company, user int64) ([]upload, error) {
	rows, err := h.pool.Query(ctx, `SELECT d.title,d.status::text,d.created_at FROM documents d JOIN document_categories c ON c.id=d.category_id AND c.code='PORTAL' WHERE d.company_id=$1 AND d.created_by=$2
		UNION ALL SELECT filename,'',uploaded_at FROM portal_documents WHERE company_id=$1 AND user_id=$2 ORDER BY 3 DESC LIMIT 100`, company, user)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[upload])
}

// requests lists what a supplier was asked to quote: not a draft, nor one that was called off before it was issued.
func (h *Handler) requests(ctx context.Context, company, supplier int64) ([]request, error) {
	rows, err := h.pool.Query(ctx, `SELECT q.id,q.number,q.response_due_at,q.currency::text,COALESCE(q.commercial_terms,''),
			COALESCE((SELECT STRING_AGG(p.sku||' '||p.name||' × '||REPLACE(TRIM_SCALE(COALESCE(l.written_qty,l.quantity))::text,'.',',')||COALESCE(' '||l.written_unit,''),', ' ORDER BY l.line_order,l.id) FROM rfq_lines l JOIN products p ON p.id=l.product_id WHERE l.rfq_id=q.id),''),
			(SELECT n.proposed_price::float8 FROM portal_rfq_negotiations n WHERE n.rfq_id=q.id AND n.supplier_id=s.supplier_id ORDER BY n.id DESC LIMIT 1),
			q.status='ISSUED' AND q.response_due_at>NOW() AND s.status<>'DECLINED'
		FROM rfqs q JOIN rfq_suppliers s ON s.rfq_id=q.id AND s.supplier_id=$2 WHERE q.company_id=$1 AND q.issued_at IS NOT NULL ORDER BY q.id DESC LIMIT 100`, company, supplier)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[request])
}
