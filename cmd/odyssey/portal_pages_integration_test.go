//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// mails returns the emails that wait to be sent.
func (f *httpSuite) mails() []jobs.SendEmailPayload {
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: f.redis})
	defer func() { _ = inspector.Close() }()
	tasks, _ := inspector.ListPendingTasks(jobs.QueueDefault, asynq.PageSize(1000))
	var mails []jobs.SendEmailPayload
	for _, task := range tasks {
		var mail jobs.SendEmailPayload
		if task.Type == jobs.TaskTypeSendEmail && json.Unmarshal(task.Payload, &mail) == nil && strings.Contains(mail.To, f.suffix) {
			mails = append(mails, mail)
		}
	}
	return mails
}

// portal reads a view of the portal page.
func (c *sweepClient) portal(t *testing.T, view string) string {
	t.Helper()
	w := c.do(http.MethodGet, "/portal/app?view="+view, nil, nil)
	require.Equal(t, http.StatusOK, w.Code, view)
	require.Contains(t, w.Body.String(), "</html>", view)
	return w.Body.String()
}

// TestPortalInvitationByEmail follows an invitation from the page of staff to the first message.
func TestPortalInvitationByEmail(t *testing.T) {
	t.Setenv("APP_BASE_URL", "https://erp.example.test")
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	other, foreign, _ := f.company("B")
	f.user("manager", company, "portal.manage")
	f.user("clerk", company, "sales.order.view")
	f.user("stranger", other, "portal.manage")
	manager, clerk, stranger := f.signIn("manager"), f.signIn("clerk"), f.signIn("stranger")

	form := func(customer int64) url.Values {
		return url.Values{"email": {" " + strings.ToUpper(f.email("guest"))}, "display_name": {"Tamu"}, "party": {fmt.Sprintf("CUSTOMER:%d", customer)}}
	}
	require.Equal(t, http.StatusForbidden, clerk.do(http.MethodGet, "/portal/admin", nil, nil).Code)
	require.Equal(t, http.StatusForbidden, clerk.do(http.MethodPost, "/portal/admin/invite", form(customer), nil).Code)
	page := manager.do(http.MethodGet, "/portal/admin", nil, nil).Body.String()
	require.Contains(t, page, fmt.Sprintf(`value="CUSTOMER:%d"`, customer))
	require.NotContains(t, page, fmt.Sprintf(`value="CUSTOMER:%d"`, foreign))
	w := manager.do(http.MethodPost, "/portal/admin/invite", form(foreign), nil)
	require.Equal(t, http.StatusBadRequest, w.Code, "the customer of another company")
	require.Contains(t, w.Body.String(), strings.ToUpper(f.email("guest")), "what was typed stays")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM portal_invitations WHERE LOWER(email)=$1`, f.email("guest")))

	code, said := manager.tell("/portal/admin/invite", form(customer))
	require.Equal(t, http.StatusSeeOther, code)
	require.Contains(t, said, "The invitation was sent")
	require.NotContains(t, said, "#invitation=", "the link goes to the invited person alone")
	mails := f.mails()
	require.Len(t, mails, 1)
	require.Equal(t, f.email("guest"), mails[0].To)
	link := regexp.MustCompile(`<a href="https://erp\.example\.test(/auth/login)#invitation=([^"\s]+)">`).FindStringSubmatch(mails[0].Body)
	require.Len(t, link, 3, mails[0].Body)
	w = manager.sendJSON(http.MethodPost, "/portal/admin/invitations", fmt.Sprintf(`{"email":%q,"portal_type":"CUSTOMER","customer_id":%d}`, f.email("second"), customer))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "token", "nor does the API hand it out when it can be mailed")

	second := f.id(`SELECT id FROM portal_invitations WHERE email=$1`, f.email("second"))
	revoke := fmt.Sprintf("/portal/admin/invitations/%d/revoke", second)
	stranger.do(http.MethodPost, revoke, nil, nil)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM portal_invitations WHERE id=$1`, second), "another company takes nothing back")
	manager.do(http.MethodPost, revoke, nil, nil)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM portal_invitations WHERE id=$1`, second))

	guest := &sweepClient{handler: f.router, peer: &f.peer}
	guest.open(t)
	w = guest.do(http.MethodGet, link[1], nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), `id="invitation"`)
	require.Contains(t, w.Body.String(), "/static/js/pages/portal-invitation.js")
	require.Equal(t, http.StatusOK, guest.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, link[2], suitePassword)).Code)

	c := f.signIn("guest") // with the address in lower case, although it was typed in capitals
	w = c.do(http.MethodGet, "/", nil, nil)
	require.Equal(t, http.StatusSeeOther, w.Code, "the start page has nothing for a guest")
	require.Equal(t, "/portal/app", w.Header().Get("Location"))
	require.Equal(t, http.StatusOK, clerk.do(http.MethodGet, "/", nil, nil).Code, "who works here starts as before")
	require.Contains(t, c.portal(t, "profile"), `value="Tamu"`)
	require.Equal(t, http.StatusOK, c.sendJSON(http.MethodPut, "/portal/profile", `{"display_name":"Tamu Baru","phone":"0812"}`).Code)
	require.Contains(t, c.portal(t, "profile"), `value="Tamu Baru"`)

	thread := fmt.Sprintf("/portal/admin/conversations/customer/%d", customer)
	require.Equal(t, http.StatusCreated, c.sendJSON(http.MethodPost, "/portal/chat", `{"message":"Kapan <b>barang</b> datang?"}`).Code)
	require.Contains(t, manager.do(http.MethodGet, "/portal/admin", nil, nil).Body.String(), "Not answered")
	require.Contains(t, manager.do(http.MethodGet, thread, nil, nil).Body.String(), "Kapan &lt;b&gt;barang")
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodGet, thread, nil, nil).Code)
	require.Equal(t, http.StatusNotFound, stranger.do(http.MethodPost, thread, url.Values{"message": {"x"}}, nil).Code)
	require.Equal(t, http.StatusForbidden, c.do(http.MethodGet, thread, nil, nil).Code)
	manager.do(http.MethodPost, thread, url.Values{"message": {"Besok pagi"}}, nil)
	require.NotContains(t, manager.do(http.MethodGet, "/portal/admin", nil, nil).Body.String(), "Not answered")
	require.Contains(t, c.portal(t, "messages"), "Besok pagi")

	member := f.id(`SELECT id FROM portal_users WHERE company_id=$1 AND customer_id=$2`, company, customer)
	access := fmt.Sprintf("/portal/admin/members/%d/access", member)
	stranger.do(http.MethodPost, access, url.Values{"active": {"false"}}, nil)
	require.Contains(t, c.portal(t, "messages"), "Besok pagi", "another company closes nothing")
	manager.do(http.MethodPost, access, url.Values{"active": {"false"}}, nil)
	require.NotContains(t, c.portal(t, "messages"), "Besok pagi")
	require.Equal(t, http.StatusForbidden, c.do(http.MethodGet, "/portal/chat", nil, nil).Code)
	manager.do(http.MethodPost, access, url.Values{"active": {"true"}}, nil)
	require.Contains(t, c.portal(t, "messages"), "Besok pagi")
	for _, action := range []string{"portal.invited", "portal.invitation.revoked", "portal.member.access"} {
		require.NotZero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action=$1 AND company_id=$2`, action, company), action)
	}
}

// TestPortalInvitationWithoutEmail hands the link to staff when the installation does not know its address.
func TestPortalInvitationWithoutEmail(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	f.user("manager", company, "portal.manage")
	w := f.signIn("manager").do(http.MethodPost, "/portal/admin/invite", url.Values{"email": {f.email("guest")}, "display_name": {"Tamu"}, "party": {fmt.Sprintf("SUPPLIER:%d", supplier)}}, nil)
	require.Equal(t, http.StatusOK, w.Code)
	link := regexp.MustCompile(`href="/auth/login#invitation=([^"]+)"`).FindStringSubmatch(w.Body.String())
	require.Len(t, link, 2)
	require.Empty(t, f.mails())
	guest := &sweepClient{handler: f.router, peer: &f.peer}
	guest.open(t)
	require.Equal(t, http.StatusOK, guest.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, link[1], suitePassword)).Code)
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM portal_users WHERE company_id=$1 AND supplier_id=$2 AND active`, company, supplier))
}

// TestPortalShowsEachPartyItsOwnPapers checks every list: what is theirs is there, a draft and the paper of
// somebody else are not.
func TestPortalShowsEachPartyItsOwnPapers(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	staff := f.user("staff", company)
	warehouse, product := f.warehouse(company, "W"), f.product(company, "Besi")
	otherCustomer := f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,$1,$2,$3) RETURNING id`, "C2"+f.suffix, company, staff)
	otherSupplier := f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,$1,$2) RETURNING id`, "S2"+f.suffix, company)
	for name, column := range map[string]string{"buyer": "customer_id", "seller": "supplier_id"} {
		party := map[string]int64{"buyer": customer, "seller": supplier}[name]
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,`+column+`) VALUES($1,$2,$3,$4)`, company, f.user(name, company), map[string]string{"buyer": "CUSTOMER", "seller": "SUPPLIER"}[name], party)
	}
	// Three of every paper: one to see, a draft, and one of somebody else.
	for _, paper := range []struct {
		mark, status string
		own          bool
	}{{"SEE", "", true}, {"HIDE1", "DRAFT", true}, {"HIDE2", "", false}} {
		buyer, seller := customer, supplier
		if !paper.own {
			buyer, seller = otherCustomer, otherSupplier
		}
		or := func(status string) string {
			if paper.status != "" {
				return paper.status
			}
			return status
		}
		mark := paper.mark + "-" + f.suffix
		f.exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,total_amount,created_by) VALUES($1,$2,$3,'2095-01-02',$4::sales_order_status,1234.5,$5)`, "SO-"+mark, company, buyer, or("CONFIRMED"), staff)
		invoice := f.id(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,1000,$3,'2095-02-03') RETURNING id`, "INV-"+mark, buyer, or("POSTED"))
		if paper.status == "" {
			payment := f.id(`INSERT INTO ar_payments(number,ar_invoice_id,amount,currency) VALUES($1,$2,400,'IDR') RETURNING id`, "PAY-"+mark, invoice)
			f.exec(`INSERT INTO ar_payment_allocations(ar_payment_id,ar_invoice_id,amount) VALUES($1,$2,400)`, payment, invoice)
		}
		f.exec(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,total,status,created_by) VALUES($1,$2,$3,10,$4::ar_credit_note_status,$5)`, "CN-"+mark, buyer, invoice, or("POSTED"), staff)
		order := f.id(`INSERT INTO pos(number,supplier_id,status,company_id,expected_date) VALUES($1,$2,$3,$4,'2095-03-04') RETURNING id`, "PO-"+mark, seller, or("APPROVED"), company)
		f.exec(`INSERT INTO po_lines(po_id,product_id,qty,price) VALUES($1,$2,3,100.5)`, order, product)
		if paper.mark == "SEE" { // drafts that were dropped look like papers that were taken back
			f.exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by) VALUES($1,$2,$3,'2095-01-02','CANCELLED',$4)`, "SO-HIDE3-"+f.suffix, company, buyer, staff)
			f.exec(`INSERT INTO sales_orders(doc_number,company_id,customer_id,order_date,status,created_by,confirmed_at) VALUES($1,$2,$3,'2095-01-02','CANCELLED',$4,NOW())`, "SO-SENT-"+f.suffix, company, buyer, staff)
			f.exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at,posted_at) VALUES($1,$3,1,'VOID','2095-02-03',NULL),($2,$3,1,'VOID','2095-02-03',NOW())`, "INV-HIDE3-"+f.suffix, "INV-SENT-"+f.suffix, buyer)
			f.exec(`INSERT INTO ar_credit_notes(number,customer_id,ar_invoice_id,total,status,created_by) VALUES($1,$2,$3,10,'VOID',$4)`, "CN-HIDE3-"+f.suffix, buyer, invoice, staff)
			f.exec(`INSERT INTO pos(number,supplier_id,status,company_id) VALUES($1,$2,'CANCELLED',$3)`, "PO-HIDE3-"+f.suffix, seller, company)
			f.exec(`INSERT INTO grns(number,supplier_id,warehouse_id,status,company_id) VALUES($1,$2,$3,'CANCELLED',$4)`, "GRN-HIDE3-"+f.suffix, seller, warehouse, company)
			dropped := f.id(`INSERT INTO ap_invoices(number,supplier_id,total,status,company_id) VALUES($1,$2,77,'VOID',$3) RETURNING id`, "BILL-HIDE3-"+f.suffix, seller, company)
			f.exec(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,total,status,created_by) VALUES($1,$2,$3,5,'VOID',$4)`, "DN-HIDE3-"+f.suffix, seller, dropped, staff)
		}
		f.exec(`INSERT INTO grns(number,supplier_id,warehouse_id,status,company_id) VALUES($1,$2,$3,$4,$5)`, "GRN-"+mark, seller, warehouse, or("POSTED"), company)
		bill := f.id(`INSERT INTO ap_invoices(number,supplier_id,total,status,company_id,supplier_document_number) VALUES($1,$2,77,$3,$4,$1) RETURNING id`, "BILL-"+mark, seller, or("POSTED"), company)
		f.exec(`INSERT INTO ap_debit_notes(number,supplier_id,ap_invoice_id,total,status,created_by) VALUES($1,$2,$3,5,$4::ap_debit_note_status,$5)`, "DN-"+mark, seller, bill, or("POSTED"), staff)
	}
	buyer, seller := f.signIn("buyer"), f.signIn("seller")
	for _, view := range []struct {
		name, number string
		who, other   *sweepClient
		shows        []string
	}{
		{"invoices", "INV-", buyer, seller, []string{"IDR 1.000,00", "IDR 600,00", "03 Feb 2095", "Belum lunas / Unpaid"}},
		{"orders", "SO-", buyer, seller, []string{"IDR 1.234,50", "02 Jan 2095", "Dikonfirmasi / Confirmed"}},
		{"payments", "PAY-", buyer, seller, []string{"IDR 400,00"}},
		{"credit-notes", "CN-", buyer, seller, []string{"IDR 10,00"}},
		{"purchase-orders", "PO-", seller, buyer, []string{"IDR 301,50", "04 Mar 2095", "Terbuka / Open"}},
		{"receipts", "GRN-", seller, buyer, nil},
		{"supplier-invoices", "BILL-", seller, buyer, []string{"IDR 77,00"}},
		{"debit-notes", "DN-", seller, buyer, []string{"IDR 5,00"}},
	} {
		body := view.who.portal(t, view.name)
		require.Contains(t, body, view.number+"SEE-"+f.suffix, view.name)
		require.NotContains(t, body, "HIDE", view.name)
		for _, text := range view.shows {
			require.Contains(t, body, text, view.name)
		}
		require.NotContains(t, view.other.portal(t, view.name), view.number+"SEE-", view.name)
	}
	for path, who := range map[string]*sweepClient{"/portal/customer": buyer, "/portal/customer/orders": buyer, "/portal/customer/credit-notes": buyer, "/portal/supplier": seller, "/portal/supplier/orders": seller, "/portal/supplier/deliveries": seller, "/portal/supplier/debit-notes": seller} {
		body := who.do(http.MethodGet, path, nil, nil).Body.String()
		require.Contains(t, body, "SEE-"+f.suffix, path)
		require.NotContains(t, body, "HIDE", path)
	}
	require.Contains(t, buyer.portal(t, "orders"), "SO-SENT-")
	require.Contains(t, buyer.portal(t, "invoices"), "INV-SENT-")
	for _, made := range []string{"Jane Doe", "Industrial Steel Pipe"} {
		require.NotContains(t, buyer.portal(t, ""), made)
	}

	// A request for quotation, answered with the price as people type it.
	request := f.id(`INSERT INTO rfqs(company_id,number,status,currency,response_due_at,created_by,issued_at) VALUES($1,$2,'ISSUED','IDR',NOW()+INTERVAL '1 day',$3,NOW()) RETURNING id`, company, "RFQ-"+f.suffix, staff)
	f.exec(`INSERT INTO rfq_suppliers(rfq_id,supplier_id) VALUES($1,$2)`, request, supplier)
	f.exec(`INSERT INTO rfq_lines(rfq_id,product_id,quantity) VALUES($1,$2,12.5)`, request, product)
	require.Contains(t, seller.portal(t, "requests"), fmt.Sprintf(`data-offer="%d"`, request))
	require.Contains(t, seller.portal(t, "requests"), "× 12,5")
	for price, code := range map[string]int{"1500.25": http.StatusCreated, "30.000": http.StatusBadRequest, "murah": http.StatusBadRequest, "-1": http.StatusBadRequest} {
		require.Equal(t, code, seller.sendJSON(http.MethodPost, "/portal/rfq/negotiate", fmt.Sprintf(`{"rfq_id":%d,"price":%q}`, request, price)).Code, price)
	}
	require.Contains(t, seller.portal(t, "requests"), "IDR 1.500,25")
	f.exec(`UPDATE rfqs SET response_due_at=NOW()-INTERVAL '1 minute' WHERE id=$1`, request)
	require.NotContains(t, seller.portal(t, "requests"), "data-offer")

	// A document that the customer sends stands in their list.
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "bukti.pdf")
	require.NoError(t, err)
	_, _ = part.Write([]byte("%PDF-1.4\n%%EOF\n"))
	require.NoError(t, form.Close())
	require.Contains(t, buyer.portal(t, "documents"), `data-url="/portal/customer/documents"`)
	w := buyer.sendAs(form.FormDataContentType(), http.MethodPost, "/portal/customer/documents", body.String())
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Contains(t, buyer.portal(t, "documents"), "bukti.pdf")
	require.NotContains(t, seller.portal(t, "documents"), "bukti.pdf")
	require.Contains(t, buyer.portal(t, "documents"), fmt.Sprintf(`name="company_id" value="%d"`, company))
	var stale bytes.Buffer
	form = multipart.NewWriter(&stale)
	require.NoError(t, form.WriteField("company_id", "1"))
	part, _ = form.CreateFormFile("file", "salah.pdf")
	_, _ = part.Write([]byte("%PDF-1.4\n%%EOF\n"))
	require.NoError(t, form.Close())
	require.Equal(t, http.StatusConflict, buyer.sendAs(form.FormDataContentType(), http.MethodPost, "/portal/customer/documents", stale.String()).Code, "a page that was opened for another company")
	require.NotContains(t, buyer.portal(t, "documents"), "salah.pdf")
}

// TestPortalOfAnEmployee shows them their own hours, attendance and payslips.
func TestPortalOfAnEmployee(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	user := f.user("worker", company)
	other := f.user("other", company)
	worker := f.employee(company, "Worker")
	colleague := f.employee(company, "Colleague")
	f.exec(`UPDATE hr_employees SET user_id=$1 WHERE id=$2`, user, worker)
	f.exec(`UPDATE hr_employees SET user_id=$1 WHERE id=$2`, other, colleague)
	project := f.id(`INSERT INTO projects(company_id,code,name,created_by) VALUES($1,$2,'Gudang baru',$3) RETURNING id`, company, "P"+f.suffix, user)
	task := f.id(`INSERT INTO project_tasks(project_id,code,name) VALUES($1,'T','T') RETURNING id`, project)
	f.exec(`INSERT INTO timesheets(company_id,project_id,task_id,employee_id,work_date,hours) VALUES($1,$2,$3,$4,'2095-01-05',7.5),($1,$2,$3,$5,'2095-01-06',3)`, company, project, task, user, other)
	f.exec(`INSERT INTO hr_attendance(employee_id,attendance_date,check_in) VALUES($1,'2095-01-07','2095-01-07 08:15+07'),($2,'2095-01-08',NULL)`, worker, colleague)
	c := f.signIn("worker")
	require.Contains(t, c.portal(t, ""), `id="leaveForm"`, "leave and claims come first")
	hours := c.portal(t, "timesheets")
	require.Contains(t, hours, "Gudang baru")
	require.Contains(t, hours, "05 Jan 2095")
	require.Contains(t, hours, ">7,5<")
	require.NotContains(t, hours, "06 Jan 2095")
	attendance := c.portal(t, "attendance")
	require.Contains(t, attendance, "07 Jan 2095 08:15")
	require.Contains(t, attendance, "Hadir / Present")
	require.NotContains(t, attendance, "08 Jan 2095")
	require.Contains(t, c.portal(t, "payslips"), "Nothing yet")
	w := c.do(http.MethodGet, "/portal/employee/payslips/999999999.pdf", nil, nil)
	require.Equal(t, http.StatusNotFound, w.Code)
	require.NotContains(t, c.portal(t, "messages"), `id="chatForm"`, "conversations are for customers and suppliers")
}

// TestPortalOfSomebodyInTwoPlaces: a page speaks of one company, and whoever buys from it and sells to it has
// a conversation as each.
func TestPortalOfSomebodyInTwoPlaces(t *testing.T) {
	f := newHTTPSuite(t)
	alfa, customer, supplier := f.company("Alfa")
	beta, _, seller := f.company("Beta")
	manager := f.user("manager", alfa, "portal.manage")
	guest := f.id(`INSERT INTO users(email,password_hash,name) SELECT $1,password_hash,'Tamu' FROM users WHERE id=$2 RETURNING id`, f.email("guest"), manager)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, alfa, guest, customer)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) VALUES($1,$2,'SUPPLIER',$3)`, beta, guest, seller)
	f.exec(`INSERT INTO ap_invoices(number,supplier_id,total,status,company_id) VALUES($1,$2,77,'POSTED',$3)`, "BILL-BETA-"+f.suffix, seller, beta)
	c, staff := f.signIn("guest"), f.signIn("manager")
	page := c.portal(t, "supplier-invoices")
	require.Contains(t, page, `data-verbatim>Alfa</span>`)
	require.NotContains(t, page, "BILL-BETA-")
	c.do(http.MethodPost, "/portal/company", url.Values{"company_id": {fmt.Sprint(beta)}}, nil)
	page = c.portal(t, "supplier-invoices")
	require.Contains(t, page, `data-verbatim>Beta</span>`)
	require.Contains(t, page, "BILL-BETA-")

	c.do(http.MethodPost, "/portal/company", url.Values{"company_id": {fmt.Sprint(alfa)}}, nil)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) VALUES($1,$2,'SUPPLIER',$3)`, alfa, guest, supplier)
	page = c.portal(t, "messages:supplier")
	require.Contains(t, page, "Messages as a customer")
	thread := fmt.Sprintf("supplier:%d", supplier)
	require.Contains(t, page, `data-context="`+thread+`"`)
	require.Equal(t, http.StatusCreated, c.sendJSON(http.MethodPost, "/portal/chat", fmt.Sprintf(`{"context":%q,"message":"5.000 / kg, Senin / Selasa"}`, thread)).Code)
	staff.do(http.MethodPost, "/portal/admin/conversations/supplier/"+fmt.Sprint(supplier), url.Values{"message": {"Untuk pemasok"}}, nil)
	page = c.portal(t, "messages:supplier")
	require.Contains(t, page, "Untuk pemasok")
	require.Contains(t, page, `<p data-verbatim>5.000 / kg, Senin / Selasa</p>`, "the script that picks a language leaves it alone")
	require.NotContains(t, c.portal(t, "messages:customer"), "Untuk pemasok")

	// The first company in the alphabet employs them, too.
	aaa, _, _ := f.company("Aaa")
	f.exec(`UPDATE hr_employees SET user_id=$1 WHERE id=$2`, guest, f.employee(aaa, "Tamu"))
	page = c.portal(t, "attendance")
	require.Contains(t, page, `portal-header__company" data-verbatim>Aaa</span>`)
	require.Contains(t, page, `(Aaa)</span>`)
	require.Contains(t, c.portal(t, "invoices"), `portal-header__company" data-verbatim>Alfa</span>`)
}

// TestPortalAccessStaysClosed: an invitation that was sent twice is no way back in, and a forgotten password
// has one, if the account opens nothing else.
func TestPortalAccessStaysClosed(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, supplier := f.company("A")
	other, _, otherSupplier := f.company("B")
	f.user("manager", company, "portal.manage")
	f.user("stranger", other, "portal.manage")
	manager := f.signIn("manager")
	invite := func(kind string, party int64) string {
		w := manager.do(http.MethodPost, "/portal/admin/invite", url.Values{"email": {f.email("guest")}, "display_name": {"Tamu"}, "party": {fmt.Sprintf("%s:%d", kind, party)}}, nil)
		require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		link := regexp.MustCompile(`#invitation=([^"]+)"`).FindStringSubmatch(w.Body.String())
		require.Len(t, link, 2)
		return link[1]
	}
	guest := &sweepClient{handler: f.router, peer: &f.peer}
	guest.open(t)
	accept := func(token, password string) int {
		return guest.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, token, password)).Code
	}
	first, second, third, sells := invite("CUSTOMER", customer), invite("CUSTOMER", customer), invite("CUSTOMER", customer), invite("SUPPLIER", supplier)
	require.Equal(t, http.StatusBadRequest, accept(first, strings.Repeat("x", 73)), "longer than bcrypt reads")
	require.Equal(t, http.StatusOK, accept(first, suitePassword))
	require.Equal(t, http.StatusBadRequest, accept(second, suitePassword), "the others are used up with it")
	require.Equal(t, http.StatusOK, accept(sells, suitePassword), "as a supplier is another matter")
	_ = third
	member := func(kind string) string {
		return f.text(`SELECT p.id::text FROM portal_users p JOIN users u ON u.id=p.user_id WHERE u.email=$1 AND p.portal_type=$2 AND p.company_id=$3`, f.email("guest"), kind, company)
	}
	again := invite("CUSTOMER", customer)
	manager.do(http.MethodPost, "/portal/admin/members/"+member("CUSTOMER")+"/access", url.Values{"active": {"false"}}, nil)
	require.Equal(t, http.StatusBadRequest, accept(again, suitePassword), "closing withdraws what is still open")
	require.Zero(t, f.id(`SELECT COUNT(*) FROM portal_users WHERE id=$1::bigint AND active`, member("CUSTOMER")))

	// A forgotten password.
	c := f.signIn("guest")
	reset := "/portal/admin/members/" + member("SUPPLIER") + "/password"
	f.signIn("stranger").do(http.MethodPost, reset, nil, nil)
	require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, reset, nil, nil).Code)
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, "/portal/supplier", nil, nil).Code, "neither of them has changed anything")
	w := manager.do(http.MethodPost, reset, nil, nil)
	require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
	given := regexp.MustCompile(`id="new-password">([^<]+)<`).FindStringSubmatch(w.Body.String())
	require.Len(t, given, 2)
	require.NotEqual(t, http.StatusOK, c.do(http.MethodGet, "/portal/supplier", nil, nil).Code, "their sessions have ended")
	c = f.browser()
	f.password(c, "guest", given[1])
	require.NotEqual(t, http.StatusOK, c.do(http.MethodGet, "/portal/app", nil, nil).Code, "they choose their own first")
	c.csrf = csrfInput.FindStringSubmatch(c.do(http.MethodGet, "/settings", nil, nil).Body.String())[1]
	own := "another-password-2"
	c.do(http.MethodPost, "/settings/security/password", url.Values{"current_password": {given[1]}, "new_password": {own}, "confirm_password": {own}}, nil)
	c = f.browser()
	f.password(c, "guest", own)
	require.Contains(t, c.portal(t, "purchase-orders"), "Our orders")
	require.NotZero(t, f.id(`SELECT COUNT(*) FROM audit_logs WHERE action='portal.member.password' AND company_id=$1`, company))

	// Another company's invitation is being accepted at this moment.
	accepting, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = accepting.Exec(t.Context(), `WITH u AS (UPDATE users SET updated_at=NOW() WHERE email=$1 RETURNING id) INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) SELECT $2,id,'SUPPLIER',$3 FROM u`, f.email("guest"), other, otherSupplier)
	require.NoError(t, err)
	late := make(chan string, 1)
	go func() { late <- manager.do(http.MethodPost, reset, nil, nil).Body.String() }()
	f.waitForLock()
	require.NoError(t, accepting.Commit(t.Context()))
	require.NotContains(t, <-late, "new-password")
	f.exec(`DELETE FROM portal_users WHERE company_id=$1`, other)
	manager = f.signIn("manager") // the message of the refusal is still waiting

	// Not for an account that opens more than this portal.
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) SELECT $1,id,'SUPPLIER',$2 FROM users WHERE email=$3`, other, otherSupplier, f.email("guest"))
	hash := f.text(`SELECT password_hash FROM users WHERE email=$1`, f.email("guest"))
	require.NotContains(t, manager.do(http.MethodGet, "/portal/admin", nil, nil).Body.String(), reset)
	_, page := manager.tell(reset, nil)
	require.Contains(t, page, "This account is used beyond this portal")
	require.Equal(t, hash, f.text(`SELECT password_hash FROM users WHERE email=$1`, f.email("guest")))
}

// TestCorePortalOffersNoDeafEars: v0.10-core has no page on which staff read messages and offers.
func TestCorePortalOffersNoDeafEars(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, customer, supplier := f.company("A")
	user := f.user("guest", company)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, company, user, customer)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) VALUES($1,$2,'SUPPLIER',$3)`, company, user, supplier)
	c := f.signIn("guest")
	for _, view := range []string{"", "messages", "requests"} {
		page := c.portal(t, view)
		require.Contains(t, page, "Faktur / Invoices")
		for _, form := range []string{`id="chatForm"`, "data-offer", "view=messages", "view=requests"} {
			require.NotContains(t, page, form, view)
		}
	}
}
