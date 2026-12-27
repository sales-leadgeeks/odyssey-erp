//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/auth"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/jobs"
)

// corporate is a company with its identity provider.
type corporate struct {
	*httpSuite
	provider            *identityProvider
	company, connection int64
	boss                *sweepClient
}

func newCorporate(t *testing.T) *corporate {
	t.Setenv("APP_BASE_URL", "https://erp.example.test")
	t.Setenv("CONNECTORS_DEVELOPMENT_MODE", "true") // the provider of this test has a private address
	t.Setenv("RBAC_GLOBAL_ROLES", "Everywhere")
	c := &corporate{httpSuite: newHTTPSuiteFor(t, "full"), provider: newIdentityProvider(t)}
	c.company, _, _ = c.httpSuite.company("A")
	c.user("boss", c.company, "org.view", "org.edit")
	c.boss = c.signIn("boss")
	c.boss.tell("/settings/integrations", url.Values{"provider": {"oidc"}, "name": {"Corp login"}, "secret": {fmt.Sprintf(`{"issuer":%q,"client_id":"odyssey","client_secret":"s3cret"}`, c.provider.URL)}})
	c.connection = c.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, c.company)
	c.connected(true)
	return c
}

func (c *corporate) connected(on bool) {
	c.boss.tell(fmt.Sprintf("/settings/integrations/%d/status", c.connection), url.Values{"status": {map[bool]string{true: "healthy", false: "disabled"}[on]}})
}

// say presses a button on the page of the connection.
func (c *corporate) say(client *sweepClient, form url.Values) string {
	client.quiet()
	_, said := client.tell(fmt.Sprintf("/settings/integrations/%d/sign-in", c.connection), form)
	return said
}

func (c *corporate) links(user int64, subject string) {
	c.exec(`INSERT INTO user_identities(company_id,user_id,issuer,subject) VALUES($1,$2,$3,$4)`, c.company, user, c.provider.URL, subject)
}

func (c *corporate) visitor() *sweepClient { return &sweepClient{handler: c.router, peer: &c.peer} }

// atProvider goes to the provider and comes back, and returns where that leads.
func (c *corporate) atProvider(client *sweepClient, subject string) string {
	c.t.Helper()
	c.provider.subject = subject
	w := client.do(http.MethodGet, fmt.Sprintf("/auth/provider/%d", c.connection), nil, nil)
	require.True(c.t, strings.HasPrefix(w.Header().Get("Location"), c.provider.URL+"/auth?"), w.Header().Get("Location"))
	return client.do(http.MethodGet, strings.TrimPrefix(c.provider.meet(w.Header().Get("Location")), "https://erp.example.test"), nil, nil).Header().Get("Location")
}

// comes signs somebody in who has linked their account.
func (c *corporate) comes(subject string) *sweepClient {
	c.t.Helper()
	client := c.visitor()
	require.Equal(c.t, "/auth/provider/enter", c.atProvider(client, subject))
	page := client.do(http.MethodGet, "/auth/provider/enter", nil, nil).Body.String()
	client.csrf = csrfInput.FindStringSubmatch(page)[1]
	require.Equal(c.t, http.StatusSeeOther, client.do(http.MethodPost, "/auth/provider/enter", url.Values{"identity": {between(c.t, page, `name="identity" value="`, `"`)}}, nil).Code)
	inside := client.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"text/html"}})
	require.Empty(c.t, inside.Header().Get("Location"))
	client.csrf = csrfInput.FindStringSubmatch(inside.Body.String())[1]
	return client
}

// tries enters a password, whatever comes of it.
func (c *corporate) tries(name string) *sweepClient {
	client := c.visitor()
	client.open(c.t)
	require.Equal(c.t, http.StatusSeeOther, client.do(http.MethodPost, "/auth/login", url.Values{"email": {c.email(name)}, "password": {suitePassword}}, nil).Code)
	return client
}

// out is where somebody is sent who asks for a page, or nothing if they are in.
func (c *corporate) out(client *sweepClient) string {
	return client.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"text/html"}}).Header().Get("Location")
}

// underRule has the company sign in with its provider only, with boss as the one who keeps a password. It returns the
// secret of their second step.
func (c *corporate) underRule() string {
	c.t.Helper()
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "x", AccountName: "boss"})
	require.NoError(c.t, err)
	c.exec(`UPDATE users SET mfa_enabled=TRUE,totp_secret=$2 WHERE email=$1`, c.email("boss"), key.Secret())
	c.exec(`INSERT INTO company_sign_in_exceptions(company_id,user_id,added_by) SELECT $1,id,id FROM users WHERE email=$2`, c.company, c.email("boss"))
	c.exec(`INSERT INTO company_sign_in(company_id,connection_id,required_by) SELECT $1,$2,id FROM users WHERE email=$3`, c.company, c.connection, c.email("boss"))
	return key.Secret()
}

func (c *corporate) userID(name string) int64 {
	return c.id(`SELECT id FROM users WHERE email=$1`, c.email(name))
}

// TestAPasswordOnlyLinks: under the rule it links an account that has no identity yet, and nothing else.
func TestAPasswordOnlyLinks(t *testing.T) {
	c := newCorporate(t)
	ann, bob := c.user("ann", c.company), c.user("bob", c.company)
	c.links(ann, "ann-1")
	c.underRule()
	link := c.id(`SELECT id FROM user_identities WHERE user_id=$1`, ann)
	come := func(subject, password string) *sweepClient {
		t.Helper()
		visitor := c.visitor()
		require.Equal(t, "/auth/provider/link", c.atProvider(visitor, subject))
		visitor.open(t)
		require.Equal(t, "/auth/provider/link", visitor.do(http.MethodPost, "/auth/login", url.Values{"email": {c.email(password)}, "password": {suitePassword}}, nil).Header().Get("Location"))
		return visitor
	}
	confirm := func(visitor *sweepClient) int {
		page := visitor.do(http.MethodGet, "/auth/provider/link", nil, nil).Body.String()
		visitor.csrf = csrfInput.FindStringSubmatch(page)[1]
		return visitor.do(http.MethodPost, "/auth/provider/link", url.Values{"password": {suitePassword}, "identity": {between(t, page, `name="identity" value="`, `"`)}}, nil).Code
	}

	// Somebody who knows the password of a colleague.
	thief := come("thief-1", "ann")
	require.Equal(t, http.StatusBadRequest, confirm(thief), "the account has another identity")
	thief.do(http.MethodPost, fmt.Sprintf("/auth/provider/link/%d/remove", link), nil, nil)
	require.Equal(t, "ann-1", c.text(`SELECT STRING_AGG(subject,',') FROM user_identities WHERE user_id=$1`, ann))
	require.Equal(t, http.StatusBadRequest, confirm(thief))
	require.Contains(t, thief.do(http.MethodGet, "/auth/mfa/setup", nil, http.Header{"Accept": {"text/html"}}).Header().Get("Location"), "/auth/provider/", "nor do they switch a second step on")

	// The owner may, once the provider has said who they are. And whoever is linked is told.
	atWork := c.comes("ann-1")
	atWork.do(http.MethodPost, fmt.Sprintf("/auth/provider/link/%d/remove", link), nil, nil)
	require.Zero(t, c.id(`SELECT COUNT(*) FROM user_identities WHERE user_id=$1`, ann))
	require.Equal(t, http.StatusSeeOther, confirm(come("bob-1", "bob")))
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND title LIKE '%linked with an identity provider'`, bob))

	// With another provider of the same company it is not theirs to choose.
	other := c.id(`INSERT INTO connector_connections(company_id,type,provider,name,status,secret_ref) SELECT company_id,type,provider,'Second','healthy',secret_ref FROM connector_connections WHERE id=$1 RETURNING id`, c.connection)
	c.boss.quiet()
	_, said := c.boss.tell(fmt.Sprintf("/settings/integrations/%d/sign-in", other), url.Values{"action": {"require"}})
	require.Contains(t, said, "Sign in with this provider first", "nobody ever has")
	colleague := c.comes("bob-1")
	c.exec(`UPDATE company_sign_in SET connection_id=$2 WHERE company_id=$1`, c.company, other)
	require.Equal(t, fmt.Sprintf("/auth/provider/%d?open=%%2Fprofile", other), c.out(colleague))
}

// TestAPortalElsewhereDoesNotLiftTheRule: another company cannot let somebody in with a password.
func TestAPortalElsewhereDoesNotLiftTheRule(t *testing.T) {
	c := newCorporate(t)
	other, customer, _ := c.httpSuite.company("B")
	_, own, _ := c.httpSuite.company("C")
	carl := c.user("carl", c.company)
	c.user("seller", other, "portal.manage", "sales.customer.view")
	c.links(carl, "carl-1")
	accept := func(company, customer int64) *httptest.ResponseRecorder {
		guest := c.visitor()
		guest.open(t)
		return guest.sendJSON(http.MethodPost, "/portal/invitations/accept", fmt.Sprintf(`{"token":%q,"password":%q}`, c.invite(company, customer, c.email("carl")), suitePassword))
	}
	c.underRule()
	w := accept(other, customer)
	require.Equal(t, http.StatusConflict, w.Code)
	require.Contains(t, w.Body.String(), "Use another email")
	require.Zero(t, c.id(`SELECT COUNT(*) FROM portal_users WHERE user_id=$1`, carl))
	require.NotEmpty(t, c.out(c.tries("carl")))

	// Nor by opening one again that was closed before.
	member := c.id(`INSERT INTO portal_users(company_id,user_id,portal_type,customer_id,active) VALUES($1,$2,'CUSTOMER',$3,FALSE) RETURNING id`, other, carl, customer)
	_, said := c.signIn("seller").tell(fmt.Sprintf("/portal/admin/members/%d/access", member), url.Values{"active": {"true"}})
	require.Contains(t, said, "Use another email")
	require.EqualValues(t, 0, c.id(`SELECT COUNT(*) FROM portal_users WHERE user_id=$1 AND active`, carl))

	// That of their own company is no matter of this.
	c.exec(`UPDATE customers SET company_id=$2 WHERE id=$1`, own, c.company)
	c.exec(`DELETE FROM portal_invitations`)
	require.Equal(t, http.StatusOK, accept(c.company, own).Code)
	require.NotEmpty(t, c.out(c.tries("carl")))
}

// TestSomebodyCanAlwaysTakeTheRuleBack: whoever keeps a password keeps what it takes, or somebody is told.
func TestSomebodyCanAlwaysTakeTheRuleBack(t *testing.T) {
	c := newCorporate(t)
	secret := c.underRule()
	boss := c.userID("boss")
	admin := c.user("admin", c.company, append(append([]string{}, administrator...), "org.view", "org.edit")...)
	c.links(admin, "admin-1")
	manager := c.comes("admin-1")
	reads := func(client *sweepClient) string {
		return client.do(http.MethodGet, fmt.Sprintf("/settings/integrations/%d", c.connection), nil, nil).Body.String()
	}

	code, err := totp.GenerateCode(secret, time.Now())
	require.NoError(t, err)
	w := c.boss.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"disable"}, "password": {suitePassword}, "code": {code}}, nil)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "kept for emergencies")
	_, said := manager.tell(fmt.Sprintf("/access/users/%d", boss), url.Values{"action": {"close"}})
	require.Contains(t, said, "last account that can sign in")
	// While the connection is off nobody needs it, and it may come on again.
	c.exec(`UPDATE connector_connections SET status='disabled' WHERE id=$1`, c.connection)
	require.Equal(t, http.StatusBadRequest, c.boss.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"disable"}, "password": {suitePassword}, "code": {code}}, nil).Code)
	c.exec(`UPDATE connector_connections SET status='healthy' WHERE id=$1`, c.connection)
	assignment := c.id(`SELECT id FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2 AND role_id IN (SELECT role_id FROM role_permissions rp JOIN permissions p ON p.id=rp.permission_id AND p.name='org.edit')`, boss, c.company)
	_, said = manager.tell(fmt.Sprintf("/access/assignments/%d/end", assignment), url.Values{"person": {fmt.Sprint(boss)}})
	require.Contains(t, said, "last account that can sign in")
	require.Empty(t, c.out(c.boss))
	require.NotContains(t, reads(manager), "nobody can sign in")

	// Exceptions wait for changes of access: together they could take the last way in away.
	second := c.user("second", c.company, "org.view", "org.edit")
	c.exec(`UPDATE users SET mfa_enabled=TRUE,totp_secret='x' WHERE id=$1`, second)
	c.exec(`INSERT INTO company_sign_in_exceptions(company_id,user_id,added_by) VALUES($1,$2,$2)`, c.company, second)
	closing, err := c.pool.Begin(t.Context())
	require.NoError(t, err)
	require.NoError(t, signin.LockAccess(t.Context(), closing))
	_, err = closing.Exec(t.Context(), `UPDATE users SET is_active=FALSE WHERE id=$1`, second)
	require.NoError(t, err)
	removed := make(chan error, 1)
	go func() {
		removed <- auth.NewSingleSignOn(c.pool, nil, nil, "", false).Rules().Remove(t.Context(), c.company, boss, boss)
	}()
	c.waitForLock()
	require.NoError(t, closing.Commit(t.Context()))
	require.Error(t, <-removed)
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM company_sign_in_exceptions WHERE user_id=$1`, boss))

	// What nobody refuses: roles that end by themselves, and the operator. A password without a second step opens nothing.
	rules := auth.NewSingleSignOn(c.pool, nil, nil, "", false).Rules()
	repo := notifications.NewRepository(c.pool)
	notifier := notifications.NewDispatcher(notifications.NewService(repo), repo, nil, nil)
	require.NoError(t, rules.Watch(t.Context(), notifier))
	told := func() int64 {
		return c.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND title LIKE '%No way in for emergencies'`, admin)
	}
	require.Zero(t, told())
	c.exec(`UPDATE users SET mfa_enabled=FALSE,totp_secret=NULL WHERE id=$1`, boss)
	require.NotEmpty(t, c.out(c.tries("boss")))
	require.NoError(t, rules.Watch(t.Context(), notifier))
	require.NoError(t, rules.Watch(t.Context(), notifier))
	require.EqualValues(t, 1, told())
	require.Contains(t, reads(manager), "nobody can sign in")
}

// TestACompanySignsInWithItsProviderOnly: nobody with a password, except who keeps one for the day on which it is down.
func TestACompanySignsInWithItsProviderOnly(t *testing.T) {
	c := newCorporate(t)
	other, _, _ := c.httpSuite.company("B")
	ann, bob, eve := c.user("ann", c.company), c.user("bob", c.company), c.user("eve", c.company)
	c.user("reader", c.company, "org.view")
	c.user("stranger", other, "org.view", "org.edit")
	c.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, other, eve, c.role("guest"))
	says := func(want, said string) {
		t.Helper()
		require.Contains(t, said, want)
	}
	form := func(action string, more ...string) url.Values {
		f := url.Values{"action": {action}}
		for i := 0; i+1 < len(more); i += 2 {
			f.Set(more[i], more[i+1])
		}
		return f
	}
	at := fmt.Sprintf("/auth/provider/%d", c.connection)
	toProvider := at + "?open=%2Fprofile"

	// It has to be certain that the provider works, and that somebody can switch the rule off.
	says("Sign in with this provider first", c.say(c.boss, form("require")))
	c.links(ann, "ann-1")
	atWork := c.comes("ann-1")
	says("First choose at least one account", c.say(c.boss, form("require")))
	for _, who := range []string{"bob", "boss"} { // who may not change it, or has no second step
		says("to use the second step", c.say(c.boss, form("except", "email", c.email(who))))
	}
	says("does not work in this company alone", c.say(c.boss, form("except", "email", c.email("stranger"))))
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "x", AccountName: "boss"})
	require.NoError(t, err)
	c.exec(`UPDATE users SET mfa_enabled=TRUE,totp_secret=$2 WHERE email=$1`, c.email("boss"), key.Secret())
	says("may still use its password", c.say(c.boss, form("except", "email", " "+strings.ToUpper(c.email("boss")))))
	inOffice := c.signIn("bob")
	require.Equal(t, "", c.out(inOffice))
	says("From now on the people of this company", c.say(c.boss, form("require")))
	says("In force", c.boss.do(http.MethodGet, fmt.Sprintf("/settings/integrations/%d", c.connection), nil, nil).Body.String())

	// Sessions that began with a password are over at once, also for what is no page. Those of the provider go on.
	require.Equal(t, toProvider, c.out(inOffice))
	again := c.tries("bob")
	require.Equal(t, http.StatusUnauthorized, again.do(http.MethodGet, "/api/me", nil, http.Header{"Accept": {"application/json"}}).Code)
	require.Equal(t, "", c.out(atWork))
	require.Equal(t, "", c.out(c.boss), "an exception")
	require.Equal(t, "", c.out(c.signIn("eve")), "the provider of one company does not decide about another")
	require.Equal(t, "", c.out(c.signIn("stranger")))

	// Somebody new: once with the password that they were given, to link the account, and never again.
	c.exec(`UPDATE users SET password_change_required=TRUE WHERE id=$1`, bob)
	fresh := c.visitor()
	require.Equal(t, "/auth/provider/link", c.atProvider(fresh, "bob-1"))
	fresh.open(t)
	require.Equal(t, "/auth/provider/link", fresh.do(http.MethodPost, "/auth/login", url.Values{"email": {c.email("bob")}, "password": {suitePassword}}, nil).Header().Get("Location"))
	page := fresh.do(http.MethodGet, "/auth/provider/link", nil, nil).Body.String()
	fresh.csrf = csrfInput.FindStringSubmatch(page)[1]
	require.Equal(t, http.StatusSeeOther, fresh.do(http.MethodPost, "/auth/provider/link", url.Values{"password": {suitePassword}, "identity": {between(t, page, `name="identity" value="`, `"`)}}, nil).Code)
	require.Equal(t, int64(1), c.id(`SELECT COUNT(*) FROM user_identities WHERE user_id=$1`, bob))
	require.Equal(t, toProvider, c.out(fresh), "the password still opens nothing")
	c.comes("bob-1") // and nobody asks them to choose a password that they cannot use

	// The day on which the provider is down.
	emergency := c.visitor()
	emergency.open(t)
	require.Equal(t, "/auth/mfa/verify", emergency.do(http.MethodPost, "/auth/login", url.Values{"email": {c.email("boss")}, "password": {suitePassword}}, nil).Header().Get("Location"))
	code, err := totp.GenerateCode(key.Secret(), time.Now())
	require.NoError(t, err)
	emergency.csrf = csrfInput.FindStringSubmatch(emergency.do(http.MethodGet, "/auth/mfa/verify", nil, nil).Body.String())[1]
	emergency.do(http.MethodPost, "/auth/mfa/verify", url.Values{"code": {code}}, nil)
	require.Equal(t, "", c.out(emergency))
	require.Equal(t, int64(1), c.id(`SELECT COUNT(*) FROM audit_logs l JOIN users u ON u.id=l.actor_id WHERE u.email=$1 AND l.action='sign_in.exception'`, c.email("boss")))
	require.Equal(t, int64(1), c.id(`SELECT COUNT(*) FROM notifications n JOIN users u ON u.id=n.recipient_id WHERE u.email=$1 AND n.type='sign_in_exception'`, c.email("boss")))
	emergency = c.visitor()
	emergency.open(t)
	emergency.do(http.MethodPost, "/auth/login", url.Values{"email": {c.email("boss")}, "password": {suitePassword}}, nil)
	c.exec(`UPDATE users SET totp_last_step=0 WHERE email=$1`, c.email("boss"))
	emergency.csrf = csrfInput.FindStringSubmatch(emergency.do(http.MethodGet, "/auth/mfa/verify", nil, nil).Body.String())[1]
	emergency.do(http.MethodPost, "/auth/mfa/verify", url.Values{"code": {code}}, nil)
	require.Equal(t, int64(2), c.id(`SELECT COUNT(*) FROM notifications n JOIN users u ON u.id=n.recipient_id WHERE u.email=$1 AND n.type='sign_in_exception'`, c.email("boss")), "each time")

	// Nobody takes the last way in away, also not two people at once.
	second := c.user("second", c.company, "org.view", "org.edit")
	c.exec(`UPDATE users SET mfa_enabled=TRUE,totp_secret=$2 WHERE id=$1`, second, key.Secret())
	says("may still use its password", c.say(c.boss, form("except", "email", c.email("second"))))
	boss := c.id(`SELECT id FROM users WHERE email=$1`, c.email("boss"))
	rules := auth.NewSingleSignOn(c.pool, nil, []string{"everywhere"}, "", false).Rules()
	var both sync.WaitGroup
	for _, user := range []int64{boss, second} {
		both.Go(func() { _ = rules.Remove(t.Context(), c.company, boss, user) })
	}
	both.Wait()
	require.Equal(t, int64(1), c.id(`SELECT COUNT(*) FROM company_sign_in_exceptions WHERE company_id=$1`, c.company))
	c.exec(`INSERT INTO company_sign_in_exceptions(company_id,user_id,added_by) VALUES($1,$2,$2) ON CONFLICT DO NOTHING`, c.company, boss)
	c.exec(`DELETE FROM company_sign_in_exceptions WHERE user_id=$1`, second)
	says("First choose at least one account", c.say(c.boss, form("end", "user_id", fmt.Sprint(boss))))

	// Who may not, and who is of another company.
	reader := c.visitor()
	c.links(c.id(`SELECT id FROM users WHERE email=$1`, c.email("reader")), "reader-1")
	reader = c.comes("reader-1")
	path := fmt.Sprintf("/settings/integrations/%d/sign-in", c.connection)
	require.Equal(t, http.StatusForbidden, reader.do(http.MethodPost, path, form("release"), nil).Code)
	require.Equal(t, http.StatusNotFound, c.signIn("stranger").do(http.MethodPost, path, form("release"), nil).Code)

	// Without the connection the rule rests. Then it is taken back.
	c.exec(`UPDATE users SET password_change_required=FALSE WHERE id=$1`, bob)
	c.connected(false)
	require.Equal(t, "", c.out(c.signIn("bob")))
	c.connected(true)
	require.Equal(t, toProvider, c.out(c.tries("bob")))
	says("Passwords can be used again", c.say(c.boss, form("release")))
	require.Equal(t, "", c.out(c.signIn("bob")))
	require.Equal(t, "end_exception except release require", c.text(`SELECT STRING_AGG(DISTINCT action,' ' ORDER BY action) FROM audit_logs WHERE entity='sign_in_rule' AND company_id=$1`, c.company))
}

// TestTheProviderSignsPeopleOut: who leaves there leaves here, but not whoever has come again since.
func TestTheProviderSignsPeopleOut(t *testing.T) {
	c := newCorporate(t)
	ann, bob := c.user("ann", c.company), c.user("bob", c.company)
	c.links(ann, "ann-1")
	c.links(bob, "bob-1")
	dispatcher := outbox.NewDispatcher(c.pool, outbox.NewRepository(c.pool), slog.New(slog.DiscardHandler))
	dispatcher.Register(auth.LoggedOutEvent, auth.EndAtProvider(c.pool))
	c.exec(`UPDATE outbox_events SET published_at=NOW() WHERE published_at IS NULL`)
	notice := func(claims map[string]any) int {
		t.Helper()
		all := map[string]any{"iss": c.provider.URL, "aud": "odyssey", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(), "jti": uuid.NewString(), "events": map[string]any{"http://schemas.openid.net/event/backchannel-logout": map[string]any{}}}
		for k, v := range claims {
			if all[k] = v; v == nil {
				delete(all, k)
			}
		}
		r := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/webhooks/connectors/%d/%d", c.company, c.connection), strings.NewReader(url.Values{"logout_token": {c.provider.signed(all)}}.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		c.router.ServeHTTP(w, r)
		return w.Code
	}
	work := func() { require.NoError(t, dispatcher.ProcessPending(t.Context(), 10)) }
	require.Contains(t, c.boss.do(http.MethodGet, fmt.Sprintf("/settings/integrations/%d", c.connection), nil, nil).Body.String(), fmt.Sprintf("/webhooks/connectors/%d/%d", c.company, c.connection))

	c.provider.claims = func(claims map[string]any) { claims["sid"] = "s-" + fmt.Sprint(claims["sub"]) }
	here, there, colleague, own := c.comes("ann-1"), c.comes("ann-1"), c.comes("bob-1"), c.signIn("ann")
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sub": "ann-1"}))
	late := c.comes("ann-1") // before the worker comes to it
	c.exec(`UPDATE outbox_events SET created_at=NOW()-INTERVAL '3 seconds' WHERE event_type=$1`, auth.LoggedOutEvent)
	c.ageProviderBy(here, 10*time.Second)
	c.ageProviderBy(there, 10*time.Second)
	work()
	require.NotEmpty(t, c.out(here))
	require.NotEmpty(t, c.out(there))
	require.Empty(t, c.out(late), "they have signed in again")
	require.Empty(t, c.out(own), "a session with a password is no matter of the provider")
	require.Empty(t, c.out(colleague))
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM audit_logs WHERE actor_id=$1 AND action='sign_out.provider'`, ann))

	// Some providers name the session only. Others name somebody who is not known here.
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sid": "s-bob-1"}))
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sub": "nobody"}))
	c.exec(`UPDATE outbox_events SET created_at=NOW()+INTERVAL '1 second' WHERE event_type=$1 AND published_at IS NULL`, auth.LoggedOutEvent)
	work()
	require.NotEmpty(t, c.out(colleague))
	require.Empty(t, c.out(late))
	require.Zero(t, c.id(`SELECT COUNT(*) FROM outbox_events WHERE event_type=$1 AND published_at IS NULL`, auth.LoggedOutEvent))

	// The same notice once more, a little changed: it is about what was before it.
	c.exec(`UPDATE user_identities SET signed_out_at=NULL WHERE user_id=$1`, ann)
	five := c.comes("ann-1")
	c.ageProviderBy(five, 5*time.Minute)
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sub": "ann-1", "iat": time.Now().Add(-10 * time.Minute).Unix()}))
	work()
	require.Empty(t, c.out(five), "they came after it")
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sub": "ann-1", "iat": time.Now().Add(-4 * time.Minute).Unix()}))
	work()
	require.NotEmpty(t, c.out(five))

	c.exec(`UPDATE user_identities SET signed_out_at=NULL WHERE user_id=$1`, ann)
	six := c.comes("ann-1")
	c.ageProviderBy(six, 5*time.Minute)
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sub": "ann-1", "iat": nil}))
	work()
	require.NotEmpty(t, c.out(six), "without a time it counts from when it came")

	// Whoever is still on the way in, at the page that shows the account, when the provider signs them out.
	c.exec(`UPDATE user_identities SET signed_out_at=NULL`)
	half := c.visitor()
	require.Equal(t, "/auth/provider/enter", c.atProvider(half, "bob-1"))
	page := half.do(http.MethodGet, "/auth/provider/enter", nil, nil).Body.String()
	half.csrf = csrfInput.FindStringSubmatch(page)[1]
	require.Equal(t, http.StatusAccepted, notice(map[string]any{"sid": "s-bob-1"}))
	c.exec(`UPDATE outbox_events SET created_at=NOW()+INTERVAL '1 second' WHERE event_type=$1 AND published_at IS NULL`, auth.LoggedOutEvent)
	work()
	half.do(http.MethodPost, "/auth/provider/enter", url.Values{"identity": {between(t, page, `name="identity" value="`, `"`)}}, nil)
	require.NotEmpty(t, c.out(half))

	// Not with somebody else's word.
	c.provider.unsigned = true
	require.Equal(t, http.StatusUnauthorized, notice(map[string]any{"sub": "ann-1"}))
	c.provider.unsigned = false
	require.Equal(t, http.StatusUnauthorized, notice(map[string]any{"sub": "ann-1", "aud": "another"}))
}

// TestAForgottenPassword is replaced with a link that comes by email, once and for a short time.
func TestAForgottenPassword(t *testing.T) {
	c := newCorporate(t)
	ann := c.user("ann", c.company)
	c.links(ann, "ann-1")
	c.exec(`UPDATE users SET name='Ann <b>x</b>',password_change_required=TRUE WHERE id=$1`, ann)
	inspector := asynq.NewInspector(asynq.RedisClientOpt{Addr: c.redis})
	defer func() { _ = inspector.Close() }()
	mails := func() (all []jobs.SendEmailPayload) {
		waiting, err := inspector.ListPendingTasks(jobs.QueueDefault, asynq.PageSize(1000))
		if err != nil {
			return nil // nothing was ever queued
		}
		for _, task := range waiting {
			var mail jobs.SendEmailPayload
			if task.Type == jobs.TaskTypeSendEmail && json.Unmarshal(task.Payload, &mail) == nil && strings.Contains(mail.Subject, "Your password for Odyssey ERP") {
				all = append(all, mail)
			}
		}
		return all
	}
	forget := c.visitor()
	forget.open(t)
	require.Contains(t, forget.do(http.MethodGet, "/auth/login", nil, nil).Body.String(), `href="/auth/forgotten"`)
	forget.csrf = csrfInput.FindStringSubmatch(forget.do(http.MethodGet, "/auth/forgotten", nil, nil).Body.String())[1]
	csrf := regexp.MustCompile(`name="csrf_token" value="[^"]*"`)
	ask := func(email string) string {
		t.Helper()
		forget.do(http.MethodGet, "/auth/forgotten", nil, nil) // shows what was said before
		w := forget.do(http.MethodPost, "/auth/forgotten", url.Values{"email": {email}}, nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return csrf.ReplaceAllString(w.Body.String(), "")
	}
	arrives := func(n int) []jobs.SendEmailPayload {
		t.Helper()
		require.Eventually(t, func() bool { return len(mails()) >= n }, 10*time.Second, 20*time.Millisecond)
		return mails()
	}

	// The answer does not say whether there is such an account. Only an open one gets a mail.
	require.Equal(t, http.StatusBadRequest, forget.do(http.MethodPost, "/auth/forgotten", url.Values{"email": {"x"}}, nil).Code)
	c.user("gone", c.company)
	c.exec(`UPDATE users SET is_active=FALSE WHERE email=$1`, c.email("gone"))
	unknown := ask("nobody@example.test")
	require.Equal(t, unknown, ask(c.email("gone")))
	require.Equal(t, unknown, ask(" "+strings.ToUpper(c.email("ann"))))
	mail := arrives(1)[0]
	require.Equal(t, c.email("ann"), mail.To)
	require.Contains(t, mail.Body, "Ann &lt;b&gt;x&lt;/b&gt;")
	link := func(mail jobs.SendEmailPayload) string {
		return between(t, mail.Body, `href="https://erp.example.test/auth/new-password#token=`, `"`)
	}
	token := link(mail)
	require.Zero(t, c.id(`SELECT COUNT(*) FROM password_links WHERE token_digest=$1`, token), "only a digest is kept")
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM password_links WHERE user_id=$1`, ann))

	// A new password: every session ends, also at the provider, and nobody is signed in by the link.
	forget.do(http.MethodGet, "/auth/new-password", nil, nil)
	choose := func(token, password, again string) *httptest.ResponseRecorder {
		return forget.do(http.MethodPost, "/auth/new-password", url.Values{"token": {token}, "password": {password}, "confirmation": {again}}, nil)
	}
	c.exec(`UPDATE users SET password_change_required=FALSE WHERE id=$1`, ann)
	before := c.signIn("ann")
	for _, wrong := range [][2]string{{"short", "short"}, {"long enough", "something else"}, {strings.Repeat("x", 73), strings.Repeat("x", 73)}} {
		w := choose(token, wrong[0], wrong[1])
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Contains(t, w.Body.String(), token, "to try again")
	}
	require.Equal(t, "/auth/forgotten", choose("made up", "a new password", "a new password").Header().Get("Location"))
	require.Empty(t, c.out(before))
	require.Equal(t, "/auth/login", choose(token, "a new password", "a new password").Header().Get("Location"))
	require.NotEmpty(t, c.out(before))
	require.NotEmpty(t, c.out(forget))
	require.Zero(t, c.id(`SELECT COUNT(*) FROM user_identities WHERE user_id=$1`, ann))
	require.Equal(t, "/auth/forgotten", choose(token, "another password", "another password").Header().Get("Location"), "once")
	with := c.visitor()
	with.login(t, c.email("ann"), "a new password")
	require.Empty(t, c.out(with))
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM audit_logs WHERE actor_id=$1 AND action='password.reset_by_email'`, ann))
	require.EqualValues(t, 1, c.id(`SELECT COUNT(*) FROM notifications WHERE recipient_id=$1 AND type='password_reset'`, ann))

	// Not after half an hour, not for an account that was closed meanwhile, and one link takes the others with it.
	ask(c.email("ann"))
	second := link(arrives(2)[1])
	ask(c.email("ann"))
	third := link(arrives(3)[2])
	require.NotEqual(t, second, third)
	c.exec(`UPDATE password_links SET expires_at=NOW()-INTERVAL '1 second' WHERE token_digest=$1`, shared.Digest(second))
	require.Equal(t, "/auth/forgotten", choose(second, "another password", "another password").Header().Get("Location"))
	c.exec(`UPDATE users SET is_active=FALSE WHERE id=$1`, ann)
	require.Equal(t, "/auth/forgotten", choose(third, "another password", "another password").Header().Get("Location"))
	c.exec(`UPDATE users SET is_active=TRUE WHERE id=$1`, ann)

	// A guest of the portal chooses a longer one.
	c.exec(`INSERT INTO portal_users(company_id,user_id,portal_type) VALUES($1,$2,'EMPLOYEE')`, c.company, ann)
	w := choose(third, "11 letters.", "11 letters.")
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "at least 12 characters")
	c.exec(`DELETE FROM portal_users WHERE user_id=$1`, ann)

	// Three an hour for one address, so that nobody fills a mailbox. The answer stays the same.
	require.Equal(t, unknown, ask(c.email("ann")))
	time.Sleep(300 * time.Millisecond)
	require.Len(t, mails(), 3)

	// A password that was chosen since is newer than the link.
	dora := c.user("dora", c.company)
	ask(c.email("dora"))
	older := link(arrives(4)[3])
	c.exec(`UPDATE users SET session_epoch=session_epoch+1 WHERE id=$1`, dora) // as every new password does
	require.Equal(t, "/auth/forgotten", choose(older, "another password", "another password").Header().Get("Location"))

	// Where the provider lets people in, that is what they get, each of them. Whoever has not linked their account yet
	// needs a password for it.
	bob, carl := c.user("bob", c.company), c.user("carl", c.company)
	c.links(bob, "bob-1")
	c.links(carl, "carl-1")
	c.user("new", c.company)
	c.exec(`INSERT INTO company_sign_in(company_id,connection_id,required_by) VALUES($1,$2,$3)`, c.company, c.connection, bob)
	ask(c.email("bob"))
	arrives(5)
	ask(c.email("carl"))
	arrives(6)
	ask(c.email("new"))
	for i, mail := range arrives(7)[4:] {
		require.Equal(t, c.email([]string{"bob", "carl", "new"}[i]), mail.To)
		if i == 2 {
			require.NotEmpty(t, link(mail))
			continue
		}
		require.Contains(t, mail.Body, fmt.Sprintf(`href="https://erp.example.test/auth/provider/%d"`, c.connection))
		require.NotContains(t, mail.Body, "token")
	}

	// Down and up again.
	for _, step := range []string{"down", "up"} {
		migration, err := os.ReadFile("../../migrations/000255_sign_in_rules." + step + ".sql")
		require.NoError(t, err)
		c.exec(string(migration))
	}
}

// TestCoreHasNoForgottenPasswords: it gains no routes, and its page says whom to ask.
func TestCoreHasNoForgottenPasswords(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	visitor := &sweepClient{handler: f.router, peer: &f.peer}
	page := visitor.do(http.MethodGet, "/auth/login", nil, nil).Body.String()
	require.NotContains(t, page, "/auth/forgotten")
	require.Contains(t, page, "Hubungi administrator perusahaan Anda")
	for _, path := range []string{"/auth/forgotten", "/auth/new-password"} {
		require.Equal(t, http.StatusNotFound, visitor.do(http.MethodGet, path, nil, nil).Code)
	}
}
