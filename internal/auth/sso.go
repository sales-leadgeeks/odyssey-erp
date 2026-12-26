package auth

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/connectors"
	"github.com/odyssey-erp/odyssey-erp/internal/connectors/providers/oidc"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// Single sign-on lets people in with the identity provider of their company. Whoever runs that provider can sign in as
// everybody who has linked their account with it, so it reaches people of that company only: nobody who also works in
// another one, or in all of them. That is asked again with every request.

const (
	// handshakeTime is how long somebody may take at the provider, and after that to link their account.
	handshakeTime = 10 * time.Minute
	// singleSignOnTime is how long a session lasts that began at a provider. It cannot tell us that somebody has left.
	singleSignOnTime = 12 * time.Hour

	// The addresses. Each connection has one of its own to come back to, so that what the provider of one company
	// answers is never taken to that of another.
	providerPath = "/auth/provider/"
	enterPath    = providerPath + "enter"
	linkPath     = providerPath + "link"

	// What a session keeps: the way to a provider, somebody whom a provider knows and we do not, somebody who has to
	// say that they want to enter, and how the session began.
	ssoAttempt    = "sso_attempt"
	ssoNewcomer   = "sso_newcomer"
	ssoEntering   = "sso_entering"
	ssoSession    = "sso"
	mfaPendingSSO = "mfa_pending_sso"

	// knownCookie names the account that somebody has entered through a provider in this browser before.
	knownCookie = "odyssey_provider"
	knownTime   = 180 * 24 * time.Hour
)

var (
	errSSOOff       = errors.New("auth: single sign-on of the company is off")
	errSSOExpired   = errors.New("auth: the way to the identity provider took too long or began elsewhere")
	errSSOFailed    = errors.New("auth: the identity provider did not let the visitor in")
	errSSOElsewhere = errors.New("auth: the account reaches beyond the company of the identity provider")
	errSSOTaken     = errors.New("auth: identity or account is linked already")
	errSSOOther     = errors.New("auth: somebody else is signed in")
	errSSOChanged   = errors.New("auth: the identity on the page is not the one that waits")
	errSSOAnother   = errors.New("auth: the company requires another provider")
	errSSOKept      = errors.New("auth: a password alone does not remove a link that is required")
)

func init() {
	for err, message := range map[error]string{
		errSSOOff:       "Single sign-on perusahaan ini tidak aktif; masuk dengan password / Single sign-on of this company is off; use your password",
		errSSOExpired:   "Waktunya habis, atau dimulai di peramban lain. Mulai lagi dari tautan perusahaan Anda / It took too long, or began in another browser. Start again from the link of your company",
		errSSOFailed:    "Penyedia identitas tidak mengonfirmasi Anda. Coba lagi, atau masuk dengan password / The identity provider did not confirm who you are. Try again, or use your password",
		errSSOElsewhere: "Akun Anda tidak hanya bekerja di perusahaan ini, jadi masuknya dengan password / Your account does not work in this company alone, so you sign in with your password",
		errSSOOther:     "Akun lain sedang masuk di peramban ini; keluar dahulu / Another account is signed in in this browser; sign out first",
		errSSOChanged:   "Identitasnya berubah sejak halaman ini dibuka; periksa lagi / The identity has changed since this page was opened; look again",
		errSSOAnother:   "Perusahaan Anda masuk lewat penyedia lain; pakai tautannya / Your company signs in with another provider; use the link of that one",
		errSSOKept:      "Perusahaan Anda masuk lewat penyedianya, jadi hubungan ini tidak dihapus dengan password saja. Masuk lewat penyedia dulu / Your company signs in with its provider, so a password alone does not remove this link. Sign in with the provider first",
		errSSOTaken:     "Identitas ini sudah terhubung dengan akun lain, atau akun Anda dengan identitas lain / This identity is linked with another account already, or your account with another identity",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// IdentityProvider is how a company knows its people.
type IdentityProvider interface {
	SignInURL(ctx context.Context, conn *connectors.Connection, attempt oidc.Attempt) (string, error)
	SignIn(ctx context.Context, conn *connectors.Connection, attempt oidc.Attempt, code string) (oidc.Identity, error)
}

// SingleSignOn holds what it takes. Without it the addresses lead back to the form.
type SingleSignOn struct {
	pool     *pgxpool.Pool
	provider IdentityProvider
	global   []string // roles that work in every company
	baseURL  string
	secure   bool
}

// NewSingleSignOn constructs it. baseURL is the address of the application on the internet.
func NewSingleSignOn(pool *pgxpool.Pool, provider IdentityProvider, globalRoles []string, baseURL string, secure bool) *SingleSignOn {
	s := &SingleSignOn{pool: pool, provider: provider, global: []string{}, baseURL: strings.TrimRight(baseURL, "/"), secure: secure}
	for _, role := range globalRoles {
		s.global = append(s.global, strings.ToLower(strings.TrimSpace(role)))
	}
	return s
}

// SignInAddress is the link of a connection for the people of its company, and ReturnAddress where its provider sends
// them back to.
func SignInAddress(baseURL string, connection int64) string {
	return strings.TrimRight(baseURL, "/") + providerPath + strconv.FormatInt(connection, 10)
}

// ReturnAddress is described with SignInAddress.
func ReturnAddress(baseURL string, connection int64) string {
	return SignInAddress(baseURL, connection) + "/return"
}

// SetSingleSignOn switches it on.
func (h *Handler) SetSingleSignOn(s *SingleSignOn) { h.sso = s }

func (h *Handler) mountSSO(r chi.Router) {
	r.Get("/sso/login", h.ssoUnavailable) // of an earlier release
	r.Get("/sso/callback", h.ssoUnavailable)
	r.Get("/provider/{connectionID}", h.startSSO)
	r.Get("/provider/{connectionID}/return", h.finishSSO)
	r.Get("/provider/enter", h.showEntering)
	r.Post("/provider/enter", h.enterConfirmed)
	r.Get("/provider/link", h.showLink)
	r.Post("/provider/link", h.link)
	r.Post("/provider/link/{identityID}/remove", h.unlink)
}

// attempt is the way of one browser to a provider and back.
type attempt struct {
	Connection, Company, Since int64
	State, Nonce, Verifier     string
}

// newcomer is somebody whom a provider knows and we do not.
type newcomer struct {
	Connection, Company, Since int64
	Identity                   oidc.Identity
}

// mark tells newcomers apart on the page that shows one.
func (n newcomer) mark() string {
	return shared.Digest(strings.Join([]string{strconv.FormatInt(n.Connection, 10), n.Identity.Issuer, n.Identity.Subject}, "\x00"))
}

// begun is how a session began at a provider. Identity is the link of the account.
type begun struct {
	Identity, Connection, Company, Since int64
	Session                              string // as the provider calls it, if it does
}

func (b begun) mark() string { return shared.Digest("identity:" + strconv.FormatInt(b.Identity, 10)) }

func keep(sess *shared.Session, key string, value any) {
	body, _ := json.Marshal(value) // numbers and texts
	sess.Set(key, string(body))
}

// kept reads what keep has stored, if it is there and not older than handshakeTime.
func kept(sess *shared.Session, key string, value any, since *int64) bool {
	return sess != nil && json.Unmarshal([]byte(sess.Get(key)), value) == nil && time.Since(time.Unix(*since, 0)) < handshakeTime
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// companyOf returns whose a connection is. Whoever follows the link of a company to sign in works nowhere yet; from then
// on their session names it.
func (s *SingleSignOn) companyOf(ctx context.Context, connection int64) (company int64, err error) {
	err = s.pool.QueryRow(ctx, `SELECT company_id FROM connector_connections WHERE id=$1 AND provider='oidc'`, connection).Scan(&company)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errSSOOff
	}
	return company, err
}

// connection returns one of a company through which people may sign in, and the name of the company.
func (s *SingleSignOn) connection(ctx context.Context, db querier, companyID, id int64) (conn connectors.Connection, company string, err error) {
	err = db.QueryRow(ctx, `SELECT n.id,n.company_id,n.name,n.secret_ref,c.name FROM connector_connections n JOIN companies c ON c.id=n.company_id WHERE n.id=$1 AND n.company_id=$2 AND n.provider='oidc' AND n.status<>'disabled'`, id, companyID).Scan(&conn.ID, &conn.CompanyID, &conn.Name, &conn.SecretRef, &company)
	if errors.Is(err, pgx.ErrNoRows) {
		return conn, "", errSSOOff
	}
	conn.Provider = "oidc"
	return conn, company, err
}

// worksOnlyIn says whether user $1 is active, works in company $2 or uses its portal, and reaches no other company, now
// or later, nor holds a role of $3, whose holders work in all.
const worksOnlyIn = `u.id=$1 AND u.is_active
	AND (EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$2 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()))
		OR EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=u.id AND p.company_id=$2 AND p.active))
	AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id<>$2 AND (a.valid_to IS NULL OR a.valid_to>NOW()))
	AND NOT EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=u.id AND p.company_id<>$2 AND p.active)
	AND NOT EXISTS (SELECT 1 FROM user_roles o JOIN roles r ON r.id=o.role_id WHERE o.user_id=u.id AND LOWER(TRIM(r.name))=ANY($3::text[]))`

func (s *SingleSignOn) allowed(ctx context.Context, db querier, userID, companyID int64) error {
	var ok bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u WHERE `+worksOnlyIn+`)`, userID, companyID, s.global).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errSSOElsewhere
	}
	return nil
}

// PasswordIdle says whether the password of somebody opens nothing, as their company has them sign in with its provider.
func (s *SingleSignOn) PasswordIdle(ctx context.Context, userID int64) (bool, error) {
	if s == nil {
		return false, nil
	}
	connection, _, err := s.demands(ctx, s.pool, userID)
	return connection != 0, err
}

// Holds says whether a session is still good that the user began at a provider: not too old, its connection on, the
// link there, not signed out at the provider since, and the user at work in that company only. If not, again is where to
// start over. A session that began with a password is good unless the company of the user has them sign in with its
// provider. Then it opens only what it takes to link their account (TestAPasswordOnlyLinks). Without single sign-on, on a nil
// s, none that began at a provider is good.
func (s *SingleSignOn) Holds(ctx context.Context, userID int64, sess *shared.Session, path string) (holds bool, again string, err error) {
	text := sess.Get(ssoSession)
	if text == "" {
		if s == nil || path == "/auth/login" || path == "/auth/logout" || path == forgottenPath || path == newPath || strings.HasPrefix(path, providerPath) {
			return true, "", nil
		}
		connection, _, err := s.demands(ctx, s.pool, userID)
		return connection == 0, providerPath + strconv.FormatInt(connection, 10), err
	}
	var b begun
	if err := json.Unmarshal([]byte(text), &b); err != nil || s == nil {
		return false, "/auth/login", nil
	}
	again = providerPath + strconv.FormatInt(b.Connection, 10)
	if time.Since(time.Unix(b.Since, 0)) > singleSignOnTime {
		return false, again, nil
	}
	var linked bool
	var another int64
	err = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identities WHERE id=$4 AND user_id=$1),EXISTS (SELECT 1 FROM users u JOIN user_identities i ON i.user_id=u.id AND i.company_id=$2 JOIN connector_connections n ON n.company_id=i.company_id WHERE `+worksOnlyIn+` AND i.id=$4 AND n.id=$5 AND n.provider='oidc' AND n.status<>'disabled' AND (i.signed_out_at IS NULL OR i.signed_out_at<TO_TIMESTAMP($6))),
			COALESCE((SELECT s.connection_id FROM company_sign_in s WHERE s.company_id=$2 AND s.connection_id<>$5 AND `+signin.RuleHolds+`),0)`,
		userID, b.Company, s.global, b.Identity, b.Connection, b.Since).Scan(&linked, &holds, &another)
	if another != 0 { // the company requires another of its providers by now
		return false, providerPath + strconv.FormatInt(another, 10), err
	}
	if !linked { // it was removed, and the provider would only offer to link again
		again = "/auth/login"
	}
	return holds, again, err
}

// ForgetProvider lets a session go on as one that began with a password, which the user has just entered.
func ForgetProvider(sess *shared.Session) { sess.Delete(ssoSession) }

func (h *Handler) ssoRefused(w http.ResponseWriter, r *http.Request, path string, err error) {
	h.logger.Warn("single sign-on", slog.Any("error", err))
	if shared.UserSafeMessage(err) == shared.UserSafeMessage(errors.New("unknown")) {
		err = errSSOFailed
	}
	h.back(w, r, path, "error", shared.UserSafeMessage(err))
}

func connectionID(r *http.Request) int64 {
	id, _ := strconv.ParseInt(chi.URLParam(r, "connectionID"), 10, 64)
	return id
}

// startSSO sends the visitor to the provider of the company whose link they followed.
func (h *Handler) startSSO(w http.ResponseWriter, r *http.Request) {
	id := connectionID(r)
	sess := shared.SessionFromContext(r.Context())
	if h.sso == nil || id <= 0 || sess == nil {
		h.ssoUnavailable(w, r)
		return
	}
	company, err := h.sso.companyOf(r.Context(), id)
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	conn, _, err := h.sso.connection(r.Context(), h.sso.pool, company, id)
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	a := attempt{Connection: id, Company: company, Since: time.Now().Unix(), State: rand.Text(), Nonce: rand.Text(), Verifier: rand.Text() + rand.Text()}
	address, err := h.sso.provider.SignInURL(r.Context(), &conn, h.sso.atProvider(a, ""))
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	keep(sess, ssoAttempt, a)
	shared.ForgetPage(sess)
	shared.KeepPage(sess, r.URL.Query().Get("open"))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, address, http.StatusSeeOther)
}

func (s *SingleSignOn) atProvider(a attempt, issuer string) oidc.Attempt {
	return oidc.Attempt{Redirect: ReturnAddress(s.baseURL, a.Connection), State: a.State, Nonce: a.Nonce, Verifier: a.Verifier, Issuer: issuer}
}

// finishSSO receives whoever comes back from the provider.
func (h *Handler) finishSSO(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	if h.sso == nil || sess == nil {
		h.ssoUnavailable(w, r)
		return
	}
	start, userID, err := h.whoComes(r, sess)
	switch {
	case err != nil && sess.User() != "": // whoever is signed in stays so
		h.ssoRefused(w, r, "/", err)
	case err != nil:
		h.ssoRefused(w, r, "/auth/login", err)
	case start.Identity == 0:
		http.Redirect(w, r, linkPath, http.StatusSeeOther)
	case sess.User() == strconv.FormatInt(userID, 10) && sess.Get(ssoSession) == "":
		next := "/" // they are in already, and with their password
		if page := shared.KeptPage(sess); page != "" {
			next = page
		}
		http.Redirect(w, r, next, http.StatusSeeOther)
	case sess.User() == strconv.FormatInt(userID, 10) || h.sso.knows(r, start):
		h.complete(w, r, sess, start, userID)
	default:
		// Somebody else may have sent them here to work in an account that is not theirs. They see whose it is.
		keep(sess, ssoEntering, start)
		http.Redirect(w, r, enterPath, http.StatusSeeOther)
	}
}

// whoComes asks the provider, and returns whose account that is. Without one, a newcomer waits in the session.
func (h *Handler) whoComes(r *http.Request, sess *shared.Session) (start begun, userID int64, err error) {
	ctx, query := r.Context(), r.URL.Query()
	var a attempt
	// Before anything is sent to a provider: the way back has to be that of the connection on which they left.
	if !kept(sess, ssoAttempt, &a, &a.Since) || a.Connection != connectionID(r) || subtle.ConstantTimeCompare([]byte(a.State), []byte(query.Get("state"))) != 1 {
		return start, 0, errSSOExpired
	}
	sess.Delete(ssoAttempt)
	code := query.Get("code")
	if code == "" {
		return start, 0, fmt.Errorf("%w: %s", errSSOFailed, shared.CleanText(query.Get("error"), 100))
	}
	conn, _, err := h.sso.connection(ctx, h.sso.pool, a.Company, a.Connection)
	if err != nil {
		return start, 0, err
	}
	identity, err := h.sso.provider.SignIn(ctx, &conn, h.sso.atProvider(a, query.Get("iss")), code)
	if err != nil {
		return start, 0, fmt.Errorf("%w: %w", errSSOFailed, err)
	}
	identity.Email = shared.CleanText(identity.Email, 200)
	start = begun{Connection: conn.ID, Company: conn.CompanyID, Since: time.Now().Unix(), Session: shared.CleanText(identity.Session, 255)}
	err = h.sso.pool.QueryRow(ctx, `UPDATE user_identities SET email=$4,provider_session=NULLIF($5,'') WHERE company_id=$1 AND issuer=$2 AND subject=$3 RETURNING id,user_id`, conn.CompanyID, identity.Issuer, identity.Subject, identity.Email, start.Session).Scan(&start.Identity, &userID)
	if errors.Is(err, pgx.ErrNoRows) {
		keep(sess, ssoNewcomer, newcomer{conn.ID, conn.CompanyID, time.Now().Unix(), identity})
		return start, 0, nil
	}
	if err != nil {
		return start, 0, err
	}
	if sess.User() != "" && sess.User() != strconv.FormatInt(userID, 10) {
		return start, 0, errSSOOther
	}
	return start, userID, h.sso.allowed(ctx, h.sso.pool, userID, conn.CompanyID)
}

// knows says whether somebody has entered this account in this browser before.
func (s *SingleSignOn) knows(r *http.Request, start begun) bool {
	cookie, err := r.Cookie(knownCookie)
	return err == nil && subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(start.mark())) == 1
}

type enterPageData struct {
	Account, Company, Mark string
}

// entering returns the account that waits to be entered, or answers itself.
func (h *Handler) entering(w http.ResponseWriter, r *http.Request) (start begun, userID int64, page enterPageData, ok bool) {
	sess := shared.SessionFromContext(r.Context())
	if h.sso == nil || !kept(sess, ssoEntering, &start, &start.Since) || sess.User() != "" {
		h.back(w, r, "/", "error", shared.UserSafeMessage(errSSOExpired))
		return start, 0, page, false
	}
	err := h.sso.pool.QueryRow(r.Context(), `SELECT u.id,u.email,c.name FROM user_identities i JOIN users u ON u.id=i.user_id JOIN companies c ON c.id=i.company_id WHERE i.id=$1 AND i.company_id=$2`, start.Identity, start.Company).Scan(&userID, &page.Account, &page.Company)
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return start, 0, page, false
	}
	page.Mark = start.mark()
	return start, userID, page, true
}

func (h *Handler) showEntering(w http.ResponseWriter, r *http.Request) {
	if _, _, page, ok := h.entering(w, r); ok {
		h.render(w, r, http.StatusOK, "pages/sso_enter.html", "Masuk / Sign in", page)
	}
}

func (h *Handler) enterConfirmed(w http.ResponseWriter, r *http.Request) {
	start, userID, page, ok := h.entering(w, r)
	if !ok {
		return
	}
	if r.PostFormValue("identity") != page.Mark {
		h.render(w, r, http.StatusBadRequest, "pages/sso_enter.html", "Masuk / Sign in", page)
		return
	}
	h.complete(w, r, shared.SessionFromContext(r.Context()), start, userID)
}

// complete lets somebody in whom a provider has confirmed, or asks for their second step.
func (h *Handler) complete(w http.ResponseWriter, r *http.Request, sess *shared.Session, start begun, userID int64) {
	ctx, next, entered := r.Context(), "/", false
	page := shared.KeptPage(sess)
	// It counts from when the provider confirmed them, as they may have signed out there since.
	err := h.service.repo.InTx(ctx, func(tx pgx.Tx) error {
		if err := h.sso.allowed(ctx, tx, userID, start.Company); err != nil {
			return err
		}
		user, err := h.service.repo.FindByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE user_identities SET used_at=NOW(),connection_id=$2 WHERE id=$1`, start.Identity, start.Connection); err != nil {
			return err
		}
		sess.Delete(ssoEntering)
		if user.MFAEnabled {
			askSecondStep(sess, user)
			sess.Set(mfaPendingOpen, page)
			keep(sess, mfaPendingSSO, start)
			next = "/auth/mfa/verify"
			return nil
		}
		if entered = true; page != "" {
			next = page
		}
		return h.enter(r, tx, sess, user, "sso", &start)
	})
	if err != nil {
		if entered || !errors.Is(err, errSSOElsewhere) { // nobody stays signed in without a record of it
			h.logger.Error("record sign-in", slog.Any("error", err))
			h.sessionManager.Destroy(sess)
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	h.remember(w, start)
	shared.ForgetPage(sess)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *Handler) remember(w http.ResponseWriter, start begun) {
	http.SetCookie(w, &http.Cookie{Name: knownCookie, Value: start.mark(), Path: "/auth/provider", MaxAge: int(knownTime.Seconds()), HttpOnly: true, Secure: h.sso.secure, SameSite: http.SameSiteStrictMode})
}

type linkPageData struct {
	Company, Connection, Email, Account, Mark, Error string
}

// linkable returns the newcomer of this session and who is signed in, or answers itself.
func (h *Handler) linkable(w http.ResponseWriter, r *http.Request) (n newcomer, user *User, ok bool) {
	sess := shared.SessionFromContext(r.Context())
	if h.sso == nil || !kept(sess, ssoNewcomer, &n, &n.Since) {
		h.back(w, r, "/", "error", shared.UserSafeMessage(errSSOExpired))
		return n, nil, false
	}
	if sess.User() == "" {
		h.back(w, r, "/auth/login", "info", "Masuk sekali dengan password untuk menghubungkan akun Anda / Sign in once with your password to link your account")
		return n, nil, false
	}
	_, user = h.signedIn(w, r)
	return n, user, user != nil
}

func (h *Handler) showLink(w http.ResponseWriter, r *http.Request) {
	if n, user, ok := h.linkable(w, r); ok {
		h.linkPage(w, r, n, user, nil)
	}
}

func (h *Handler) linkPage(w http.ResponseWriter, r *http.Request, n newcomer, user *User, wrong error) {
	conn, company, err := h.sso.connection(r.Context(), h.sso.pool, n.Company, n.Connection)
	if err != nil {
		h.ssoRefused(w, r, "/", err)
		return
	}
	data := linkPageData{Company: company, Connection: conn.Name, Email: n.Identity.Email, Account: user.Email, Mark: n.mark()}
	status := http.StatusOK
	if wrong != nil {
		status, data.Error = http.StatusBadRequest, shared.UserSafeMessage(wrong)
	}
	h.render(w, r, status, "pages/sso_link.html", "Hubungkan akun / Link your account", data)
}

// link lets the person of the provider sign in as whoever is signed in and knows the password.
func (h *Handler) link(w http.ResponseWriter, r *http.Request) {
	n, user, ok := h.linkable(w, r)
	if !ok {
		return
	}
	if r.PostFormValue("identity") != n.mark() {
		h.linkPage(w, r, n, user, errSSOChanged)
		return
	}
	ctx := r.Context()
	start := begun{Connection: n.Connection}
	err := h.service.repo.InTx(ctx, func(tx pgx.Tx) error {
		if err := h.service.checker.Own(ctx, tx, user.ID, r.PostFormValue("password")); err != nil {
			return err
		}
		conn, _, err := h.sso.connection(ctx, tx, n.Company, n.Connection)
		if err != nil {
			return err
		}
		if err := h.sso.allowed(ctx, tx, user.ID, conn.CompanyID); err != nil {
			return err
		}
		if required, _, err := h.sso.demands(ctx, tx, user.ID); err != nil || required != 0 && required != conn.ID {
			return cmp.Or(err, errSSOAnother)
		}
		err = tx.QueryRow(ctx, `INSERT INTO user_identities(company_id,user_id,issuer,subject,email) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING RETURNING id`, conn.CompanyID, user.ID, n.Identity.Issuer, n.Identity.Subject, n.Identity.Email).Scan(&start.Identity)
		if errors.Is(err, pgx.ErrNoRows) {
			return errSSOTaken
		}
		if err != nil {
			return err
		}
		return h.service.repo.Audit(ctx, tx, user.ID, "single_sign_on.linked")
	})
	if err != nil {
		if !errors.Is(err, signin.ErrWrongPassword) {
			h.logger.Warn("link single sign-on", slog.Any("error", err))
		}
		h.linkPage(w, r, n, user, err)
		return
	}
	if h.linked != nil { // somebody else may know the password that an administrator gave them
		h.linked(ctx, user.ID, n.Identity.Email)
	}
	sess, next := shared.SessionFromContext(ctx), "/"
	sess.Delete(ssoNewcomer)
	if page := shared.KeptPage(sess); page != "" {
		next = page
		shared.ForgetPage(sess)
	}
	h.remember(w, start)
	h.back(w, r, next, "success", "Akun terhubung; lain kali masuk lewat tautan perusahaan Anda / The account is linked; next time, sign in with the link of your company")
}

// Link is an identity that may sign in to an account.
type Link struct {
	ID             int64
	Company, Email string
	Since          time.Time
	Used           *time.Time
}

func (h *Handler) links(ctx context.Context, userID int64) ([]Link, error) {
	if h.sso == nil {
		return nil, nil
	}
	rows, err := h.sso.pool.Query(ctx, `SELECT i.id,c.name,i.email,i.linked_at,i.used_at FROM user_identities i JOIN companies c ON c.id=i.company_id WHERE i.user_id=$1 ORDER BY i.id`, userID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Link])
}

// unlink takes away what somebody has linked with their own account. Sessions that began with it end.
func (h *Handler) unlink(w http.ResponseWriter, r *http.Request) {
	if h.sso == nil {
		h.ssoUnavailable(w, r)
		return
	}
	sess, user := h.signedIn(w, r)
	if user == nil {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "identityID"), 10, 64)
	err := h.service.repo.InTx(r.Context(), func(tx pgx.Tx) error {
		if sess.Get(ssoSession) == "" {
			if required, _, err := h.sso.demands(r.Context(), tx, user.ID); err != nil || required != 0 {
				return cmp.Or(err, errSSOKept)
			}
		}
		done, err := tx.Exec(r.Context(), `DELETE FROM user_identities WHERE id=$1 AND user_id=$2`, id, user.ID)
		if err != nil || done.RowsAffected() == 0 {
			return err
		}
		return h.service.repo.Audit(r.Context(), tx, user.ID, "single_sign_on.unlinked")
	})
	if errors.Is(err, errSSOKept) {
		h.back(w, r, "/", "error", shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		h.logger.Error("unlink single sign-on", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.back(w, r, "/auth/mfa/setup", "success", "Hubungan dihapus; masuk dengan password / The link was removed; sign in with your password")
}
