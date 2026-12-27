package auth

import (
	"context"
	"crypto/rand"
	"errors"
	"html"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

const (
	forgottenPath = "/auth/forgotten"
	newPath       = "/auth/new-password"
	// linkTime is how long the link in an email works, once.
	linkTime = 30 * time.Minute
	// linksPerAddress and linksPerNetwork are how many people can ask for in an hour.
	linksPerAddress = 3
	linksPerNetwork = 30
)

var errLinkOver = errors.New("auth: the link for a new password is not valid")

func init() {
	shared.RegisterUserSafeMessage(errLinkOver, "Tautan ini sudah dipakai atau kedaluwarsa. Minta yang baru. / This link was used already, or is too old. Ask for another one.")
}

// Mailer sends an email.
type Mailer interface {
	EnqueueEmail(ctx context.Context, email notifications.Email) error
}

// Notifier tells somebody something.
type Notifier interface {
	Dispatch(ctx context.Context, msg notifications.Message) error
}

// PasswordLinks lets people who have forgotten their password choose another one, with a link that they get by email.
type PasswordLinks struct {
	pool     *pgxpool.Pool
	attempts *shared.Attempts
	mailer   Mailer
	notifier Notifier
	baseURL  string
	logger   *slog.Logger
}

// NewPasswordLinks constructs it. baseURL is the address of the application on the internet; links never lead to what a
// request says it is.
func NewPasswordLinks(pool *pgxpool.Pool, attempts *shared.Attempts, mailer Mailer, notifier Notifier, baseURL string, logger *slog.Logger) *PasswordLinks {
	return &PasswordLinks{pool: pool, attempts: attempts, mailer: mailer, notifier: notifier, baseURL: strings.TrimRight(baseURL, "/"), logger: logger}
}

// SetPasswordLinks switches them on.
func (h *Handler) SetPasswordLinks(links *PasswordLinks) { h.forgotten = links }

type forgottenPage struct {
	Email, Error string
	Off, Sent    bool
}

func (h *Handler) forgottenOff() bool { return h.forgotten == nil || h.forgotten.baseURL == "" }

func (h *Handler) showForgotten(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusOK, "pages/password_forgotten.html", "Lupa password / Forgotten password", forgottenPage{Off: h.forgottenOff()})
}

// askForLink answers the same whether or not there is such an account, and at the same speed.
func (h *Handler) askForLink(w http.ResponseWriter, r *http.Request) {
	page := func(status int, data forgottenPage) {
		h.render(w, r, status, "pages/password_forgotten.html", "Lupa password / Forgotten password", data)
	}
	email := strings.ToLower(strings.TrimSpace(r.PostFormValue("email")))
	if h.forgottenOff() {
		page(http.StatusOK, forgottenPage{Off: true})
		return
	}
	if email == "" || len(email) > 254 || !strings.Contains(email, "@") {
		page(http.StatusBadRequest, forgottenPage{Email: email, Error: "Isi email Anda / Enter your email"})
		return
	}
	n, err := h.forgotten.attempts.Add(r.Context(), "password-links:network:"+shared.ClientNetwork(r.RemoteAddr), time.Hour)
	if err != nil {
		h.logger.Error("count links for passwords", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
		return
	}
	if n > linksPerNetwork {
		page(http.StatusTooManyRequests, forgottenPage{Email: email, Error: "Terlalu banyak permintaan dari jaringan Anda. Coba lagi dalam satu jam / Too many requests from your network. Try again in an hour"})
		return
	}
	ctx := context.WithoutCancel(r.Context())
	go func() {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := h.forgotten.send(ctx, email, h.sso); err != nil {
			h.logger.Error("send a link for a new password", slog.Any("error", err))
		}
	}()
	page(http.StatusOK, forgottenPage{Sent: true})
}

// send mails a link to the owner of an account that is open. Somebody whose company has them sign in with its provider gets
// that address instead, as a password would not let them in.
func (l *PasswordLinks) send(ctx context.Context, email string, sso *SingleSignOn) error {
	if n, err := l.attempts.Add(ctx, "password-links:account:"+shared.Digest(email), time.Hour); err != nil || n > linksPerAddress {
		return err
	}
	var userID int64
	var name string
	var epoch int32
	err := l.pool.QueryRow(ctx, `SELECT id,name,session_epoch FROM users WHERE email=$1 AND is_active`, email).Scan(&userID, &name, &epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	text := "Seseorang meminta password baru untuk akun Anda di Odyssey ERP. Tautan ini berlaku 30 menit, satu kali. Bila bukan Anda, abaikan email ini; password Anda tetap. / Somebody asked for a new password for your account at Odyssey ERP. This link works for 30 minutes, once. If it was not you, ignore this email; your password stays."
	token := rand.Text() + rand.Text()
	address, label := l.baseURL+newPath+"#token="+token, "Pilih password baru / Choose a new password"
	if sso != nil {
		connection, _, err := sso.demands(ctx, l.pool, userID)
		if err != nil {
			return err
		}
		// Whoever has not linked their account yet needs a password for that, once.
		var linked bool
		if err := l.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identities i JOIN connector_connections n ON n.company_id=i.company_id WHERE i.user_id=$1 AND n.id=$2)`, userID, connection).Scan(&linked); err != nil {
			return err
		}
		if linked {
			token = ""
			text = "Perusahaan Anda masuk lewat penyedia identitasnya, bukan dengan password. / Your company signs in with its identity provider, and not with a password."
			address, label = SignInAddress(l.baseURL, connection), "Masuk / Sign in"
		}
	}
	if token != "" {
		err := pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM password_links WHERE expires_at<NOW()`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO password_links(token_digest,user_id,session_epoch,expires_at) VALUES($1,$2,$4,NOW()+$3::interval)`, shared.Digest(token), userID, linkTime, epoch)
			return err
		})
		if err != nil {
			return err
		}
	}
	greeting := ""
	if name != "" {
		greeting = "<p>" + html.EscapeString(name) + ",</p>"
	}
	return l.mailer.EnqueueEmail(ctx, notifications.Email{To: email, Subject: "Password Odyssey ERP / Your password for Odyssey ERP",
		Body: greeting + "<p>" + text + `</p><p><a href="` + html.EscapeString(address) + `">` + label + "</a></p>", CorrelationID: "password-link-" + rand.Text()})
}

type newPasswordPage struct{ Token, Error string }

// showNewPassword is where the link leads. The token stands behind the #, so that it is in no log and goes to no other site;
// the script of the page puts it into the form.
func (h *Handler) showNewPassword(w http.ResponseWriter, r *http.Request) {
	h.render(w, r, http.StatusOK, "pages/password_new.html", "Password baru / New password", newPasswordPage{})
}

func (h *Handler) choosePassword(w http.ResponseWriter, r *http.Request) {
	token, password := strings.TrimSpace(r.PostFormValue("token")), r.PostFormValue("password")
	refuse := func(status int, message string) {
		h.render(w, r, status, "pages/password_new.html", "Password baru / New password", newPasswordPage{Token: token, Error: message})
	}
	if h.forgottenOff() {
		h.back(w, r, "/auth/login", "error", shared.UserSafeMessage(errLinkOver))
		return
	}
	if len(password) < 8 || len(password) > 72 || password != r.PostFormValue("confirmation") {
		refuse(http.StatusBadRequest, "Password baru 8 sampai 72 karakter, dan konfirmasi harus sama / The new password has 8 to 72 characters, and the confirmation has to be the same")
		return
	}
	if signin.Published(password) {
		refuse(http.StatusBadRequest, signin.PublishedText)
		return
	}
	// Nobody guesses a token; this keeps somebody from having us hash passwords all day.
	if n, err := h.forgotten.attempts.Add(r.Context(), "password-links:new:"+shared.ClientNetwork(r.RemoteAddr), time.Hour); err != nil || n > linksPerNetwork {
		refuse(http.StatusTooManyRequests, "Terlalu banyak percobaan dari jaringan Anda. Coba lagi dalam satu jam / Too many attempts from your network. Try again in an hour")
		return
	}
	err := h.forgotten.use(r.Context(), token, password)
	var invalid *shared.ValidationError
	switch {
	case errors.Is(err, errLinkOver):
		h.back(w, r, forgottenPath, "error", shared.UserSafeMessage(err))
	case errors.As(err, &invalid):
		refuse(http.StatusBadRequest, invalid.Error())
	case err != nil:
		h.logger.Error("choose a new password", slog.Any("error", err))
		shared.WriteHTTPError(w, http.StatusInternalServerError, "")
	default:
		h.back(w, r, "/auth/login", "success", "Password baru tersimpan; sesi Anda di mana pun berakhir. Masuk sekarang. / The new password is stored; your sessions everywhere have ended. Sign in now.")
	}
}

// use gives the account of a link another password. Its sessions, its links and the identities at providers end: somebody
// else may have been in the account. The second step stays, and nobody is signed in by this.
func (l *PasswordLinks) use(ctx context.Context, token, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	var userID int64
	err = pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		var portal bool
		// The account first, and then what the link was given for: a password chosen since then, or at this moment, is not undone.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id=(SELECT user_id FROM password_links WHERE token_digest=$1) FOR NO KEY UPDATE`, shared.Digest(token)); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT u.id,EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=u.id AND p.active) FROM users u JOIN password_links l ON l.user_id=u.id AND l.session_epoch=u.session_epoch WHERE u.is_active AND l.token_digest=$1 AND l.expires_at>NOW()`, shared.Digest(token)).Scan(&userID, &portal)
		if errors.Is(err, pgx.ErrNoRows) {
			return errLinkOver
		}
		if err != nil {
			return err
		}
		if portal && len(password) < 12 {
			return shared.NewValidationError("", "Akun portal memerlukan sedikitnya 12 karakter / An account of the portal needs at least 12 characters")
		}
		used, err := tx.Exec(ctx, `DELETE FROM password_links WHERE token_digest=$1`, shared.Digest(token))
		if err != nil {
			return err
		}
		if used.RowsAffected() == 0 { // at the same moment
			return errLinkOver
		}
		if _, err := tx.Exec(ctx, `DELETE FROM password_links WHERE user_id=$1`, userID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2,session_epoch=session_epoch+1,password_change_required=FALSE,updated_at=NOW() WHERE id=$1`, userID, string(hash)); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: userID, Action: "password.reset_by_email", Entity: signin.AuditEntity, EntityID: strconv.FormatInt(userID, 10)})
	})
	if err != nil {
		return err
	}
	if l.notifier != nil {
		if err := l.notifier.Dispatch(ctx, notifications.PasswordReset(userID, "link:"+shared.Digest(token)[:16])); err != nil {
			l.logger.Warn("tell about a new password", slog.Any("error", err))
		}
	}
	return nil
}
