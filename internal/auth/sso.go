package auth

import (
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

	linkPath = "/auth/sso/link"

	// What a session keeps: the way to a provider, somebody whom a provider knows and we do not, and how it began.
	ssoAttempt    = "sso_attempt"
	ssoNewcomer   = "sso_newcomer"
	ssoSession    = "sso"
	mfaPendingSSO = "mfa_pending_sso"
)

var (
	errSSOOff       = errors.New("auth: single sign-on of the company is off")
	errSSOExpired   = errors.New("auth: the way to the identity provider took too long or began elsewhere")
	errSSOFailed    = errors.New("auth: the identity provider did not let the visitor in")
	errSSOElsewhere = errors.New("auth: the account reaches beyond the company of the identity provider")
	errSSOTaken     = errors.New("auth: identity or account is linked already")
)

func init() {
	for err, message := range map[error]string{
		errSSOOff:       "Single sign-on perusahaan ini tidak aktif; masuk dengan password / Single sign-on of this company is off; use your password",
		errSSOExpired:   "Waktunya habis, atau dimulai di peramban lain. Mulai lagi dari tautan perusahaan Anda / It took too long, or began in another browser. Start again from the link of your company",
		errSSOFailed:    "Penyedia identitas tidak mengonfirmasi Anda. Coba lagi, atau masuk dengan password / The identity provider did not confirm who you are. Try again, or use your password",
		errSSOElsewhere: "Akun Anda tidak hanya bekerja di perusahaan ini, jadi masuknya dengan password / Your account does not work in this company alone, so you sign in with your password",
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
	callback string
}

// NewSingleSignOn constructs it. baseURL is the address of the application on the internet.
func NewSingleSignOn(pool *pgxpool.Pool, provider IdentityProvider, globalRoles []string, baseURL string) *SingleSignOn {
	s := &SingleSignOn{pool: pool, provider: provider, global: []string{}, callback: strings.TrimRight(baseURL, "/") + "/auth/sso/callback"}
	for _, role := range globalRoles {
		s.global = append(s.global, strings.ToLower(strings.TrimSpace(role)))
	}
	return s
}

// SetSingleSignOn switches it on.
func (h *Handler) SetSingleSignOn(s *SingleSignOn) { h.sso = s }

func (h *Handler) mountSSO(r chi.Router) {
	r.Get("/sso/login", h.startSSO)
	r.Get("/sso/callback", h.finishSSO)
	r.Get("/sso/link", h.showLink)
	r.Post("/sso/link", h.link)
	r.Post("/sso/link/{identityID}/remove", h.unlink)
}

// attempt is the way of one browser to a provider and back.
type attempt struct {
	Connection, Since      int64
	State, Nonce, Verifier string
}

// newcomer is somebody whom a provider knows and we do not.
type newcomer struct {
	Connection, Since int64
	Identity          oidc.Identity
}

// begun is how a session began at a provider.
type begun struct {
	Identity, Connection, Company, Since int64
}

func keep(sess *shared.Session, key string, value any) {
	body, _ := json.Marshal(value) // numbers and texts
	sess.Set(key, string(body))
}

// kept reads what keep has stored, if it is there and not older than handshakeTime.
func kept(sess *shared.Session, key string, value any, since *int64) bool {
	return sess != nil && json.Unmarshal([]byte(sess.Get(key)), value) == nil && time.Since(time.Unix(*since, 0)) < handshakeTime
}

// connection returns one through which people may sign in, and the name of its company.
func (s *SingleSignOn) connection(ctx context.Context, id int64) (conn connectors.Connection, company string, err error) {
	err = s.pool.QueryRow(ctx, `SELECT n.id,n.company_id,n.name,n.secret_ref,c.name FROM connector_connections n JOIN companies c ON c.id=n.company_id WHERE n.id=$1 AND n.provider='oidc' AND n.status<>'disabled'`, id).Scan(&conn.ID, &conn.CompanyID, &conn.Name, &conn.SecretRef, &company)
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

func (s *SingleSignOn) allowed(ctx context.Context, tx pgx.Tx, userID, companyID int64) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u WHERE `+worksOnlyIn+`)`, userID, companyID, s.global).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errSSOElsewhere
	}
	return nil
}

// Holds says whether a session is still good that the user began at a provider: not too old, its connection on, the
// link there, and the user at work in that company only. If not, again is where to start over. A session that began with
// a password is always good.
func (s *SingleSignOn) Holds(ctx context.Context, userID int64, sess *shared.Session) (holds bool, again string, err error) {
	text := sess.Get(ssoSession)
	if text == "" {
		return true, "", nil
	}
	var b begun
	if err := json.Unmarshal([]byte(text), &b); err != nil || s == nil {
		return false, "/auth/login", nil
	}
	again = "/auth/sso/login?connection_id=" + strconv.FormatInt(b.Connection, 10)
	if time.Since(time.Unix(b.Since, 0)) > singleSignOnTime {
		return false, again, nil
	}
	err = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users u JOIN user_identities i ON i.user_id=u.id AND i.company_id=$2 JOIN connector_connections n ON n.company_id=i.company_id WHERE `+worksOnlyIn+` AND i.id=$4 AND n.id=$5 AND n.provider='oidc' AND n.status<>'disabled')`,
		userID, b.Company, s.global, b.Identity, b.Connection).Scan(&holds)
	return holds, again, err
}

func (h *Handler) ssoRefused(w http.ResponseWriter, r *http.Request, path string, err error) {
	h.logger.Warn("single sign-on", slog.Any("error", err))
	if shared.UserSafeMessage(err) == shared.UserSafeMessage(errors.New("unknown")) {
		err = errSSOFailed
	}
	h.back(w, r, path, "error", shared.UserSafeMessage(err))
}

// startSSO sends the visitor to the provider of the company whose link they followed.
func (h *Handler) startSSO(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.URL.Query().Get("connection_id"), 10, 64)
	sess := shared.SessionFromContext(r.Context())
	if h.sso == nil || id <= 0 || sess == nil {
		h.ssoUnavailable(w, r)
		return
	}
	conn, _, err := h.sso.connection(r.Context(), id)
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	a := attempt{Connection: id, Since: time.Now().Unix(), State: rand.Text(), Nonce: rand.Text(), Verifier: rand.Text() + rand.Text()}
	address, err := h.sso.provider.SignInURL(r.Context(), &conn, oidc.Attempt{Redirect: h.sso.callback, State: a.State, Nonce: a.Nonce, Verifier: a.Verifier})
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	keep(sess, ssoAttempt, a)
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, address, http.StatusSeeOther)
}

// finishSSO receives whoever comes back from the provider.
func (h *Handler) finishSSO(w http.ResponseWriter, r *http.Request) {
	if h.sso == nil {
		h.ssoUnavailable(w, r)
		return
	}
	next, err := h.enterSSO(r)
	if err != nil {
		h.ssoRefused(w, r, "/auth/login", err)
		return
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (h *Handler) enterSSO(r *http.Request) (next string, err error) {
	ctx := r.Context()
	sess := shared.SessionFromContext(ctx)
	var a attempt
	if !kept(sess, ssoAttempt, &a, &a.Since) || subtle.ConstantTimeCompare([]byte(a.State), []byte(r.URL.Query().Get("state"))) != 1 {
		return "", errSSOExpired
	}
	sess.Delete(ssoAttempt)
	code := r.URL.Query().Get("code")
	if code == "" {
		return "", fmt.Errorf("%w: %s", errSSOFailed, shared.CleanText(r.URL.Query().Get("error"), 100))
	}
	conn, _, err := h.sso.connection(ctx, a.Connection)
	if err != nil {
		return "", err
	}
	identity, err := h.sso.provider.SignIn(ctx, &conn, oidc.Attempt{Redirect: h.sso.callback, State: a.State, Nonce: a.Nonce, Verifier: a.Verifier}, code)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errSSOFailed, err)
	}
	identity.Email = shared.CleanText(identity.Email, 200)
	next = "/"
	err = h.service.repo.InTx(ctx, func(tx pgx.Tx) error {
		var link, userID int64
		err := tx.QueryRow(ctx, `UPDATE user_identities SET used_at=NOW(),email=$4 WHERE company_id=$1 AND issuer=$2 AND subject=$3 RETURNING id,user_id`, conn.CompanyID, identity.Issuer, identity.Subject, identity.Email).Scan(&link, &userID)
		if errors.Is(err, pgx.ErrNoRows) {
			next = linkPath
			keep(sess, ssoNewcomer, newcomer{conn.ID, time.Now().Unix(), identity})
			return nil
		}
		if err != nil {
			return err
		}
		if err := h.sso.allowed(ctx, tx, userID, conn.CompanyID); err != nil {
			return err
		}
		user, err := h.service.repo.FindByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		start := begun{link, conn.ID, conn.CompanyID, time.Now().Unix()}
		if user.MFAEnabled {
			askSecondStep(sess, user)
			keep(sess, mfaPendingSSO, start)
			next = "/auth/mfa/verify"
			return nil
		}
		if err := h.enter(r, tx, sess, user, "sso"); err != nil {
			return err
		}
		keep(sess, ssoSession, start)
		return nil
	})
	return next, err
}

type linkPageData struct {
	Company, Connection, Email, Account, Error string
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
	conn, company, err := h.sso.connection(r.Context(), n.Connection)
	if err != nil {
		h.ssoRefused(w, r, "/", err)
		return
	}
	data := linkPageData{Company: company, Connection: conn.Name, Email: n.Identity.Email, Account: user.Email}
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
	ctx := r.Context()
	err := h.service.repo.InTx(ctx, func(tx pgx.Tx) error {
		if err := h.service.checker.Own(ctx, tx, user.ID, r.PostFormValue("password")); err != nil {
			return err
		}
		conn, _, err := h.sso.connection(ctx, n.Connection)
		if err != nil {
			return err
		}
		if err := h.sso.allowed(ctx, tx, user.ID, conn.CompanyID); err != nil {
			return err
		}
		done, err := tx.Exec(ctx, `INSERT INTO user_identities(company_id,user_id,issuer,subject,email) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, conn.CompanyID, user.ID, n.Identity.Issuer, n.Identity.Subject, n.Identity.Email)
		if err != nil {
			return err
		}
		if done.RowsAffected() == 0 {
			return errSSOTaken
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
	shared.SessionFromContext(ctx).Delete(ssoNewcomer)
	h.back(w, r, "/", "success", "Akun terhubung; lain kali masuk lewat tautan perusahaan Anda / The account is linked; next time, sign in with the link of your company")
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
	_, user := h.signedIn(w, r)
	if user == nil {
		return
	}
	id, _ := strconv.ParseInt(chi.URLParam(r, "identityID"), 10, 64)
	err := h.service.repo.InTx(r.Context(), func(tx pgx.Tx) error {
		done, err := tx.Exec(r.Context(), `DELETE FROM user_identities WHERE id=$1 AND user_id=$2`, id, user.ID)
		if err != nil || done.RowsAffected() == 0 {
			return err
		}
		return h.service.repo.Audit(r.Context(), tx, user.ID, "single_sign_on.unlinked")
	})
	if err != nil {
		h.logger.Error("unlink single sign-on", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.back(w, r, "/auth/mfa/setup", "success", "Hubungan dihapus; masuk dengan password / The link was removed; sign in with your password")
}
