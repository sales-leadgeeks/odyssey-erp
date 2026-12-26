package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"image/png"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/view"
)

const (
	// secondStepTime is how long the second step may follow the password.
	secondStepTime = 5 * time.Minute
	mfaPendingOpen = "mfa_pending_open"
	// setupTime is how long a new secret waits to be confirmed: time enough to
	// install an authenticator.
	setupTime = 30 * time.Minute
)

var errNewPicture = errors.New("auth: the secret on the page has been replaced")

func init() {
	shared.RegisterUserSafeMessage(errNewPicture, "Gambar tadi sudah kedaluwarsa. Hapus entri lama di aplikasi, lalu pindai gambar yang baru / The picture had expired. Remove the old entry from the application and scan the new picture")
}

// Handler wires HTTP endpoints for authentication flows.
type Handler struct {
	logger         *slog.Logger
	service        *Service
	templates      *view.Engine
	sessionManager *shared.SessionManager
	csrfManager    *shared.CSRFManager
	sso            *SingleSignOn
	forgotten      *PasswordLinks
	excepted       func(ctx context.Context, userID int64)               // somebody has used the password that only they still may
	linked         func(ctx context.Context, userID int64, email string) // an identity may sign in to an account from now on
}

// NewHandler constructs a Handler instance.
func NewHandler(logger *slog.Logger, service *Service, templates *view.Engine, sessions *shared.SessionManager, csrf *shared.CSRFManager) *Handler {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Handler{logger: logger, service: service, templates: templates, sessionManager: sessions, csrfManager: csrf}
}

// MountRoutes registers auth routes on provided router. The checker limits the
// attempts.
func (h *Handler) MountRoutes(r chi.Router) {
	r.Get("/login", h.showLogin)
	r.Post("/login", h.handleLogin)
	h.mountSSO(r)
	r.Get("/mfa/verify", h.showMFAVerify)
	r.Post("/mfa/verify", h.handleMFAVerify)
	r.Get("/mfa/setup", h.showMFASetup)
	r.Post("/mfa/setup", h.handleMFASetup)
	r.Post("/logout", h.handleLogout)
	r.Get("/forgotten", h.showForgotten)
	r.Post("/forgotten", h.askForLink)
	r.Get("/new-password", h.showNewPassword)
	r.Post("/new-password", h.choosePassword)
}

type loginPageData struct {
	Email string
	Error string
	Open  string // the page to go on to
}

// wanted returns the page that somebody opened before they were asked to sign in, if it is one of ours.
func wanted(page string) string {
	if !shared.ReturnPage(page) {
		return ""
	}
	return page
}

func (h *Handler) render(w http.ResponseWriter, r *http.Request, status int, page, title string, data any) {
	sess := shared.SessionFromContext(r.Context())
	token, _ := h.csrfManager.EnsureToken(r.Context(), sess)
	var flash *shared.FlashMessage
	if sess != nil {
		flash = sess.PopFlash()
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := h.templates.RenderStatus(w, page, view.TemplateData{Title: title, CSRFToken: token, Flash: flash, CurrentPath: r.URL.Path, Data: data}, status); err != nil {
		h.logger.Error("render "+page, slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	}
}

func (h *Handler) showLogin(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusOK, "pages/login.html", "Masuk", loginPageData{Open: wanted(r.URL.Query().Get("open"))})
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		shared.WriteHTTPError(w, http.StatusBadRequest, "")
		return
	}
	email, password, open := r.PostFormValue("email"), r.PostFormValue("password"), wanted(r.PostFormValue("open"))
	refuse := func(status int, message string) {
		h.render(w, r, status, "pages/login.html", "Masuk", loginPageData{Email: email, Error: message, Open: open})
	}
	user, err := h.service.Authenticate(r.Context(), email, password, shared.ClientNetwork(r.RemoteAddr))
	switch {
	case errors.Is(err, shared.ErrInvalidCredentials):
		refuse(http.StatusBadRequest, "Email atau password tidak valid")
		return
	case errors.Is(err, signin.ErrTooManyAttempts), errors.Is(err, signin.ErrNetworkBusy):
		refuse(http.StatusTooManyRequests, shared.UserSafeMessage(err))
		return
	case err != nil:
		h.logger.Error("sign in", slog.Any("error", err))
		refuse(http.StatusInternalServerError, "Masuk gagal; coba lagi sebentar / Signing in failed; try again shortly")
		return
	}
	sess := shared.SessionFromContext(r.Context())
	if sess == nil {
		h.logger.Error("session missing during login")
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	if user.MFAEnabled {
		askSecondStep(sess, user)
		sess.Set(mfaPendingOpen, open)
		http.Redirect(w, r, "/auth/mfa/verify", http.StatusSeeOther)
		return
	}
	if err := h.service.repo.InTx(r.Context(), func(tx pgx.Tx) error { return h.enter(r, tx, sess, user, "password", nil) }); err != nil {
		h.logger.Error("record sign-in", slog.Any("error", err))
		h.sessionManager.Destroy(sess)
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	h.land(w, r, sess, open)
}

// land opens the page on which somebody goes on after signing in.
func (h *Handler) land(w http.ResponseWriter, r *http.Request, sess *shared.Session, open string) {
	var n newcomer
	if kept(sess, ssoNewcomer, &n, &n.Since) {
		shared.KeepPage(sess, open)
		http.Redirect(w, r, linkPath, http.StatusSeeOther)
		return
	}
	if open = wanted(open); open == "" {
		open = "/"
	}
	h.back(w, r, open, "success", "Selamat datang kembali")
}

// askSecondStep notes whose password was right, or whom a provider let in.
func askSecondStep(sess *shared.Session, user *User) {
	sess.Set("mfa_pending_user_id", strconv.FormatInt(user.ID, 10))
	sess.Set("mfa_pending_epoch", strconv.FormatInt(int64(user.SessionEpoch), 10))
	sess.Set("mfa_pending_since", strconv.FormatInt(time.Now().Unix(), 10))
	sess.Delete(mfaPendingSSO)
	sess.Delete(mfaPendingOpen)
}

// enter gives the user a session of their own, under a new id. start is how it began, if at a provider. Whoever gets an
// error has to end the session.
func (h *Handler) enter(r *http.Request, tx pgx.Tx, sess *shared.Session, user *User, method string, start *begun) error {
	waiting, page := sess.Get(ssoNewcomer), shared.KeptPage(sess)
	sess.SignIn(user.ID, user.SessionEpoch)
	shared.KeepPage(sess, page)
	if waiting != "" {
		sess.Set(ssoNewcomer, waiting)
	}
	lifetime := h.sessionManager.TTL()
	if start != nil { // before anything can fail
		keep(sess, ssoSession, *start)
		lifetime = min(lifetime, singleSignOnTime)
	}
	if _, err := h.csrfManager.EnsureToken(r.Context(), sess); err != nil {
		return err
	}
	if err := h.service.repo.RecordSignIn(r.Context(), tx, SignIn{SessionID: sess.ID, UserID: user.ID, Method: method, ExpiresAt: time.Now().Add(lifetime), IP: r.RemoteAddr, Agent: shared.CleanText(r.UserAgent(), 500)}); err != nil {
		return err
	}
	switch {
	case start != nil && start.Session != "":
		_, err := tx.Exec(r.Context(), `UPDATE sessions SET provider_session=$2 WHERE id=$1`, shared.Digest(sess.ID), start.Session)
		return err
	case start == nil && h.sso != nil:
		_, exception, err := h.sso.demands(r.Context(), tx, user.ID)
		if err != nil || !exception {
			return err
		}
		if err := h.service.repo.Audit(r.Context(), tx, user.ID, "sign_in.exception"); err != nil {
			return err
		}
		if h.excepted != nil {
			h.excepted(context.WithoutCancel(r.Context()), user.ID)
		}
		return nil
	}
	return nil
}

// SetExceptionNotice is called when somebody signs in with a password in a company whose other people may not.
func (h *Handler) SetExceptionNotice(tell func(ctx context.Context, userID int64)) { h.excepted = tell }

// SetLinkNotice is called when an identity of a provider may sign in to an account from now on.
func (h *Handler) SetLinkNotice(tell func(ctx context.Context, userID int64, email string)) {
	h.linked = tell
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	sess := shared.SessionFromContext(r.Context())
	if sess != nil {
		if err := h.service.repo.DeleteSession(r.Context(), sess.ID); err != nil {
			h.logger.Warn("remove session", slog.Any("error", err))
		}
		h.sessionManager.Destroy(sess)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ShowLoginForTest exposes the GET handler for tests.
func (h *Handler) ShowLoginForTest(w http.ResponseWriter, r *http.Request) {
	h.showLogin(w, r)
}

// HandleLoginForTest exposes the POST handler for tests.
func (h *Handler) HandleLoginForTest(w http.ResponseWriter, r *http.Request) {
	h.handleLogin(w, r)
}

// ssoUnavailable answers the addresses of single sign-on where it is not served.
func (h *Handler) ssoUnavailable(w http.ResponseWriter, r *http.Request) {
	h.back(w, r, "/auth/login", "error", "Single sign-on belum tersedia; masuk dengan password / Single sign-on is not available yet; use your password")
}

func (h *Handler) back(w http.ResponseWriter, r *http.Request, path, kind, message string) {
	if sess := shared.SessionFromContext(r.Context()); sess != nil {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
	}
	http.Redirect(w, r, path, http.StatusSeeOther)
}

// pending returns whose password was right a moment ago, if somebody's was.
func pending(sess *shared.Session) (userID int64, epoch int32, ok bool) {
	if sess == nil {
		return 0, 0, false
	}
	userID, err := strconv.ParseInt(sess.Get("mfa_pending_user_id"), 10, 64)
	since, sinceErr := strconv.ParseInt(sess.Get("mfa_pending_since"), 10, 64)
	at, epochErr := strconv.ParseInt(sess.Get("mfa_pending_epoch"), 10, 32)
	if err != nil || sinceErr != nil || epochErr != nil || time.Since(time.Unix(since, 0)) > secondStepTime {
		return 0, 0, false
	}
	return userID, int32(at), true
}

func stillPending(sess *shared.Session) bool {
	_, _, ok := pending(sess)
	return ok
}

// againFor is where somebody begins again whose second step took too long, with the page that they wanted.
func againFor(sess *shared.Session) string {
	if sess == nil {
		return "/auth/login"
	}
	return shared.SignInFor(sess.Get(mfaPendingOpen))
}

func (h *Handler) showMFAVerify(w http.ResponseWriter, r *http.Request) {
	if sess := shared.SessionFromContext(r.Context()); !stillPending(sess) {
		http.Redirect(w, r, againFor(sess), http.StatusSeeOther)
		return
	}
	h.render(w, r, http.StatusOK, "pages/mfa_verify.html", "Verifikasi dua langkah", nil)
}

var errSignedOut = errors.New("auth: the account changed since the password was entered")

func (h *Handler) handleMFAVerify(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := shared.SessionFromContext(ctx)
	userID, epoch, ok := pending(sess)
	if !ok {
		h.back(w, r, againFor(sess), "error", "Masukkan password sekali lagi / Enter your password again")
		return
	}
	method, open := "", sess.Get(mfaPendingOpen)
	var start *begun
	if text := sess.Get(mfaPendingSSO); text != "" {
		start = new(begun)
		if err := json.Unmarshal([]byte(text), start); err != nil {
			h.back(w, r, "/auth/login", "error", shared.UserSafeMessage(errSSOExpired))
			return
		}
	}
	err := h.service.repo.InTx(ctx, func(tx pgx.Tx) error {
		var err error
		if method, err = h.service.checker.Code(ctx, tx, userID, r.PostFormValue("code"), true); err != nil {
			return err
		}
		user, err := h.service.repo.FindByID(ctx, tx, userID)
		if err != nil {
			return err
		}
		if !user.IsActive || !user.MFAEnabled || user.SessionEpoch != epoch {
			return errSignedOut
		}
		return h.enter(r, tx, sess, user, method, start)
	})
	switch {
	case errors.Is(err, errSignedOut):
		h.sessionManager.Destroy(sess)
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
	case errors.Is(err, signin.ErrWrongCode), errors.Is(err, signin.ErrCodeUsed), errors.Is(err, signin.ErrTooManyAttempts), errors.Is(err, signin.ErrUnavailable):
		h.back(w, r, "/auth/mfa/verify", "error", shared.UserSafeMessage(err))
	case err != nil:
		h.logger.Error("second step", slog.Any("error", err))
		h.sessionManager.Destroy(sess)
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	case method == signin.MethodRecovery:
		shared.KeepPage(sess, open)
		h.back(w, r, "/auth/mfa/setup", "success", "Anda masuk dengan kode pemulihan. Buat kode baru bila tinggal sedikit / You signed in with a recovery code. Create new ones when few are left")
	default:
		h.land(w, r, sess, open)
	}
}

type secondStepPage struct {
	Enabled bool
	Left    int          // recovery codes that have not been used
	Secret  string       // of a second step that is being switched on
	QR      template.URL // the same as a picture
	Codes   []string     // new recovery codes, shown once
	Links   []Link       // identities of providers that may sign in
	Next    string       // the page that they wanted when they signed in, or the first one
	Error   string
}

// signedIn returns the user of the session, or sends the visitor to sign in.
func (h *Handler) signedIn(w http.ResponseWriter, r *http.Request) (*shared.Session, *User) {
	sess := shared.SessionFromContext(r.Context())
	if sess == nil || sess.User() == "" {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return nil, nil
	}
	userID, _ := strconv.ParseInt(sess.User(), 10, 64)
	user, err := h.service.repo.FindByID(r.Context(), nil, userID)
	if err != nil {
		h.logger.Error("read account", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return nil, nil
	}
	return sess, user
}

func (h *Handler) showMFASetup(w http.ResponseWriter, r *http.Request) {
	if sess, user := h.signedIn(w, r); user != nil {
		h.setupPage(w, r, sess, user, http.StatusOK, secondStepPage{})
	}
}

func (h *Handler) setupPage(w http.ResponseWriter, r *http.Request, sess *shared.Session, user *User, status int, page secondStepPage) {
	page.Enabled = user.MFAEnabled
	if page.Next = shared.KeptPage(sess); page.Next == "" {
		page.Next = "/"
	}
	var err error
	if page.Links, err = h.links(r.Context(), user.ID); err != nil {
		h.logger.Error("list linked identities", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	if user.MFAEnabled {
		left, err := h.service.repo.RecoveryCodesLeft(r.Context(), user.ID)
		if err != nil {
			h.logger.Error("count recovery codes", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
		page.Left = left
	} else {
		key, _, err := h.newKey(sess, user)
		if err == nil {
			page.Secret = key.Secret()
			page.QR, err = picture(key)
		}
		if err != nil {
			h.logger.Error("create second step", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
	}
	h.render(w, r, status, "pages/mfa_setup.html", "Verifikasi dua langkah", page)
}

// newKey returns the secret this session is about to confirm, or a new one.
func (h *Handler) newKey(sess *shared.Session, user *User) (key *otp.Key, fresh bool, err error) {
	since, _ := strconv.ParseInt(sess.Get("mfa_setup_since"), 10, 64)
	if stored := sess.Get("mfa_setup_key"); stored != "" && time.Since(time.Unix(since, 0)) < setupTime {
		key, err = otp.NewKeyFromURL(stored)
		return key, false, err
	}
	key, err = totp.Generate(totp.GenerateOpts{Issuer: "Odyssey ERP", AccountName: user.Email})
	if err != nil {
		return nil, false, err
	}
	sess.Set("mfa_setup_key", key.URL())
	sess.Set("mfa_setup_since", strconv.FormatInt(time.Now().Unix(), 10))
	return key, true, nil
}

func picture(key *otp.Key) (template.URL, error) {
	image, err := key.Image(200, 200)
	if err != nil {
		return "", err
	}
	var data bytes.Buffer
	if err := png.Encode(&data, image); err != nil {
		return "", err
	}
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(data.Bytes())), nil //nolint:gosec // our own picture
}

// handleMFASetup switches the second step on or off, or replaces the recovery
// codes. All of it takes the password again, and the last two a code as well.
func (h *Handler) handleMFASetup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess, user := h.signedIn(w, r)
	if user == nil {
		return
	}
	password, code, action := r.PostFormValue("password"), r.PostFormValue("code"), r.PostFormValue("action")
	var page secondStepPage
	epoch := user.SessionEpoch
	change := map[string]func(tx pgx.Tx) error{
		"enable": func(tx pgx.Tx) error {
			key, fresh, err := h.newKey(sess, user)
			if err != nil {
				return err
			}
			if fresh {
				return errNewPicture
			}
			page.Codes, epoch, err = h.service.checker.Enable(ctx, tx, user.ID, key.Secret(), code)
			return err
		},
		"codes": func(tx pgx.Tx) error {
			if _, err := h.service.checker.Code(ctx, tx, user.ID, code, true); err != nil {
				return err
			}
			var err error
			page.Codes, err = h.service.checker.Recovery(ctx, tx, user.ID)
			return err
		},
		"disable": func(tx pgx.Tx) error {
			if _, err := h.service.checker.Code(ctx, tx, user.ID, code, true); err != nil {
				return err
			}
			if err := h.sso.needed(ctx, tx, user.ID); err != nil {
				return err
			}
			var err error
			epoch, err = signin.Disable(ctx, tx, user.ID)
			return err
		},
	}[action]
	if change == nil || user.MFAEnabled == (action == "enable") {
		http.Redirect(w, r, "/auth/mfa/setup", http.StatusSeeOther)
		return
	}
	err := h.service.repo.InTx(ctx, func(tx pgx.Tx) error {
		if err := h.service.checker.Own(ctx, tx, user.ID, password); err != nil {
			return err
		}
		if err := change(tx); err != nil {
			return err
		}
		return h.service.repo.Audit(ctx, tx, user.ID, "second_step."+action)
	})
	if err != nil {
		if shared.UserSafeMessage(err) == shared.UserSafeMessage(errors.New("unknown")) {
			h.logger.Error("change second step", slog.Any("error", err))
			shared.WriteHTTPError(w, http.StatusInternalServerError, "")
			return
		}
		page = secondStepPage{Error: shared.UserSafeMessage(err)}
		h.setupPage(w, r, sess, user, http.StatusBadRequest, page)
		return
	}
	if err := h.keep(ctx, sess, epoch); err != nil {
		h.logger.Warn("list renewed session", slog.Any("error", err))
	}
	sess.Delete("mfa_setup_key")
	if action == "disable" {
		h.back(w, r, "/auth/mfa/setup", "success", "Verifikasi dua langkah dimatikan / The second step is switched off")
		return
	}
	user.MFAEnabled = true
	h.setupPage(w, r, sess, user, http.StatusOK, page)
}

// keep lets this session go on, under a new id, when the others of the user end.
func (h *Handler) keep(ctx context.Context, sess *shared.Session, epoch int32) error {
	old := sess.ID
	sess.SetEpoch(epoch)
	sess.Renew()
	return h.service.repo.RenameSession(ctx, old, sess.ID)
}
