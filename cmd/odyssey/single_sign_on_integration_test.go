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
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp/totp"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// identityProvider is a small OpenID provider: whoever arrives is subject, and claims changes what it says about them.
type identityProvider struct {
	*httptest.Server
	key      *rsa.PrivateKey
	subject  string
	claims   func(map[string]any)
	unsigned bool
	asked    int                   // for a token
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
		p.asked++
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
		answer(w, map[string]any{"access_token": "x", "token_type": "Bearer", "id_token": p.signed(claims)})
	})
	p.Server = httptest.NewServer(mux)
	t.Cleanup(p.Close)
	return p
}

// signed is a token of the provider.
func (p *identityProvider) signed(claims map[string]any) string {
	encode := base64.RawURLEncoding.EncodeToString
	body, _ := json.Marshal(claims)
	token := encode([]byte(`{"alg":"RS256","kid":"1"}`)) + "." + encode(body)
	digest := sha256.Sum256([]byte(token))
	signature, _ := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
	if p.unsigned {
		signature[0] ^= 1
	}
	return token + "." + encode(signature)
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
		var known http.Header // the browser remembers who entered with a provider
		boss := f.signIn("boss")
		connect := func() int64 {
			_, body := boss.tell("/settings/integrations", url.Values{"provider": {"oidc"}, "name": {"Corp login"}, "secret": {fmt.Sprintf(`{"issuer":%q,"client_id":"odyssey","client_secret":"s3cret"}`, provider.URL)}})
			id := f.id(`SELECT MAX(id) FROM connector_connections WHERE company_id=$1`, company)
			require.Contains(t, body, fmt.Sprintf("<code>%s/auth/provider/%d</code>", home, id))
			require.Contains(t, body, fmt.Sprintf("<code>%s/auth/provider/%d/return</code>", home, id))
			return id
		}
		connection := connect()
		start := fmt.Sprintf("/auth/provider/%d", connection)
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
		require.Equal(t, "/auth/provider/link", w.Header().Get("Location"))
		page := show(c, "/auth/provider/link")
		c.csrf = csrfInput.FindStringSubmatch(page)[1]
		require.Contains(t, page, "ann-1@corp.test")
		require.Contains(t, page, f.email("ann"))
		require.Contains(t, page, "can sign in as you")
		mark := func(page string) string { return between(t, page, `name="identity" value="`, `"`) }
		first := mark(page)
		// Another identity arrives in another tab: the page that names ann-1 does not link it.
		provider.subject = "colleague-7"
		page = show(c, begin(c))
		require.Contains(t, page, "colleague-7@corp.test")
		_, body := c.tell("/auth/provider/link", url.Values{"password": {suitePassword}, "identity": {first}})
		require.Contains(t, body, "The identity has changed since this page was opened")
		provider.subject = "ann-1"
		page = show(c, begin(c))
		require.Equal(t, first, mark(page))
		links := func(user int64) int64 {
			return f.id(`SELECT COUNT(*) FROM user_identities WHERE user_id=$1`, user)
		}
		_, body = c.tell("/auth/provider/link", url.Values{"password": {"wrong"}, "identity": {first}})
		require.NotContains(t, body, "The account is linked")
		require.Zero(t, links(ann))
		_, body = c.tell("/auth/provider/link", url.Values{"password": {suitePassword}, "identity": {first}})
		require.Contains(t, body, "The account is linked")
		require.EqualValues(t, 1, links(ann))
		require.Contains(t, show(c, "/auth/provider/link"), "It took too long, or began in another browser", "used up")

		// From now on without. In a browser where nobody has done so yet they are asked whether it is their account:
		// somebody else may have sent them there to work in another one.
		asked := func(c *sweepClient, back, user string) {
			t.Helper()
			w := c.do(http.MethodGet, back, nil, nil)
			require.Equal(t, "/auth/provider/enter", w.Header().Get("Location"))
			require.False(t, signedIn(c))
			page := show(c, "/auth/provider/enter")
			require.Contains(t, page, f.email(user))
			c.csrf = csrfInput.FindStringSubmatch(page)[1]
			require.Equal(t, http.StatusBadRequest, c.do(http.MethodPost, "/auth/provider/enter", url.Values{"identity": {"x"}}, nil).Code)
			require.False(t, signedIn(c))
			w = c.do(http.MethodPost, "/auth/provider/enter", url.Values{"identity": {mark(page)}}, http.Header{"User-Agent": {"x\xff"}})
			require.Equal(t, http.StatusSeeOther, w.Code)
			for _, cookie := range w.Result().Cookies() {
				if cookie.Name == "odyssey_provider" {
					known = http.Header{"Cookie": {cookie.Name + "=" + cookie.Value}}
				}
			}
		}
		c = visitor()
		asked(c, begin(c), "ann")
		require.True(t, signedIn(c))
		require.NotNil(t, known)
		enter := func() *sweepClient {
			t.Helper()
			c := visitor()
			w := c.do(http.MethodGet, begin(c), nil, known)
			require.Equal(t, "/", w.Header().Get("Location"))
			require.True(t, signedIn(c))
			return c
		}
		c = enter()
		require.Contains(t, show(c, "/profile"), f.email("ann"))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM audit_logs WHERE actor_id=$1 AND action='sign_in.sso'`, ann))
		require.EqualValues(t, 2, f.id(`SELECT COUNT(*) FROM sessions WHERE user_id=$1 AND expires_at BETWEEN NOW()+INTERVAL '11 hours' AND NOW()+INTERVAL '13 hours'`, ann))

		// If that cannot be written down, nobody is in.
		f.exec(`ALTER TABLE sessions ADD CONSTRAINT suite_refuses CHECK (ua<>'refuse me')`)
		c = visitor()
		w = c.do(http.MethodGet, begin(c), nil, http.Header{"Cookie": known["Cookie"], "User-Agent": {"refuse me"}})
		f.exec(`ALTER TABLE sessions DROP CONSTRAINT suite_refuses`)
		require.Equal(t, http.StatusInternalServerError, w.Code)
		require.False(t, signedIn(c))

		// What one provider answers is not taken to another one, whose company could use it.
		theirs := newIdentityProvider(t)
		f.user("mallory", other, "org.view", "org.edit")
		mallory := f.signIn("mallory")
		mallory.tell("/settings/integrations", url.Values{"provider": {"oidc"}, "name": {"Theirs"}, "secret": {fmt.Sprintf(`{"issuer":%q,"client_id":"odyssey","client_secret":"s3cret"}`, theirs.URL)}})
		their := f.id(`SELECT id FROM connector_connections WHERE company_id=$1`, other)
		mallory.tell(fmt.Sprintf("/settings/integrations/%d/status", their), url.Values{"status": {"healthy"}})
		c = visitor()
		w = c.do(http.MethodGet, fmt.Sprintf("/auth/provider/%d", their), nil, nil)
		left, err := url.Parse(w.Header().Get("Location"))
		require.NoError(t, err)
		require.True(t, strings.HasPrefix(left.String(), theirs.URL))
		fromOurs := provider.meet(provider.URL + "/auth?" + url.Values{"redirect_uri": {fmt.Sprintf("%s/auth/provider/%d/return", home, connection)}, "state": {left.Query().Get("state")}, "nonce": {"n"}, "code_challenge": {"c"}}.Encode())
		require.Contains(t, show(c, strings.TrimPrefix(fromOurs, home)), "It took too long, or began in another browser")
		require.Zero(t, theirs.asked)
		c = visitor()
		before := provider.asked
		require.Contains(t, show(c, begin(c)+"&iss="+url.QueryEscape(theirs.URL)), "did not confirm who you are")
		require.Equal(t, before, provider.asked, "a provider that names itself is believed before anything is sent to ours")

		// Whoever is signed in stays who they are, and with a password for as long as that lasts.
		c = f.signIn("ann")
		id := c.cookie.Value
		require.Equal(t, "/", c.do(http.MethodGet, begin(c), nil, known).Header().Get("Location"))
		require.Equal(t, id, c.cookie.Value)
		status("disabled")
		require.True(t, signedIn(c))
		status("healthy")
		c = f.signIn("bob")
		require.Contains(t, show(c, begin(c)), "Another account is signed in")
		require.Contains(t, show(c, "/profile"), f.email("bob"))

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
		c.do(http.MethodGet, back, nil, known)
		require.True(t, signedIn(c), "an address that somebody else made up does not spoil it")
		require.Contains(t, show(c, back), expired, "once")
		c = visitor()
		back = begin(c)
		refused(c, start+"/return?error=access_denied&"+back[strings.Index(back, "state="):], failed)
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
		require.Equal(t, start+"?open=%2Fprofile", w.Header().Get("Location"), "back to where they came from")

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
		_, body = c.tell("/auth/provider/link", url.Values{"password": {suitePassword}, "identity": {mark(page)}})
		require.Contains(t, body, elsewhere)
		require.Zero(t, links(bob))
		f.exec(`DELETE FROM rbac_user_role_assignments WHERE user_id=$1 AND company_id=$2`, bob, other)

		// What ann has linked is hers.
		provider.subject = "ann-1"
		c = f.signIn("bob")
		identity := f.id(`SELECT id FROM user_identities WHERE user_id=$1`, ann)
		remove := fmt.Sprintf("/auth/provider/link/%d/remove", identity)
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
		w = c.do(http.MethodGet, begin(c), nil, known)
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
		old := connection
		connection = connect()
		start = fmt.Sprintf("/auth/provider/%d", connection)
		status("healthy")
		require.NotEqual(t, old, connection)
		c = enter()

		// The page that they wanted, also when they have to come again.
		start += "?open=" + url.QueryEscape("/profile?x=1")
		c = visitor()
		require.Equal(t, "/profile?x=1", c.do(http.MethodGet, begin(c), nil, known).Header().Get("Location"))
		start = strings.Replace(start, url.QueryEscape("/profile?x=1"), url.QueryEscape("//evil.test"), 1)
		c = visitor()
		require.Equal(t, "/", c.do(http.MethodGet, begin(c), nil, known).Header().Get("Location"))
		start, _, _ = strings.Cut(start, "?")
		f.ageProvider(c)
		require.Equal(t, start+"?open=%2Fprofile%3Fx%3D2", c.do(http.MethodGet, "/profile?x=2", nil, http.Header{"Accept": {"text/html"}}).Header().Get("Location"))
		c = enter()

		// Without the link the form is next, not the provider that would offer it again.
		c.csrf = csrfInput.FindStringSubmatch(show(c, "/auth/mfa/setup"))[1]
		c.do(http.MethodPost, fmt.Sprintf("/auth/provider/link/%d/remove", f.id(`SELECT id FROM user_identities WHERE user_id=$1`, ann)), nil, nil)
		require.Zero(t, links(ann))
		require.Equal(t, "/auth/login?open=%2Fprofile", c.do(http.MethodGet, "/profile", nil, http.Header{"Accept": {"text/html"}}).Header().Get("Location"))

		// A new password throws everybody out who came another way, but not whoever has chosen it.
		f.exec(`INSERT INTO user_identities(company_id,user_id,issuer,subject) VALUES($1,$2,$3,'ann-1')`, company, ann, provider.URL)
		c = visitor()
		asked(c, begin(c), "ann")
		elsewhereToo := enter()
		c.csrf = csrfInput.FindStringSubmatch(show(c, "/settings"))[1]
		_, body = c.tell("/settings/security/password", url.Values{"current_password": {suitePassword}, "new_password": {"another-one-1"}, "confirm_password": {"another-one-1"}})
		require.Contains(t, body, "The password is changed")
		require.Zero(t, links(ann))
		require.True(t, signedIn(c))
		require.False(t, signedIn(elsewhereToo))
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
// followed. They get a page that opens the address again, once, and no session in the place of theirs.
func TestSomebodyWhoFollowsALinkKeepsTheirSession(t *testing.T) {
	f := newHTTPSuite(t)
	open := func(path, site, dest string) *httptest.ResponseRecorder {
		c := &sweepClient{handler: f.router, peer: &f.peer}
		return c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}, "Sec-Fetch-Site": {site}, "Sec-Fetch-Mode": {"navigate"}, "Sec-Fetch-Dest": {dest}})
	}
	w := open(`/finance/ar/invoices/1?x="><b>&y=1`, "cross-site", "document")
	require.Equal(t, http.StatusOK, w.Code)
	require.Empty(t, w.Header().Values("Set-Cookie"))
	require.Contains(t, w.Body.String(), `<a id="arrive" href="/finance/ar/invoices/1?x=`)
	require.Contains(t, w.Body.String(), `&amp;y=1&amp;arrived=1">`)
	require.Contains(t, w.Body.String(), `<script src="/static/js/pages/arrive.js"></script>`)
	require.NotContains(t, w.Body.String(), "<b>")
	require.Equal(t, http.StatusOK, open("/static/js/pages/arrive.js", "same-origin", "script").Code)
	w = open("/auth/login?arrived=1", "cross-site", "document")
	require.Empty(t, w.Header().Values("Set-Cookie"), "another site can write the mark, too")
	require.Contains(t, w.Body.String(), `<a id="arrive" href="/auth/login?arrived=1">`)
	require.NotContains(t, w.Body.String(), "<script", "so it takes a click, or it could go on for ever")
	require.NotContains(t, w.Body.String(), "refresh")
	require.Equal(t, "/auth/login?open=%2Ffinance%2Far%2Finvoices%2F1", open("/finance/ar/invoices/1", "same-origin", "document").Header().Get("Location"))
	require.Equal(t, "/auth/login?open=%2Ffinance%2Far%2Finvoices%2F1", open("/finance/ar/invoices/1", "none", "document").Header().Get("Location"))
	require.NotContains(t, open("//evil.test/x", "cross-site", "document").Body.String(), "arrive")
	require.NotContains(t, open("/finance/ar/invoices/1", "cross-site", "iframe").Body.String(), "arrive.js")
}

// TestSigningInLeadsToThePageThatWasOpened, also after the second step, and never to another site.
func TestSigningInLeadsToThePageThatWasOpened(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	user := f.user("ann", company)
	html := http.Header{"Accept": {"text/html"}}
	enter := func(open string) string {
		c := &sweepClient{handler: f.router, peer: &f.peer}
		c.open(t)
		return c.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email("ann")}, "password": {suitePassword}, "open": {open}}, nil).Header().Get("Location")
	}
	visitor := &sweepClient{handler: f.router, peer: &f.peer}
	to := visitor.do(http.MethodGet, "/finance/ar/invoices/7?x=1&y=%22", nil, html).Header().Get("Location")
	require.Equal(t, "/auth/login?open="+url.QueryEscape("/finance/ar/invoices/7?x=1&y=%22"), to)
	page := visitor.do(http.MethodGet, to, nil, html).Body.String()
	require.Contains(t, page, `name="open" value="/finance/ar/invoices/7?x=1&amp;y=%22"`)
	visitor.csrf = csrfInput.FindStringSubmatch(page)[1]
	wrong := visitor.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email("ann")}, "password": {"wrong"}, "open": {"/finance/ar/invoices/7"}}, nil)
	require.Contains(t, wrong.Body.String(), `name="open" value="/finance/ar/invoices/7"`, "also after a mistake")
	require.Equal(t, "/finance/ar/invoices/7?x=1", enter("/finance/ar/invoices/7?x=1"))
	for _, elsewhere := range []string{"", "//evil.test", `/\evil.test`, "https://evil.test/", "/\t/evil.test", "javascript:alert(1)", "/auth/logout", " /x", "/x/../auth/login#invitation=T", "/./auth/logout", "/?x=1", "/mrp/analytics/export.csv?a=1", "/finance/ar/invoices/7/pdf"} {
		require.Equal(t, "/", enter(elsewhere), elsewhere)
	}
	require.NotContains(t, visitor.do(http.MethodGet, "/auth/login?open="+url.QueryEscape("//evil.test"), nil, html).Body.String(), "evil.test")

	require.Equal(t, "/auth/login", visitor.do(http.MethodGet, "/auth/mfa/setup?code=SECRET", nil, html).Header().Get("Location"), "what a provider sends back stays out of the address")

	c := f.signIn("ann")
	c.csrf = csrfInput.FindStringSubmatch(show(t, c, "/auth/mfa/setup"))[1]
	secret := between(t, show(t, c, "/auth/mfa/setup"), `second-step__secret">`, "<")
	code := func(ahead time.Duration) string {
		code, err := totp.GenerateCode(secret, time.Now().Add(ahead))
		require.NoError(t, err)
		return code
	}
	c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"enable"}, "password": {suitePassword}, "code": {code(0)}}, nil)
	require.EqualValues(t, 1, f.id(`SELECT mfa_enabled::int FROM users WHERE id=$1`, user))
	visitor = &sweepClient{handler: f.router, peer: &f.peer}
	visitor.open(t)
	require.Equal(t, "/auth/mfa/verify", visitor.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email("ann")}, "password": {suitePassword}, "open": {"/profile?x=1"}}, nil).Header().Get("Location"))
	visitor.csrf = csrfInput.FindStringSubmatch(show(t, visitor, "/auth/mfa/verify"))[1]
	// Too late, and again.
	f.agePending(visitor)
	require.Equal(t, "/auth/login?open="+url.QueryEscape("/profile?x=1"), visitor.do(http.MethodPost, "/auth/mfa/verify", url.Values{"code": {code(30 * time.Second)}}, nil).Header().Get("Location"))
	visitor = &sweepClient{handler: f.router, peer: &f.peer}
	visitor.open(t)
	visitor.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email("ann")}, "password": {suitePassword}, "open": {"/profile?x=1"}}, nil)
	visitor.csrf = csrfInput.FindStringSubmatch(show(t, visitor, "/auth/mfa/verify"))[1]
	require.Equal(t, "/profile?x=1", visitor.do(http.MethodPost, "/auth/mfa/verify", url.Values{"code": {code(30 * time.Second)}}, nil).Header().Get("Location"))
}

// TestSomethingElseComesFirst: a password of their own, or a look at the recovery codes, and then the page they wanted.
func TestSomethingElseComesFirst(t *testing.T) {
	f := newHTTPSuite(t)
	company, _, _ := f.company("A")
	html := http.Header{"Accept": {"text/html"}}
	arrive := func(who string) (*sweepClient, string) {
		c := &sweepClient{handler: f.router, peer: &f.peer}
		c.open(t)
		return c, c.do(http.MethodPost, "/auth/login", url.Values{"email": {f.email(who)}, "password": {suitePassword}, "open": {"/profile?x=1"}}, nil).Header().Get("Location")
	}

	bob := f.user("bob", company)
	f.exec(`UPDATE users SET password_change_required=TRUE WHERE id=$1`, bob)
	c, next := arrive("bob")
	require.Equal(t, "/profile?x=1", next)
	require.Equal(t, "/settings", c.do(http.MethodGet, next, nil, html).Header().Get("Location"))
	require.Equal(t, "/settings", c.do(http.MethodGet, "/", nil, html).Header().Get("Location"), "it stays the one before")
	c.csrf = csrfInput.FindStringSubmatch(show(t, c, "/settings"))[1]
	change := func(old, to string) string {
		return c.do(http.MethodPost, "/settings/security/password", url.Values{"current_password": {old}, "new_password": {to}, "confirm_password": {to}}, nil).Header().Get("Location")
	}
	require.Equal(t, "/settings", change("wrong", "another-one-1"))
	require.Equal(t, "/profile?x=1", change(suitePassword, "another-one-1"))
	pages := show(t, c, "/settings") + show(t, c, "/settings") + show(t, c, "/settings") + show(t, c, "/settings") // a message each
	require.Contains(t, pages, "The password is changed")
	c.csrf = csrfInput.FindStringSubmatch(pages)[1]
	require.Equal(t, "/settings", change("another-one-1", "another-one-2"), "once")

	f.user("eve", company)
	_, codes := f.enable(f.signIn("eve"))
	c, next = arrive("eve")
	require.Equal(t, "/auth/mfa/verify", next)
	c.csrf = csrfInput.FindStringSubmatch(show(t, c, next))[1]
	require.Equal(t, "/auth/mfa/setup", c.do(http.MethodPost, "/auth/mfa/verify", url.Values{"code": {codes[0]}}, nil).Header().Get("Location"))
	page := show(t, c, "/auth/mfa/setup")
	require.Contains(t, page, `href="/profile?x=1">Lanjut`)
	c.csrf = csrfInput.FindStringSubmatch(page)[1]
	w := c.do(http.MethodPost, "/auth/mfa/setup", url.Values{"action": {"codes"}, "password": {suitePassword}, "code": {codes[1]}}, nil)
	require.Contains(t, w.Body.String(), `href="/profile?x=1">Sudah`)
}

// TestALinkToAListNamesItsCompany: whoever works in two is asked whether to go there, and nobody else learns of it.
func TestALinkToAListNamesItsCompany(t *testing.T) {
	f := newHTTPSuite(t)
	first, _, _ := f.company("A")
	second, _, _ := f.company("B")
	third, _, _ := f.company("C")
	f.user("ann", first, "finance.ar.view")
	user, c := f.everything("two", first)
	f.exec(`INSERT INTO rbac_user_role_assignments(user_id,role_id,company_id) SELECT user_id,role_id,$2 FROM rbac_user_role_assignments WHERE user_id=$1`, user, second)
	c = f.signIn("two")
	c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(first)}}, nil)
	ask := func(c *sweepClient, company int64) string {
		return c.do(http.MethodGet, shared.InCompany("/finance/ar/online-payments", company), nil, http.Header{"Accept": {"text/html"}}).Body.String()
	}
	require.NotContains(t, ask(c, first), "This page belongs to the company")
	page := ask(c, second)
	require.Contains(t, page, "This page belongs to the company")
	require.Contains(t, page, fmt.Sprintf(`name="open" value="/finance/ar/online-payments?company=%d"`, second))
	require.NotContains(t, ask(c, third), "This page belongs to the company")
	require.NotContains(t, ask(f.signIn("ann"), second), "This page belongs to the company")
	next := c.do(http.MethodPost, "/company/select", url.Values{"company_id": {fmt.Sprint(second)}, "open": {fmt.Sprintf("/finance/ar/online-payments?company=%d", second)}}, nil).Header().Get("Location")
	require.Equal(t, http.StatusOK, c.do(http.MethodGet, next, nil, http.Header{"Accept": {"text/html"}}).Code)
	require.NotContains(t, ask(c, second), "This page belongs to the company")
}

func show(t *testing.T, c *sweepClient, path string) string {
	t.Helper()
	w := c.do(http.MethodGet, path, nil, http.Header{"Accept": {"text/html"}})
	require.Equal(t, http.StatusOK, w.Code, path)
	return w.Body.String()
}

// ageProvider lets a session that began at a provider be a day old.
func (f *httpSuite) ageProvider(c *sweepClient) { f.ageProviderBy(c, 24*time.Hour) }

func (f *httpSuite) ageProviderBy(c *sweepClient, age time.Duration) {
	f.t.Helper()
	client := redis.NewClient(&redis.Options{Addr: f.redis})
	defer func() { _ = client.Close() }()
	key := "session:" + c.cookie.Value
	session, err := client.Get(f.t.Context(), key).Result()
	require.NoError(f.t, err)
	since := regexp.MustCompile(`(\\"Since\\":)\d+`)
	require.Regexp(f.t, since, session)
	require.NoError(f.t, client.Set(f.t.Context(), key, since.ReplaceAllString(session, fmt.Sprintf(`${1}%d`, time.Now().Add(-age).Unix())), time.Hour).Err())
}

// agePending lets the password of a visitor be entered an hour ago.
func (f *httpSuite) agePending(c *sweepClient) {
	f.t.Helper()
	client := redis.NewClient(&redis.Options{Addr: f.redis})
	defer func() { _ = client.Close() }()
	key := "session:" + c.cookie.Value
	session, err := client.Get(f.t.Context(), key).Result()
	require.NoError(f.t, err)
	since := regexp.MustCompile(`"mfa_pending_since":"\d+"`)
	require.Regexp(f.t, since, session)
	require.NoError(f.t, client.Set(f.t.Context(), key, since.ReplaceAllString(session, fmt.Sprintf(`"mfa_pending_since":"%d"`, time.Now().Add(-time.Hour).Unix())), time.Hour).Err())
}
