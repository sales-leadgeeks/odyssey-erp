//go:build integration

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
)

// portalFixture is two companies with portal accounts of each kind.
type portalFixture struct {
	t      *testing.T
	pool   *pgxpool.Pool
	router http.Handler
	peer   int
	suffix string
}

const portalPassword = "portal-password-1"

func newPortalFixture(t *testing.T) *portalFixture {
	router := newSweepApp(t, "full")
	pool, err := pgxpool.New(context.Background(), os.Getenv("PG_DSN"))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return &portalFixture{t: t, pool: pool, router: router, suffix: fmt.Sprint(time.Now().UnixNano())}
}

func (f *portalFixture) id(query string, args ...any) int64 {
	f.t.Helper()
	var v int64
	require.NoError(f.t, f.pool.QueryRow(context.Background(), query, args...).Scan(&v), query)
	return v
}

func (f *portalFixture) exec(query string, args ...any) {
	f.t.Helper()
	_, err := f.pool.Exec(context.Background(), query, args...)
	require.NoError(f.t, err, query)
}

func (f *portalFixture) email(name string) string { return name + "-" + f.suffix + "@example.test" }

// user creates an account that may work in company, with the permissions.
func (f *portalFixture) user(name string, company int64, permissions ...string) int64 {
	f.t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(portalPassword), bcrypt.MinCost)
	require.NoError(f.t, err)
	user := f.id(`INSERT INTO users(email,password_hash,name) VALUES($1,$2,$3) RETURNING id`, f.email(name), string(hash), name)
	role := f.id(`INSERT INTO roles(name,description) VALUES($1,'portal suite') RETURNING id`, name+"-"+f.suffix)
	for _, p := range permissions {
		f.exec(`INSERT INTO role_permissions(role_id,permission_id) SELECT $1,id FROM permissions WHERE name=$2`, role, p)
	}
	f.exec(`INSERT INTO user_roles(user_id,role_id) VALUES($1,$2)`, user, role)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, company, user, role)
	return user
}

func (f *portalFixture) signIn(name string) *sweepClient {
	c := &sweepClient{handler: f.router, peer: &f.peer}
	c.login(f.t, f.email(name), portalPassword)
	return c
}

func (f *portalFixture) company(name string) (company, customer, supplier int64) {
	company = f.id(`INSERT INTO companies(code,name) VALUES($1,$2) RETURNING id`, name+f.suffix, name)
	staff := f.id(`INSERT INTO users(email,password_hash) VALUES($1,'x') RETURNING id`, f.email("staff"+name))
	customer = f.id(`INSERT INTO customers(code,name,company_id,created_by) VALUES($1,$1,$2,$3) RETURNING id`, "C"+name+f.suffix, company, staff)
	supplier = f.id(`INSERT INTO suppliers(code,name,company_id) VALUES($1,$1,$2) RETURNING id`, "S"+name+f.suffix, company)
	return company, customer, supplier
}

func (f *portalFixture) invite(company, customer int64, email string) string {
	token := "token-" + email
	sum := sha256.Sum256([]byte(token))
	f.exec(`INSERT INTO portal_invitations(company_id,email,display_name,portal_type,customer_id,token_hash,expires_at) VALUES($1,$2,'Invited','CUSTOMER',$3,$4,NOW()+INTERVAL '1 hour')`, company, email, customer, hex.EncodeToString(sum[:]))
	return token
}

func TestPortalInvitationNeverChangesAnExistingAccount(t *testing.T) {
	f := newPortalFixture(t)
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

	require.Equal(t, http.StatusOK, accept(token, portalPassword), "the owner of the account can accept")
	require.Equal(t, before, hash(victim))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM portal_users WHERE user_id=$1 AND customer_id=$2`, victim, customer))
	require.Equal(t, http.StatusBadRequest, accept(token, portalPassword), "an invitation works once")

	// A deactivated account stays that way.
	left := f.user("left", company)
	f.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, left)
	require.Equal(t, http.StatusConflict, accept(f.invite(company, customer, f.email("left")), portalPassword))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM users WHERE id=$1 AND NOT is_active`, left))

	require.Equal(t, http.StatusOK, accept(f.invite(company, customer, f.email("fresh")), "fresh-password-1"))
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM users WHERE email=$1 AND is_active`, f.email("fresh")))
}

func TestPortalInvitationNamesTheCompanysOwnParty(t *testing.T) {
	f := newPortalFixture(t)
	company, own, _ := f.company("A")
	_, foreign, _ := f.company("B")
	f.user("manager", company, "portal.manage")
	c := f.signIn("manager")
	invite := func(customer int64) int {
		return c.sendJSON(http.MethodPost, "/portal/admin/invitations", fmt.Sprintf(`{"email":"x-%d@example.test","portal_type":"CUSTOMER","customer_id":%d}`, customer, customer)).Code
	}
	require.Equal(t, http.StatusOK, invite(own))
	require.Equal(t, http.StatusBadRequest, invite(foreign))
}

func TestPortalConversationsAreSeparate(t *testing.T) {
	f := newPortalFixture(t)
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
	require.Equal(t, http.StatusCreated, second.sendJSON(http.MethodPost, "/portal/chat", fmt.Sprintf(`{"context":%q,"message":"from two"}`, threadOne)).Code)
	require.Equal(t, http.StatusCreated, manager.sendJSON(http.MethodPost, "/portal/chat", fmt.Sprintf(`{"context":%q,"message":"reply to one"}`, threadOne)).Code)

	_, got := read(first, "")
	require.Equal(t, []string{"hello from one", "reply to one"}, got)
	_, got = read(second, threadOne)
	require.Equal(t, []string{"from two"}, got, "asking for another thread returns the caller's own")
	_, got = read(manager, threadOne)
	require.Len(t, got, 2)
	code, _ := read(manager, fmt.Sprintf("customer:%d", foreign))
	require.Equal(t, http.StatusNotFound, code)
	code, _ = read(clerk, threadOne)
	require.Equal(t, http.StatusForbidden, code)
	require.Equal(t, http.StatusBadRequest, first.sendJSON(http.MethodPost, "/portal/chat", `{"message":"  "}`).Code)
}

func TestPortalOffersComeFromTheInvitedSupplier(t *testing.T) {
	f := newPortalFixture(t)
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
