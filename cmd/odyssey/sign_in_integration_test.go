//go:build integration

package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// browser is somebody at the sign-in form, at an address of their own.
func (f *httpSuite) browser() *sweepClient {
	c := &sweepClient{handler: f.router, peer: &f.peer}
	c.open(f.t)
	return c
}

// from makes a request from one address, unlike do, which uses another each time.
func (c *sweepClient) from(address, path string, form url.Values) (int, string) {
	last := *c.peer
	defer func() { *c.peer = last }()
	w := c.do(http.MethodPost, path, form, http.Header{"X-Forwarded-For": {address}})
	return w.Code, w.Body.String()
}

func (f *httpSuite) password(c *sweepClient, name, password string) (int, string) {
	w := c.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email(name)}, "password": {password}}, nil)
	c.readToken()
	return w.Code, w.Header().Get("Location")
}

// readToken takes the CSRF token of the next page, which signing in replaces.
func (c *sweepClient) readToken() {
	if m := csrfInput.FindStringSubmatch(c.do(http.MethodGet, "/profile", nil, nil).Body.String()); m != nil {
		c.csrf = m[1]
	}
}

// signedIn reports whether the browser is somebody.
func signedIn(c *sweepClient) bool {
	w := c.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"text/html"}})
	return w.Code == http.StatusOK
}

func codeOf(t *testing.T, secret string, steps int) string {
	code, err := totp.GenerateCode(secret, time.Now().Add(time.Duration(steps)*30*time.Second))
	require.NoError(t, err)
	return code
}

var (
	secretOnPage   = regexp.MustCompile(`second-step__secret">([A-Z2-7]+)<`)
	recoveryOnPage = regexp.MustCompile(`[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}-[A-Z2-7]{4}`)
)

// enable switches the second step on and returns its secret and recovery codes.
func (f *httpSuite) enable(c *sweepClient) (string, []string) {
	f.t.Helper()
	page := c.do(http.MethodGet, "/auth/mfa/setup", nil, nil).Body.String()
	require.Contains(f.t, page, "data:image/png;base64,")
	secret := secretOnPage.FindStringSubmatch(page)[1]
	wrong := c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"enable"}, "password": {"not mine"}, "code": {codeOf(f.t, secret, 0)}}, nil)
	require.Equal(f.t, http.StatusBadRequest, wrong.Code)
	require.Contains(f.t, wrong.Body.String(), "The password is not right")
	require.Contains(f.t, wrong.Body.String(), secret, "the secret stays while the form is corrected")
	w := c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"enable"}, "password": {suitePassword}, "code": {codeOf(f.t, secret, -1)}}, nil)
	require.Equal(f.t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(f.t, "no-store", w.Header().Get("Cache-Control"))
	codes := recoveryOnPage.FindAllString(w.Body.String(), -1)
	require.Len(f.t, codes, 10)
	return secret, codes
}

func (f *httpSuite) verify(c *sweepClient, code string) string {
	w := c.do(http.MethodPost, "/auth/mfa/verify", url.Values{"code": {code}}, nil)
	require.Equal(f.t, http.StatusSeeOther, w.Code, w.Body.String())
	c.readToken()
	return w.Header().Get("Location")
}

func TestSessionsEndWhenTheAccountChanges(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	user := f.user("worker", company, "org.view")
	visitor := f.browser()
	before := visitor.cookie.Value
	code, to := f.password(visitor, "worker", suitePassword)
	require.Equal(t, []any{http.StatusSeeOther, "/"}, []any{code, to})
	require.NotEqual(t, before, visitor.cookie.Value, "signing in gives a new id")
	require.True(t, signedIn(visitor))
	stolen := &sweepClient{handler: f.router, peer: &f.peer, cookie: &http.Cookie{Name: "odyssey_session", Value: before}}
	require.False(t, signedIn(stolen), "whoever knew the id of the visitor is not signed in")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM sessions WHERE user_id=$1 AND id=$2`, user, shared.Digest(visitor.cookie.Value)), "the list does not hold the id itself")

	late := stolen.do(http.MethodGet, "/api/me", nil, nil)
	require.Equal(t, http.StatusUnauthorized, late.Code)
	require.Empty(t, late.Result().Cookies(), "a page that still brings the old id does not take the new one away")
	require.Empty(t, f.browserless(http.MethodGet, "/healthz").Result().Cookies())

	laptop, phone := f.signIn("worker"), f.signIn("worker")
	form := url.Values{"current_password": {"wrong"}, "new_password": {"another-password-2"}, "confirm_password": {"another-password-2"}}
	laptop.do(http.MethodPost, "/settings/security/password", form, nil)
	require.True(t, signedIn(phone))
	form.Set("current_password", suitePassword)
	kept := laptop.cookie.Value
	laptop.do(http.MethodPost, "/settings/security/password", form, nil)
	require.NotEqual(t, kept, laptop.cookie.Value)
	require.True(t, signedIn(laptop), "the session that changed the password goes on")
	require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM sessions WHERE user_id=$1 AND id=$2`, user, shared.Digest(laptop.cookie.Value)), "and is in the list under its new id")
	w := phone.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"text/html"}})
	require.Equal(t, []any{http.StatusSeeOther, "/auth/login?open=%2Fprofile"}, []any{w.Code, w.Header().Get("Location")})
	require.Equal(t, http.StatusUnauthorized, f.signedOutScript(visitor))
	code, _ = f.password(f.browser(), "worker", suitePassword)
	require.Equal(t, http.StatusBadRequest, code)
	code, _ = f.password(f.browser(), "worker", "another-password-2")
	require.Equal(t, http.StatusSeeOther, code)

	// A password entered before it was changed does not count for the second step.
	secret, _ := func() (string, []string) {
		f.exec(`UPDATE users SET password_hash=(SELECT password_hash FROM users WHERE id=$2) WHERE id=$1`, user, f.user("twin", company))
		return f.enable(laptop)
	}()
	slow := f.browser()
	_, to = f.password(slow, "worker", suitePassword)
	require.Equal(t, "/auth/mfa/verify", to)
	f.exec(`UPDATE users SET session_epoch=session_epoch+1 WHERE id=$1`, user)
	require.Equal(t, "/auth/login", f.verify(slow, codeOf(t, secret, 0)))
	require.False(t, signedIn(slow))
	require.False(t, signedIn(laptop))
}

// TestAnOldPasswordDoesNotUndoANewOne: somebody who knows the old password changes it
// at the moment in which an administrator hands out another one.
func TestAnOldPasswordDoesNotUndoANewOne(t *testing.T) {
	f := newHTTPSuiteFor(t, "full")
	company, _, _ := f.company("A")
	user := f.user("worker", company)
	c := f.signIn("worker")
	tx, err := f.pool.Begin(t.Context())
	require.NoError(t, err)
	_, err = tx.Exec(t.Context(), `UPDATE users SET password_hash='reset',password_change_required=TRUE,session_epoch=session_epoch+1 WHERE id=$1`, user)
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.do(http.MethodPost, "/settings/security/password", url.Values{"current_password": {suitePassword}, "new_password": {"mine-again-4"}, "confirm_password": {"mine-again-4"}}, nil)
	}()
	require.Eventually(t, func() bool {
		return f.id(`SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type='Lock' AND query LIKE '%FROM users WHERE id=$1%' AND datname=current_database()`) > 0
	}, 5*time.Second, 20*time.Millisecond, "the change waits for the reset")
	require.NoError(t, tx.Commit(t.Context()))
	<-done
	require.Equal(t, "reset true", f.text(`SELECT password_hash||' '||password_change_required FROM users WHERE id=$1`, user))
}

// browserless is a request without a cookie, such as a health check.
func (f *httpSuite) browserless(method, path string) *httptest.ResponseRecorder {
	return (&sweepClient{handler: f.router, peer: &f.peer}).do(method, path, nil, nil)
}

// signedOutScript is what a page script gets for an ended session.
func (f *httpSuite) signedOutScript(c *sweepClient) int {
	return c.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"application/json"}}).Code
}

func TestTheSecondStep(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	user := f.user("worker", company, "org.view")
	owner, other := f.signIn("worker"), f.signIn("worker")
	secret, recovery := f.enable(owner)
	require.True(t, signedIn(owner))
	require.False(t, signedIn(other), "sessions without the second step end")
	stored := f.text(`SELECT totp_secret FROM users WHERE id=$1`, user)
	require.True(t, strings.HasPrefix(stored, "v1:"))
	require.NotContains(t, stored, secret)
	for _, code := range recovery {
		require.Zero(t, f.id(`SELECT COUNT(*) FROM user_recovery_codes WHERE code_hash LIKE '%'||$1||'%'`, strings.ReplaceAll(code, "-", "")))
	}

	enter := func() *sweepClient {
		c := f.browser()
		_, to := f.password(c, "worker", suitePassword)
		require.Equal(t, "/auth/mfa/verify", to)
		require.False(t, signedIn(c), "the password alone opens nothing")
		return c
	}
	c := enter()
	require.Equal(t, "/auth/mfa/verify", f.verify(c, "000000"))
	code := codeOf(t, secret, 0) // once: half a minute later it would be another one
	require.Equal(t, "/", f.verify(c, code))
	require.True(t, signedIn(c))
	again := enter()
	require.Equal(t, "/auth/mfa/verify", f.verify(again, code))
	require.Contains(t, again.do(http.MethodGet, "/auth/mfa/verify", nil, nil).Body.String(), "This code has been used")

	// One code, many requests at once: one of them signs in.
	entered := make([]string, 6)
	var wg sync.WaitGroup
	code = codeOf(t, secret, 1)
	for i := range entered {
		c, peer := enter(), 1000*(i+1)
		c.peer = &peer
		wg.Go(func() { entered[i] = f.verify(c, code) })
	}
	wg.Wait()
	require.Equal(t, 1, strings.Count(strings.Join(entered, " ")+" ", "/ "), entered)

	// A lost phone.
	c = enter()
	require.Equal(t, "/auth/mfa/setup", f.verify(c, strings.ToLower(recovery[3])))
	require.Contains(t, c.do(http.MethodGet, "/auth/mfa/setup", nil, nil).Body.String(), "<strong>9</strong>")
	require.Equal(t, "/auth/mfa/verify", f.verify(enter(), recovery[3]), "each works once")
	require.Equal(t, "sign_in.RECOVERY_CODE", f.text(`SELECT action FROM audit_logs WHERE entity='account_security' AND entity_id=$1::text ORDER BY id DESC LIMIT 1`, fmt.Sprint(user)))
	w := c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"codes"}, "password": {suitePassword}, "code": {recovery[4]}}, nil)
	fresh := recoveryOnPage.FindAllString(w.Body.String(), -1)
	require.Len(t, fresh, 10)
	require.NotContains(t, fresh, recovery[5])
	require.Equal(t, "/auth/mfa/verify", f.verify(enter(), recovery[5]))

	// Switching it off takes the password and a code.
	c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"disable"}, "password": {suitePassword}, "code": {"111111"}}, nil)
	require.Equal(t, "true", f.text(`SELECT mfa_enabled::text FROM users WHERE id=$1`, user))
	c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"disable"}, "password": {suitePassword}, "code": {fresh[0]}}, nil)
	require.Equal(t, "false ", f.text(`SELECT mfa_enabled||' '||COALESCE(totp_secret,'') FROM users WHERE id=$1`, user))
	require.True(t, signedIn(c))
	require.False(t, signedIn(owner))

	// Wrong codes are limited for the account, whatever address they come from.
	secret, _ = f.enable(c)
	guesser := enter()
	for range 12 {
		f.verify(guesser, "000000")
	}
	require.Equal(t, "/auth/mfa/verify", f.verify(guesser, codeOf(t, secret, 0)))
	require.Contains(t, enterAndSee(f, guesser), "Too many attempts")
}

// enterAndSee returns the last message of the verification page.
func enterAndSee(f *httpSuite, c *sweepClient) string {
	var last string
	for range 14 {
		last += c.do(http.MethodGet, "/auth/mfa/verify", nil, nil).Body.String()
	}
	return last
}

func TestPasswordsAreGuessedSlowly(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	f.user("worker", company, "org.view")
	try := func(address, name, password string) (int, string) {
		return f.browser().from(address, "/auth/login", url.Values{"email": {f.email(name)}, "password": {password}})
	}
	// Failures from one address, for any account; success does not count.
	for range 8 {
		code, _ := try("203.0.113.1", "worker", suitePassword)
		require.Equal(t, http.StatusSeeOther, code)
	}
	for i := range 20 {
		code, page := try("203.0.113.1", fmt.Sprint("nobody", i), "x")
		require.Equal(t, http.StatusBadRequest, code)
		require.Contains(t, page, "Email atau password tidak valid")
	}
	code, page := try("203.0.113.1", "worker", suitePassword)
	require.Equal(t, http.StatusTooManyRequests, code)
	require.Contains(t, page, "Too many attempts from your network")

	// An office that signs in at the same moment.
	codes := make([]int, 12)
	var wg sync.WaitGroup
	for i := range codes {
		name := fmt.Sprint("colleague", i)
		f.user(name, company)
		c, peer := f.browser(), 5000*(i+1)
		c.peer = &peer
		wg.Go(func() {
			codes[i], _ = c.from("203.0.113.9", "/auth/login", url.Values{"email": {f.email(name)}, "password": {suitePassword}})
		})
	}
	wg.Wait()
	require.NotContains(t, codes, http.StatusTooManyRequests)

	// The owner signs in from elsewhere, whatever somebody else is doing.
	for i := range 30 {
		try(fmt.Sprintf("203.0.113.%d", 100+i), "worker", "x")
	}
	code, _ = try("198.51.100.1", "worker", suitePassword)
	require.Equal(t, http.StatusSeeOther, code)
}

// TestTheEarlierSecondStepGoesOn: secrets were stored as they are. They keep
// working, the operator encrypts them, and a missing key is not a wrong code.
func TestTheEarlierSecondStepGoesOn(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	company, _, _ := f.company("A")
	user := f.user("worker", company, "org.view")
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "x", AccountName: "x"})
	require.NoError(t, err)
	f.exec(`UPDATE users SET mfa_enabled=TRUE,totp_secret=$2 WHERE id=$1`, user, key.Secret())
	enter := func(steps int) string {
		c := f.browser()
		f.password(c, "worker", suitePassword)
		return f.verify(c, codeOf(t, key.Secret(), steps))
	}
	require.Equal(t, "/", enter(-1))
	seal := func(master string) error {
		t.Setenv("APP_MASTER_KEY", master)
		vault, err := shared.NewVault()
		require.NoError(t, err)
		return pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error {
			_, err := signin.Seal(context.Background(), tx, vault)
			return err
		})
	}
	master := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	require.NoError(t, seal(master))
	require.NotContains(t, f.text(`SELECT totp_secret FROM users WHERE id=$1`, user), key.Secret())
	require.Equal(t, "/", enter(0))
	require.NoError(t, pgx.BeginFunc(context.Background(), f.pool, func(tx pgx.Tx) error { return signin.Reset(context.Background(), tx, f.email("worker")) }))
	_, to := f.password(f.browser(), "worker", suitePassword)
	require.Equal(t, "/", to, "the operator has switched it off")

	f.exec(`UPDATE users SET mfa_enabled=TRUE,totp_secret=$2 WHERE id=$1`, user, key.Secret())
	require.NoError(t, seal("another key"))
	c := f.browser()
	f.password(c, "worker", suitePassword)
	require.Equal(t, "/auth/mfa/verify", f.verify(c, codeOf(t, key.Secret(), 1)))
	require.Contains(t, c.do(http.MethodGet, "/auth/mfa/verify", nil, nil).Body.String(), "contact the administrator of the server")
}

// TestSignInsAreShownToTheCompanyOfTheUser: the audit log has no company, and a
// sign-in tells when somebody works.
func TestSignInsAreShownToTheCompanyOfTheUser(t *testing.T) {
	f := newHTTPSuiteFor(t, "v0.10-core")
	ours, _, _ := f.company("A")
	theirs, _, _ := f.company("B")
	f.user("auditor", ours, "finance.view_audit")
	f.user("colleague", ours)
	f.user("stranger", theirs)
	both := f.user("both", ours)
	f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) SELECT $1,user_id,role_id FROM rbac_user_role_assignments WHERE user_id=$2`, theirs, both)
	for _, name := range []string{"colleague", "stranger", "both"} {
		f.signIn(name)
	}
	auditor := f.signIn("auditor")
	day := func(n int) string { return time.Now().UTC().AddDate(0, 0, n).Format("2006-01-02") }
	page := auditor.do(http.MethodGet, "/audit?from="+day(-1)+"&to="+day(1), nil, nil).Body.String()
	page += auditor.do(http.MethodGet, "/audit/export.csv?from="+day(-1)+"&to="+day(1), nil, nil).Body.String()
	require.Contains(t, page, f.email("colleague"))
	require.NotContains(t, page, f.email("stranger"))
	require.NotContains(t, page, f.email("both"))
}
