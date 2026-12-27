package app

import (
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/auth"
	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// changePassword replaces the password of the signed-in user, who enters the old
// one again. Every other session of the user ends.
func (p RouterParams) changePassword(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	sess := shared.SessionFromContext(ctx)
	if sess == nil || sess.User() == "" {
		http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
		return
	}
	next := "/settings"
	done := func(kind, message string) {
		sess.AddFlash(shared.FlashMessage{Kind: kind, Message: message})
		http.Redirect(w, r, next, http.StatusSeeOther)
	}
	password := r.PostFormValue("new_password")
	if len(password) < 8 || len(password) > 72 || password != r.PostFormValue("confirm_password") {
		done("error", "Password baru 8 sampai 72 karakter, dan konfirmasi harus sama / The new password has 8 to 72 characters, and the confirmation has to be the same")
		return
	}
	if signin.Published(password) {
		done("error", signin.PublishedText)
		return
	}
	if password == r.PostFormValue("current_password") {
		done("error", "Password baru harus berbeda dari password saat ini / The new password has to differ from the current one")
		return
	}
	id, err := strconv.ParseInt(sess.User(), 10, 64)
	if err != nil || p.Pool == nil || p.SignIn == nil {
		done("error", "Password tidak dapat diperbarui / The password cannot be changed")
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		done("error", "Password tidak dapat diperbarui / The password cannot be changed")
		return
	}
	var epoch int32
	err = pgx.BeginFunc(ctx, p.Pool, func(tx pgx.Tx) error {
		if err := p.SignIn.Own(ctx, tx, id, r.PostFormValue("current_password")); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `UPDATE users SET password_hash=$2, session_epoch=session_epoch+1, password_change_required=FALSE, updated_at=NOW() WHERE id=$1 RETURNING session_epoch`, id, string(hash)).Scan(&epoch); err != nil {
			return err
		}
		return shared.NewAuditLogger(p.Pool).RecordTx(ctx, tx, shared.AuditLog{ActorID: id, Action: "password.change", Entity: signin.AuditEntity, EntityID: sess.User()})
	})
	if errors.Is(err, signin.ErrWrongPassword) || errors.Is(err, signin.ErrTooManyAttempts) {
		done("error", shared.UserSafeMessage(err))
		return
	}
	if err != nil {
		p.Logger.Error("change password", slog.Any("error", err))
		done("error", "Password tidak dapat diperbarui / The password cannot be changed")
		return
	}
	before := sess.ID
	auth.ForgetProvider(sess) // the new password took the links away, and they know it
	sess.SetEpoch(epoch)
	sess.Renew()
	if err := auth.RenameSession(ctx, p.Pool, before, sess.ID); err != nil {
		p.Logger.Warn("list renewed session", slog.Any("error", err))
	}
	if p.NotificationDispatcher != nil {
		if err := p.NotificationDispatcher.Dispatch(ctx, notifications.PasswordReset(id, chimw.GetReqID(ctx))); err != nil {
			p.Logger.Warn("dispatch password notification", slog.Any("error", err))
		}
	}
	if page := shared.KeptPage(sess); page != "" && ctx.Value(choosePasswordKey{}) != nil {
		next = page // what they wanted before they had to choose one
		shared.ForgetPage(sess)
	}
	done("success", "Password berhasil diperbarui; sesi Anda di perangkat lain berakhir / The password is changed; your sessions on other devices have ended")
}
