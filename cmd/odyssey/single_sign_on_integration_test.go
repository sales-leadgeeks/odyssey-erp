//go:build integration

package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// identityProvider is a small OpenID provider: whoever arrives is subject, and claims changes what it says about them.
type identityProvider struct {
	*httptest.Server
	key      *rsa.PrivateKey
	subject  string
	claims   func(map[string]any)
	unsigned bool
	codes    map[string]url.Values // the question that each code answers
}

func newIdentityProvider(t *testing.T) *identityProvider {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	p := &identityProvider{key: key, subject: "ann-1", codes: map[string]url.Values{}}
	encode := base64.RawURLEncoding.EncodeToString
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, body any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"issuer": p.URL, "authorization_endpoint": p.URL + "/auth", "token_endpoint": p.URL + "/token", "jwks_uri": p.URL + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "kid": "1", "alg": "RS256", "use": "sig", "n": encode(key.N.Bytes()), "e": encode(big.NewInt(int64(key.E)).Bytes())}}})
	})
	mux.HandleFunc("/auth", func(w http.ResponseWriter, r *http.Request) { // for a browser
		http.Redirect(w, r, p.meet(r.URL.String()), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		question, known := p.codes[r.PostFormValue("code")]
		delete(p.codes, r.PostFormValue("code"))
		id, secret, _ := r.BasicAuth()
		if id == "" {
			id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
		}
		proof := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		if !known || id != "odyssey" || secret != "s3cret" || encode(proof[:]) != question.Get("code_challenge") || r.PostFormValue("redirect_uri") != question.Get("redirect_uri") {
			w.WriteHeader(http.StatusBadRequest)
			answer(w, map[string]any{"error": "invalid_grant"})
			return
		}
		claims := map[string]any{"iss": p.URL, "aud": "odyssey", "sub": p.subject, "email": p.subject + "@corp.test", "nonce": question.Get("nonce"), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
		if p.claims != nil {
			p.claims(claims)
		}
		body, _ := json.Marshal(claims)
		token := encode([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + encode(body)
		digest := sha256.Sum256([]byte(token))
		signature, _ := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
		if p.unsigned {
			signature[0] ^= 1
		}
		answer(w, map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": token + "." + encode(signature)})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// meet lets the visitor in who was sent to an address of the provider, and returns where they go from there.
func (p *identityProvider) meet(address string) string {
	at, _ := url.Parse(address)
	question := at.Query()
	code := fmt.Sprint("code-", len(p.codes), time.Now().UnixNano())
	p.codes[code] = question
	return question.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {question.Get("state")}}.Encode()
}

// TestPeopleSignInWithTheProviderOfTheirCompany: once linked, without a password, and only while they work in that
// company alone.
func TestPeopleSignInWithTheProviderOfTheirCompany(t *testing.T) {
	const home = "https://erp.example.test"
	t.Setenv("APP_BASE_URL", home)
	t.Setenv("CONNECTORS_DEVELOPMENT_MODE", "true") // the provider of this test has a private address
	t.Setenv("RBAC_GLOBAL_ROLES", "Everywhere")
	onBothProfiles(t, func(t *testing.T, f *httpSuite, _ bool) {
		provider := newIdentityProvider(t)
		company, _, _ := f.company("A")
		other, _, _ := f.company("B")
		ann, bob := f.user("ann", company), f.user("bob", company)
		f.user("boss", company, "org.view", "org.edit")
		visitor := func() *sweepClient { return &sweepClient{handler: f.router, peer: &f.peer} }
		show := func(c *sweepClient, path string) string {
			w := c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}})
			for i := 0; w.Code == http.StatusSeeOther && i < 5; i++ {
				w = c.do(http.MethodGet, w.Header().Get("Location"), nil, http.Header{"Accept": {"text/html"}})
			}
			return w.Body.String()
		}
		signedIn := func(c *sweepClient) bool {
			return c.do(http.MethodGet, "/profile", nil, nil).Code == http.StatusOK
		}

		// The company connects its provider and gives the link to its people.
		boss := f.signIn("boss")
		connect := func() int64 {
			_, body := boss.tell("/settings/integrations", url.Values{"provider": {"oidc"}, "name": {"Corp login"}, "secret": {fmt.Sprintf(`{"issuer":%q,"client_id":"odyssey","client_secret":"s3cret"}`, provider.URL)}})
			id := f.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, company)
			require.Contains(t, body, fmt.Sprintf("%s/auth/sso/login?connection_id=%d", home, id))
			require.Contains(t, body, home+"/auth/sso/callback")
			return id
		}
		connection := connect()
		start := fmt.Sprintf("/auth/sso/login?connection_id=%d", connection)
		require.Contains(t, show(visitor(), start), "Single sign-on of this company is off")
		status := func(status string) {
			boss.tell(fmt.Sprintf("/settings/integrations/%d/status", connection), url.Values{"status": {status}})
		}
		status("healthy")

		// begin follows the link to the provider and returns the way back.
		begin := func(c *sweepClient) string {
			w := c.do(http.MethodGet, start, nil, nil)
			require.Equal(t, http.StatusSeeOther, w.Code)
			require.True(t, strings.HasPrefix(w.Header().Get("Location"), provider.URL+"/auth?"), w.Header().Get("Location"))
			return strings.TrimPrefix(provider.meet(w.Header().Get("Location")), home)
		}

		// Nobody knows ann yet: she signs in with her password once, and links her account with it.
		c := visitor()
		require.Contains(t, show(c, begin(c)), "Sign in once with your password to link your account")
		require.False(t, signedIn(c))
		c.open(t)
		w := c.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email("ann")}, "password": {suitePassword}}, nil)
		require.Equal(t, "/auth/sso/link", w.Header().Get("Location"))
		page := show(c, "/auth/sso/link")
		c.csrf = csrfInput.FindStringSubmatch(page)[1]
		require.Contains(t, page, "ann-1@corp.test")
		require.Contains(t, page, f.email("ann"))
		require.Contains(t, page, "can sign in as you")
		links := func(user int64) int64 {
			return f.id(`SELECT COUNT(*) FROM user_identities WHERE user_id=$1`, user)
		}
		_, body := c.tell("/auth/sso/link", url.Values{"password": {"wrong"}})
		require.NotContains(t, body, "The account is linked")
		require.Zero(t, links(ann))
		_, body = c.tell("/auth/sso/link", url.Values{"password": {suitePassword}})
		require.Contains(t, body, "The account is linked")
		require.EqualValues(t, 1, links(ann))
		require.Contains(t, show(c, "/auth/sso/link"), "It took too long, or began in another browser", "used up")

		// From now on without.
		enter := func() *sweepClient {
			t.Helper()
			c := visitor()
			w := c.do(http.MethodGet, begin(c), nil, nil)
			require.Equal(t, "/", w.Header().Get("Location"))
			require.True(t, signedIn(c))
			return c
		}
		c = enter()
		require.Contains(t, show(c, "/profile"), f.email("ann"))
		require.EqualValues(t, 1, f.id(`SELECT COUNT(*) FROM audit_logs WHERE actor_id=$1 AND action='sign_in.sso'`, ann))

		// Only by the way that this browser began, once, and with a word of the provider for it.
		refused := func(c *sweepClient, back, says string) {
			t.Helper()
			require.Contains(t, show(c, back), says)
			require.False(t, signedIn(c))
		}
		const expired, failed = "It took too long, or began in another browser", "did not confirm who you are"
		c = visitor()
		back := begin(c)
		refused(visitor(), back, expired)
		refused(c, strings.Replace(back, "state=", "state=x", 1), expired)
		show(c, back)
		require.True(t, signedIn(c), "an address that somebody else made up does not spoil it")
		require.Contains(t, show(c, back), expired, "once")
		c = visitor()
		back = begin(c)
		refused(c, "/auth/sso/callback?error=access_denied&"+back[strings.Index(back, "state="):], failed)
		for name, change := range map[string]func(map[string]any){
			"of another sign-in": func(c map[string]any) { c["nonce"] = "x" }, "for another program": func(c map[string]any) { c["aud"] = "x" },
			"of another provider": func(c map[string]any) { c["iss"] = "https://x.test" }, "too old": func(c map[string]any) { c["exp"] = time.Now().Add(-time.Hour).Unix() },
			"about nobody": func(c map[string]any) { c["sub"] = "" },
		} {
			provider.claims = change
			c = visitor()
			refused(c, begin(c), failed)
			provider.claims = nil
			t.Log("a token", name)
		}
		provider.unsigned = true
		c = visitor()
		refused(c, begin(c), failed)
		provider.unsigned = false

		// Switched off, and the session that began there ends; on again.
		c, own := enter(), f.signIn("ann")
		status("disabled")
		require.False(t, signedIn(c))
		require.True(t, signedIn(own), "a session that began with a password")
		status("healthy")

		// Too old for a provider that cannot say that somebody has left.
		c = enter()
		store := redis.NewClient(&redis.Options{Addr: f.redis})
		defer func() { _ = store.Close() }()
		stored, err := store.Get(t.Context(), "session:"+c.cookie.Value).Result()
		require.NoError(t, err)
		since := fmt.Sprintf(`\"Since\":%d`, time.Now().Unix()/100)
		require.Contains(t, stored, since)
		require.NoError(t, store.Set(t.Context(), "session:"+c.cookie.Value, strings.Replace(stored, since, fmt.Sprintf(`\"Since\":%d`, time.Now().Add(-13*time.Hour).Unix()/100), 1), time.Hour).Err())
		w = c.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"text/html"}})
		require.Equal(t, start, w.Header().Get("Location"), "back to where they came from")

		// In another company as well, or in all: not with the provider of one.
		const elsewhere = "does not work in this company alone"
		c = enter()
		role := f.role("guest")
		everywhere := f.id(`INSERT INTO roles(name,description) VALUES('everywhere','suite') ON CONFLICT (name) DO UPDATE SET description='suite' RETURNING id`)
		for _, reach := range []struct{ begins, ends string }{
			{fmt.Sprintf(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from) VALUES(%d,%d,%d,NOW()+INTERVAL '9 days')`, other, ann, role), fmt.Sprintf(`DELETE FROM rbac_user_role_assignments WHERE user_id=%d AND company_id=%d`, ann, other)},
			{fmt.Sprintf(`INSERT INTO user_roles(user_id,role_id) VALUES(%d,%d)`, ann, everywhere), fmt.Sprintf(`DELETE FROM user_roles WHERE user_id=%d AND role_id=%d`, ann, everywhere)},
			{fmt.Sprintf(`INSERT INTO portal_users(company_id,user_id,portal_type) VALUES(%d,%d,'EMPLOYEE')`, other, ann), fmt.Sprintf(`DELETE FROM portal_users WHERE user_id=%d`, ann)},
			{fmt.Sprintf(`UPDATE users SET is_active=FALSE WHERE id=%d`, ann), fmt.Sprintf(`UPDATE users SET is_active=TRUE WHERE id=%d`, ann)},
		} {
			c = enter()
			f.exec(reach.begins)
			require.False(t, signedIn(c), reach.begins)
			c = visitor()
			refused(c, begin(c), elsewhere)
			f.exec(reach.ends)
		}
		f.exec(`INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id) VALUES($1,$2,$3)`, other, bob, role)
		provider.subject = "bob-1"
		c = f.signIn("bob")
		page = show(c, begin(c))
		c.csrf = csrfInput.FindStringSubmatch(page)[1]
		_, body = c.tell("/auth/sso/link", url.Values{"password": {suitePassword}})
		require.Contains(t, body, elsewhere)
		require.Zero(t, links(bob))
		f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2`, bob, other)

		// What ann has linked is hers.
		provider.subject = "ann-1"
		c = f.signIn("bob")
		identity := f.id(`SELECT id FROM user_identities WHERE user_id=$1`, ann)
		remove := fmt.Sprintf("/auth/sso/link/%d/remove", identity)
		c.tell(remove, nil)
		require.EqualValues(t, 1, links(ann))
		c = enter()
		c.open(t)
		require.Contains(t, show(c, "/auth/mfa/setup"), remove)

		// With a second step of her own she takes that one too.
		c = f.signIn("ann")
		c.csrf = csrfInput.FindStringSubmatch(show(c, "/auth/mfa/setup"))[1]
		secret := between(t, show(c, "/auth/mfa/setup"), `second-step__secret">`, "<")
		code := func(ahead time.Duration) url.Values {
			code, err := totp.GenerateCode(secret, time.Now().Add(ahead))
			require.NoError(t, err)
			return url.Values{"code": {code}}
		}
		form := code(0)
		form.Set("action", "enable")
		form.Set("password", suitePassword)
		require.Contains(t, c.do(http.MethodPost, "/auth/mfa/setup", form, nil).Body.String(), "Simpan kode pemulihan")
		c = visitor()
		w = c.do(http.MethodGet, begin(c), nil, nil)
		require.Equal(t, "/auth/mfa/verify", w.Header().Get("Location"))
		require.False(t, signedIn(c))
		c.csrf = csrfInput.FindStringSubmatch(show(c, "/auth/mfa/verify"))[1]
		c.do(http.MethodPost, "/auth/mfa/verify", code(30*time.Second), nil)
		require.True(t, signedIn(c))
		status("disabled")
		require.False(t, signedIn(c), "it began at the provider all the same")
		status("healthy")
		f.exec(`UPDATE users SET mfa_enabled=FALSE WHERE id=$1`, ann)

		// A connection with a new secret goes on with the same people.
		first := connection
		connection = connect()
		start = fmt.Sprintf("/auth/sso/login?connection_id=%d", connection)
		status("healthy")
		require.NotEqual(t, first, connection)
		c = enter()

		// A new password throws everybody out who came another way.
		f.exec(`UPDATE users SET password_hash='changed' WHERE id=$1`, ann)
		require.Zero(t, links(ann))
		require.False(t, signedIn(c))
	})
}

func between(t *testing.T, text, from, to string) string {
	t.Helper()
	_, rest, found := strings.Cut(text, from)
	require.True(t, found, from)
	out, _, _ := strings.Cut(rest, to)
	return strings.TrimSpace(out)
}

// TestSomebodyWhoFollowsALinkKeepsTheirSession: the browser leaves the cookie out when a link on another site is
// followed. They get a page that opens the address again, and no session in the place of theirs.
func TestSomebodyWhoFollowsALinkKeepsTheirSession(t *testing.T) {
	f := newHTTPSuite(t)
	open := func(path, site, dest string) *httptest.ResponseRecorder {
		c := &sweepClient{handler: f.router, peer: &f.peer}
		return c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}, "Sec-Fetch-Site": {site}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {dest}})
	}
	w := open(`/finance/ar/invoices/1?x="><b>&y=1`, "cross-site", "document")
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, w.Header().Values("Set-Cookie"))
	require.Contains(t, w.Body.String(), `<meta http-equiv="refresh" content="0;url=/finance/ar/invoices/1?x=`)
	require.NotContains(t, w.Body.String(), "<b>")
	require.Equal(t, "/auth/login", open("/finance/ar/invoices/1", "same-origin", "document").Header().Get("Location"))
	require.Equal(t, "/auth/login", open("/finance/ar/invoices/1", "none", "document").Header().Get("Location"))
	require.NotContains(t, open("//evil.test/x", "cross-site", "document").Body.String(), "url=//evil.test")
	require.NotContains(t, open("/finance/ar/invoices/1", "cross-site", "iframe").Body.String(), "refresh")
}
