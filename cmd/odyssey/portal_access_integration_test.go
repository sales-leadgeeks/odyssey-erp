//go:build integration

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func (f *httpSuite) invite(company, customer int64, email string) string {
	token := "token-" + email
	sum := sha256.Sum256([]byte(token))
	f.exec(`INSERT INTO portal_invitations(company_id,email,display_name,portal_type,customer_id,token_hash,expires_at) VALUES($1,$2,'Invited','CUSTOMER',$3,$4,NOW()+INTERVAL '1 hour')`, company, email, customer, hex.EncodeToString(sum[:]))
	return token
}

func TestPortalInvitationNeverChangesAnExistingAccount(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	victim := f.user("victim", company)
	accept := func(token, password string) int {
		c := &sweepClient{handler: f.router, peer: &f.peer}
		c.open(t)
		return c.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, token, password)).Code
	}
	hash := func(id int64) (h string) {
		require.NoError(t, f.pool.QueryRow(context.Background(), `SELECT password_hash FROM users WHERE id=$1`, id).Scan(&h))
		return h
	}

	before := hash(victim)
	token := f.invite(company, customer, "VICTIM-"+f.suffix+"@example.test")
	require.Equal(t, http.StatusConflict, accept(token, "another-password-1"))
	require.Equal(t, before, hash(victim))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM portal_users WHERE user_id=$1`, victim))

	require.Equal(t, http.StatusOK, accept(token, suitePassword), "the owner of the account can accept")
	require.Equal(t, before, hash(victim))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM portal_users WHERE user_id=$1 AND customer_id=$2`, victim, customer))
	require.Equal(t, http.StatusBadRequest, accept(token, suitePassword), "an invitation works once")

	// A deactivated account stays that way.
	left := f.user("left", company)
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, left)
	require.Equal(t, http.StatusConflict, accept(f.invite(company, customer, f.email("left")), suitePassword))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM users WHERE id=$1 AND NOT is_active`, left))

	// Somebody else made this password, so it opens nothing yet.
	waiting := f.user("waiting", company)
	f.exec(`UPDATE users SET password_change_required=TRUE WHERE id=$1`, waiting)
	require.Equal(t, http.StatusConflict, accept(f.invite(company, customer, f.email("waiting")), suitePassword))
	require.Zero(t, f.id(`SELECT COUNT(*) FROM portal_users WHERE user_id=$1`, waiting))

	require.Equal(t, http.StatusOK, accept(f.invite(company, customer, f.email("fresh")), "fresh-password-1"))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM users WHERE email=$1 AND is_active`, f.email("fresh")))
}

// TestInvitedCustomerUsesThePortal follows one person from two invitations to
// their data in both companies. Nothing but the invitation is prepared.
func TestInvitedCustomerUsesThePortal(t *testing.T) {
	f := newHTTPSuite(t)
	a, customerA, _ := f.company("A")
	b, customerB, _ := f.company("B")
	for customer, number := range map[int64]string{customerA: "INV-A-", customerB: "INV-B-"} {
		f.exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,10,'POSTED',NOW()),($3,$2,10,'DRAFT',NOW())`, number+f.suffix, customer, "DRAFT-"+number+f.suffix)
	}
	guest := &sweepClient{handler: f.router, peer: &f.peer}
	guest.open(t)
	for _, invitation := range []struct {
		company, customer int64
		email             string
	}{{a, customerA, f.email("guest")}, {b, customerB, "Guest-" + f.suffix + "@example.test"}} {
		token := f.invite(invitation.company, invitation.customer, invitation.email)
		require.Equal(t, http.StatusOK, guest.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, token, suitePassword)).Code)
	}
	c := f.signIn("guest")
	for company, want := range map[int64][2]string{a: {"INV-A-", "INV-B-"}, b: {"INV-B-", "INV-A-"}} {
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/portal/company", url.Values{"company_id": {fmt.Sprint(company)}}, nil).Code)
		w := c.do(http.MethodGet, "/portal/customer", nil, nil)
		require.Equal(t, http.StatusOK, w.Code)
		require.Contains(t, w.Body.String(), `"`+want[0]+f.suffix)
		require.NotContains(t, w.Body.String(), `"`+want[1]+f.suffix)
		require.NotContains(t, w.Body.String(), "DRAFT-")
		require.Equal(t, http.StatusOK, c.do(http.MethodGet, "/portal/chat", nil, nil).Code)
		require.Equal(t, http.StatusForbidden, c.do(http.MethodGet, "/finance/ar/invoices", nil, nil).Code, "a portal account sees nothing internal")
	}
}

// TestBeingACustomerOpensNoInternalPage is about someone who works in one
// company and buys from another. In the profiles that read roles globally, the
// companies a user may select are all that separates tenants.
func TestBeingACustomerOpensNoInternalPage(t *testing.T) {
	for _, profile := range []string{"v0.10-core", "full"} {
		t.Run(profile, func(t *testing.T) {
			f := newHTTPSuiteFor(t, profile)
			employer, _, _ := f.company("A")
			seller, customer, _ := f.company("B")
			clerk := f.user("clerk", employer, "finance.ar.view", "finance.ar.edit", "finance.gl.view", "finance.gl.edit", "portal.manage")
			f.exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,10,'POSTED',NOW())`, "SELLER-"+f.suffix, customer)
			guest := &sweepClient{handler: f.router, peer: &f.peer}
			guest.open(t)
			require.Equal(t, http.StatusOK, guest.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, f.invite(seller, customer, f.email("clerk")), suitePassword)).Code)

			c := f.signIn("clerk")
			c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(seller)}}, nil)
			require.Contains(t, c.do(http.MethodGet, "/portal/customer", nil, nil).Body.String(), "SELLER-"+f.suffix)
			require.NotContains(t, c.do(http.MethodGet, "/finance/ar/invoices", nil, nil).Body.String(), "SELLER-"+f.suffix)
			require.Contains(t, c.do(http.MethodGet, "/api/dashboard/kpis", nil, nil).Body.String(), `"ar_outstanding":0`)
			require.Zero(t, f.id(`SELECT COUNT(*) FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2`, clerk, seller))
			// Their portal.manage is for their own company, whichever portal is open.
			require.Equal(t, http.StatusBadRequest, c.sendJSON(http.MethodPost, "/portal/admin/invitations", fmt.Sprintf(`{"email":"x@example.test","portal_type":"CUSTOMER","customer_id":%d}`, customer)).Code)
			require.Equal(t, http.StatusNotFound, c.do(http.MethodPost, "/portal/company", url.Values{"company_id": {"1"}}, nil).Code, "not a member there")
		})
	}
}

// TestEmployeeWithPortalsKeepsTheirOwnCompany: someone employed by one company
// and buying from two others opens one of those portals.
func TestEmployeeWithPortalsKeepsTheirOwnCompany(t *testing.T) {
	f := newHTTPSuite(t)
	employer, employersCustomer, _ := f.company("A")
	first, firstCustomer, _ := f.company("B")
	second, secondCustomer, _ := f.company("C")
	user := f.user("worker", employer, "portal.manage")
	f.exec(`INSERT INTO hr_employees(company_id,user_id,employee_number,name,email,hire_date) VALUES($1,$2,$3,'Worker',$3,'2020-01-01')`, employer, user, "E"+f.suffix)
	for company, customer := range map[int64]int64{first: firstCustomer, second: secondCustomer} {
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, company, user, customer)
		f.exec(`INSERT INTO ar_invoices(number,customer_id,total,status,due_at) VALUES($1,$2,10,'POSTED',NOW())`, fmt.Sprintf("OF-%d-%s", company, f.suffix), customer)
	}
	c := f.signIn("worker")
	page := c.do(http.MethodGet, "/portal/app", nil, nil).Body.String()
	require.Contains(t, page, `action="/portal/company"`)
	for _, company := range []int64{second, first} {
		require.Equal(t, http.StatusSeeOther, c.do(http.MethodPost, "/portal/company", url.Values{"company_id": {fmt.Sprint(company)}}, nil).Code)
		require.Contains(t, c.do(http.MethodGet, "/portal/app", nil, nil).Body.String(), fmt.Sprintf(`<option value="%d" selected`, company))
		body := c.do(http.MethodGet, "/portal/customer", nil, nil).Body.String()
		for _, other := range []int64{first, second} {
			require.Equal(t, other == company, strings.Contains(body, fmt.Sprintf("OF-%d-%s", other, f.suffix)))
		}
		require.Equal(t, http.StatusOK, c.do(http.MethodGet, "/portal/employee/leave", nil, nil).Code, "self-service stays with the employer")
	}
	// Employed where they hold no role at all: self-service still finds them.
	elsewhere := f.user("elsewhere", first)
	f.exec(`INSERT INTO hr_employees(company_id,user_id,employee_number,name,email,hire_date) VALUES($1,$2,$3,'Elsewhere',$3,'2020-01-01')`, employer, elsewhere, "X"+f.suffix)
	require.Equal(t, http.StatusOK, f.signIn("elsewhere").do(http.MethodGet, "/portal/employee/leave", nil, nil).Code)

	// As staff they answer their employer's customer, not the open portal's.
	require.Equal(t, http.StatusCreated, c.sendJSON(http.MethodPost, "/portal/chat", fmt.Sprintf(`{"context":"customer:%d","message":"hello"}`, employersCustomer)).Code)
	require.Equal(t, fmt.Sprintf("%d customer:%d", employer, employersCustomer), f.text(`SELECT company_id||' '||context FROM portal_chat_messages WHERE sender_id=$1`, user))
	require.Equal(t, http.StatusNotFound, c.do(http.MethodGet, fmt.Sprintf("/portal/chat?context=customer:%d", secondCustomer), nil, nil).Code, "neither the open portal nor their employer's customer")
}

func TestPortalPageForSomeoneWithoutACompany(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	user := f.user("nobody", company)
	f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1`, user)
	w := f.signIn("nobody").do(http.MethodGet, "/portal/app", nil, nil)
	require.Equal(t, http.StatusOK, w.Code)
	require.Contains(t, w.Body.String(), "</html>")
}

func TestPortalInvitationIsNoPasswordOracle(t *testing.T) {
	f := newHTTPSuite(t)
	company, customer, _ := f.company("A")
	f.user("victim", company)
	token := f.invite(company, customer, f.email("victim"))
	accept := func(c *sweepClient, password string) int {
		return c.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, token, password)).Code
	}
	for range 5 { // each from an address of its own, so only the invitation counts them
		c := &sweepClient{handler: f.router, peer: &f.peer}
		c.open(t)
		require.Equal(t, http.StatusConflict, accept(c, "not-the-password"))
	}
	c := &sweepClient{handler: f.router, peer: &f.peer}
	c.open(t)
	require.Equal(t, http.StatusBadRequest, accept(c, suitePassword), "the invitation is spent, even for the right password")
}

func TestPortalInvitationNamesTheCompanysOwnParty(t *testing.T) {
	f := newHTTPSuite(t)
	company, own, supplier := f.company("A")
	_, foreign, _ := f.company("B")
	f.user("manager", company, "portal.manage")
	c := f.signIn("manager")
	invite := func(customer int64) int {
		return c.sendJSON(http.MethodPost, "/portal/admin/invitations", fmt.Sprintf(`{"email":"x-%d@example.test","portal_type":"CUSTOMER","customer_id":%d}`, customer, customer)).Code
	}
	require.Equal(t, http.StatusOK, invite(own))
	require.Equal(t, http.StatusBadRequest, invite(foreign))
	// A party of the other kind is not what the invitation is for.
	require.Equal(t, http.StatusOK, c.sendJSON(http.MethodPost, "/portal/admin/invitations", fmt.Sprintf(`{"email":"both@example.test","portal_type":"CUSTOMER","customer_id":%d,"supplier_id":%d}`, own, supplier)).Code)
	require.Zero(t, f.id(`SELECT COUNT(*) FROM portal_invitations WHERE company_id=$1 AND supplier_id IS NOT NULL`, company))
}

func TestPortalConversationsAreSeparate(t *testing.T) {
	f := newHTTPSuite(t)
	company, one, _ := f.company("A")
	_, foreign, _ := f.company("B")
	staff := f.user("manager", company, "portal.manage")
	two := f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,$1,$2,$3) RETURNING id`, "C2"+f.suffix, company, staff)
	for name, customer := range map[string]int64{"one": one, "two": two} {
		user := f.user(name, company)
		f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id) VALUES($1,$2,'CUSTOMER',$3)`, company, user, customer)
	}
	f.user("clerk", company)

	read := func(c *sweepClient, thread string) (int, []string) {
		w := c.do(http.MethodGet, "/portal/chat?context="+thread, nil, nil)
		var messages []struct {
			Message string `json:"message"`
		}
		if w.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &messages))
		}
		texts := []string{}
		for _, m := range messages {
			texts = append(texts, m.Message)
		}
		return w.Code, texts
	}
	first, second, manager, clerk := f.signIn("one"), f.signIn("two"), f.signIn("manager"), f.signIn("clerk")
	threadOne := fmt.Sprintf("customer:%d", one)

	require.Equal(t, http.StatusCreated, first.sendJSON(http.MethodPost, "/portal/chat", `{"message":"hello from one"}`).Code)
	require.Equal(t, http.StatusForbidden, second.sendJSON(http.MethodPost, "/portal/chat", fmt.Sprintf(`{"context":%q,"message":"not mine"}`, threadOne)).Code)
	require.Equal(t, http.StatusCreated, second.sendJSON(http.MethodPost, "/portal/chat", `{"message":"from two"}`).Code)
	require.Equal(t, http.StatusCreated, manager.sendJSON(http.MethodPost, "/portal/chat", fmt.Sprintf(`{"context":%q,"message":"reply to one"}`, threadOne)).Code)

	_, got := read(first, "")
	require.Equal(t, []string{"hello from one", "reply to one"}, got)
	_, got = read(second, "")
	require.Equal(t, []string{"from two"}, got)
	code, _ := read(second, threadOne)
	require.Equal(t, http.StatusForbidden, code)
	_, got = read(manager, threadOne)
	require.Len(t, got, 2)
	code, _ = read(manager, fmt.Sprintf("customer:%d", foreign))
	require.Equal(t, http.StatusNotFound, code)
	code, _ = read(clerk, threadOne)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, http.StatusBadRequest, first.sendJSON(http.MethodPost, "/portal/chat", `{"message":"  "}`).Code)
}

func TestPortalOffersComeFromTheInvitedSupplier(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, supplier := f.company("A")
	otherCompany, _, otherSupplier := f.company("B")
	staff := f.user("buyer", company)
	member := f.user("supplier", company)
	f.exec(`INSERT INTO portal_users(company_id,user_id,portal_type,supplier_id) VALUES($1,$2,'SUPPLIER',$3)`, company, member, supplier)
	rfq := func(company, invited int64, number, status, due string) int64 {
		id := f.id(`INSERT INTO rfqs(company_id,number,status,currency,response_due_at,created_by) VALUES($1,$2,$3,'IDR',NOW()+$4::interval,$5) RETURNING id`, company, number+f.suffix, status, due, staff)
		f.exec(`INSERT INTO rfq_suppliers(rfq_id,supplier_id) VALUES($1,$2)`, id, invited)
		return id
	}
	uninvited := f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,$1,$2) RETURNING id`, "S2"+f.suffix, company)
	offer := func(c *sweepClient, id int64, price string) int {
		return c.sendJSON(http.MethodPost, "/portal/rfq/negotiate", fmt.Sprintf(`{"rfq_id":%d,"supplier_id":%d,"proposed_price":%s}`, id, otherSupplier, price)).Code
	}
	c := f.signIn("supplier")
	open := rfq(company, supplier, "OPEN", "ISSUED", "1 day")
	require.Equal(t, http.StatusCreated, offer(c, open, "1500.2500"))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM portal_rfq_negotiations WHERE rfq_id=$1 AND supplier_id=$2 AND proposed_price=1500.25`, open, supplier), "recorded for the caller's supplier, not the one in the body")
	for name, id := range map[string]int64{
		"another supplier's RFQ": rfq(company, uninvited, "UNINVITED", "ISSUED", "1 day"),
		"a draft RFQ":            rfq(company, supplier, "DRAFT", "DRAFT", "1 day"),
		"an RFQ past its date":   rfq(company, supplier, "LATE", "ISSUED", "-1 day"),
		"another company's RFQ":  rfq(otherCompany, otherSupplier, "FOREIGN", "ISSUED", "1 day"),
	} {
		require.Equal(t, http.StatusNotFound, offer(c, id, "10"), name)
	}
	for _, price := range []string{"0", "-1", `"NaN"`, "null"} {
		require.Equal(t, http.StatusBadRequest, offer(c, open, price), price)
	}
	require.Equal(t, http.StatusForbidden, offer(f.signIn("buyer"), open, "10"), "staff are not a supplier")
}
