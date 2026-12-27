package signin

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// published are the passwords of the demonstration data. They stand in the documentation, so everybody knows them.
var published = []string{"admin123", "manager123", "accountant123", "password123"}

// Published says whether a password is one that everybody can read.
func Published(password string) bool { return slices.Contains(published, password) }

// PublishedText tells somebody who wants to use one.
const PublishedText = "Password ini tertulis di dokumentasi, jadi semua orang mengetahuinya; pilih yang lain / This password stands in the documentation, so everybody knows it; choose another"

// RefusePublished opens nothing with a published password any more, whoever still has one: earlier guides had operators load
// the demonstration data into production. The owner of such an account asks for a new password, or the operator sets one with
// bootstrap-admin --set-password.
func (c *Checker) RefusePublished() *Checker {
	c.refusePublished = true
	return c
}

func (c *Checker) refuses(password string) bool {
	if !c.refusePublished || !Published(password) {
		return false
	}
	c.logger.Warn("an account still has a password of the demonstration data, which opens nothing here", slog.String("remedy", "choose a new password, or switch the account off"))
	return true
}

// PublishedPasswordsWork says where the demonstration data may be used: for development and tests, and in staging, whose
// certification signs in with one of these passwords. Everywhere else, also where APP_ENV is misspelt, they open nothing.
func PublishedPasswordsWork(environment string) bool {
	switch strings.ToLower(strings.TrimSpace(environment)) {
	case "", "development", "test", "staging":
		return true
	}
	return false
}

// DemonstrationData refuses to load it where people work with real data: it brings accounts whose passwords everybody can read.
// The environment may be that of somebody's shell and not that of the server, so a database that has companies, and none of the
// demonstration data, is refused as well.
func DemonstrationData(ctx context.Context, db interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, environment string) error {
	const instead = "A new installation begins with bootstrap-admin, see docs/DEPLOYMENT.md"
	switch strings.ToLower(strings.TrimSpace(environment)) {
	case "", "development", "test":
	default:
		return errors.New("the demonstration data is for development only, and APP_ENV is " + environment + ". " + instead)
	}
	var theirs bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM companies) AND NOT EXISTS (SELECT 1 FROM companies WHERE code IN ('ODY-01','NTP-HQ'))`).Scan(&theirs); err != nil {
		return err
	}
	if theirs {
		return errors.New("this database has companies of its own: the demonstration data does not belong here. " + instead)
	}
	return nil
}

// SetPassword is for the operator of the server, when nobody else can help: where the application sends no email, and its
// profile has no page on which an administrator gives a new password. The roles stay, the sessions end, and the owner
// chooses another one after signing in.
func SetPassword(ctx context.Context, tx pgx.Tx, email, hash string) error {
	var userID int64
	if err := tx.QueryRow(ctx, `UPDATE users SET password_hash=$2,password_change_required=TRUE,session_epoch=session_epoch+1,updated_at=NOW() WHERE email=LOWER(BTRIM($1)) RETURNING id`, email, hash).Scan(&userID); err != nil {
		return err
	}
	return shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: userID, Action: "password.set_by_operator", Entity: AuditEntity, EntityID: strconv.FormatInt(userID, 10), Meta: map[string]any{}})
}
