package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/notifications"
	"github.com/odyssey-erp/odyssey-erp/internal/outbox"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

// A company can have its people sign in with its identity provider only. That holds for those who work in this company
// alone, as only they can use its provider, and for as long as the connection is on. Some people keep their password, for
// the day on which the provider does not answer; whoever may change connections can then switch the rule off.

// demanded selects the connection with which user $1 has to sign in, if there is one. $2 are the roles that work everywhere.
const demanded = `SELECT s.connection_id,s.company_id FROM company_sign_in s WHERE ` + signin.RuleHolds + `
	AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id=s.company_id AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()))
	AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id<>s.company_id AND (a.valid_to IS NULL OR a.valid_to>NOW()))
	AND NOT EXISTS (SELECT 1 FROM portal_users p WHERE p.user_id=$1 AND p.company_id<>s.company_id AND p.active)
	AND NOT EXISTS (SELECT 1 FROM user_roles o JOIN roles r ON r.id=o.role_id WHERE o.user_id=$1 AND LOWER(TRIM(r.name))=ANY($2::text[]))`

// An exception that lost its second step or the right to change connections is none.
const excepted = ` AND NOT EXISTS (SELECT 1 FROM company_sign_in_exceptions e JOIN users u ON u.id=e.user_id WHERE e.company_id=s.company_id AND e.user_id=$1 AND ` + signin.WayInOfRule + `)`

// demands returns the connection with which somebody has to sign in, or 0. For an exception it is 0, and exception is true.
func (s *SingleSignOn) demands(ctx context.Context, db querier, userID int64) (connection int64, exception bool, err error) {
	err = db.QueryRow(ctx, `SELECT COALESCE(MAX(connection_id),0),EXISTS (`+demanded+`) FROM (`+demanded+excepted+`) d`, userID, s.global).Scan(&connection, &exception)
	return connection, exception && connection == 0, err
}

// Bound says whether somebody works under the rule of another company than this one. To let them into this one as well, with
// a portal, would lift the rule there.
func (s *SingleSignOn) Bound(ctx context.Context, tx pgx.Tx, userID, companyID int64) (bound bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (`+demanded+`) d WHERE d.company_id<>$3)`, userID, s.global, companyID).Scan(&bound)
	return bound, err
}

// needed refuses to switch the second step off for somebody whose password is kept for emergencies.
func (s *SingleSignOn) needed(ctx context.Context, tx pgx.Tx, userID int64) error {
	if s == nil {
		return nil
	}
	// Also while the connection is off, as it may come on again, and for somebody who works elsewhere as well.
	var kept bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM company_sign_in_exceptions e JOIN company_sign_in s ON s.company_id=e.company_id WHERE e.user_id=$1)`, userID).Scan(&kept); err != nil || !kept {
		return err
	}
	return errStillNeeded
}

var errStillNeeded = errors.New("auth: the second step belongs to an emergency password")

func init() {
	shared.RegisterUserSafeMessage(errStillNeeded, "Password Anda disimpan untuk keadaan darurat perusahaan, jadi verifikasi dua langkah tetap ada. Minta pengecualian Anda dihapus dulu di halaman integrasi / Your password is kept for emergencies of the company, so its second step stays. Have your exception removed first, on the page of the integration")
}

// Errors of the rule.
var (
	errNobodyLeft  = shared.NewValidationError("", "Pilih dulu sedikitnya satu akun yang tetap boleh memakai password: ia harus boleh mengubah integrasi dan memakai verifikasi dua langkah / First choose at least one account that may still use its password: it has to be allowed to change integrations, and to use the second step")
	errNeverUsed   = shared.NewValidationError("", "Masuklah dulu dengan penyedia ini, agar pasti bahwa ia bekerja / Sign in with this provider first, so that it is certain that it works")
	errNotHere     = shared.NewValidationError("", "Akun ini tidak bekerja hanya di perusahaan ini / This account does not work in this company alone")
	errNoException = shared.NewValidationError("", "Akun ini harus boleh mengubah integrasi dan memakai verifikasi dua langkah / This account has to be allowed to change integrations, and to use the second step")
)

// Rules is who signs in how, for the page of a connection.
type Rules struct {
	pool   *pgxpool.Pool
	global []string
}

// Rules returns the rules of all companies.
func (s *SingleSignOn) Rules() *Rules { return &Rules{pool: s.pool, global: s.global} }

// Exception is somebody who may use a password although the others may not.
type Exception struct {
	UserID      int64
	Name, Email string
	Usable      bool // may change connections and uses the second step
	Used        *time.Time
}

// Rule is how the people of a company sign in.
type Rule struct {
	Required   bool // with this connection
	Since      *time.Time
	By         string
	Exceptions []Exception
	Elsewhere  int64 // people who also work in another company, for whom it does not hold
	Shut       bool  // nobody is left who could take it back if the provider did not answer
}

// usable says whether user u can switch the rule of company $1 off when the provider does not answer.
const usable = signin.WayIn

// Of returns the rule of a company with regard to one of its connections.
func (r *Rules) Of(ctx context.Context, companyID, connectionID int64) (rule Rule, err error) {
	err = r.pool.QueryRow(ctx, `SELECT s.connection_id IS NOT NULL,s.required_at,COALESCE(NULLIF(u.name,''),u.email,''),
			(SELECT COUNT(DISTINCT a.user_id) FROM rbac_user_role_assignments a JOIN users w ON w.id=a.user_id AND w.is_active WHERE a.company_id=$1 AND (a.valid_to IS NULL OR a.valid_to>NOW())
				AND (EXISTS (SELECT 1 FROM rbac_user_role_assignments b WHERE b.user_id=a.user_id AND b.company_id<>$1 AND (b.valid_to IS NULL OR b.valid_to>NOW()))
					OR EXISTS (SELECT 1 FROM user_roles o JOIN roles l ON l.id=o.role_id WHERE o.user_id=a.user_id AND LOWER(TRIM(l.name))=ANY($3::text[]))))
		FROM companies c LEFT JOIN company_sign_in s ON s.company_id=c.id AND s.connection_id=$2 LEFT JOIN users u ON u.id=s.required_by WHERE c.id=$1`, companyID, connectionID, r.global).Scan(&rule.Required, &rule.Since, &rule.By, &rule.Elsewhere)
	if err != nil {
		return rule, err
	}
	rows, err := r.pool.Query(ctx, `SELECT u.id,u.name,u.email,`+usable+`,(SELECT MAX(l.occurred_at) FROM audit_logs l WHERE l.actor_id=u.id AND l.action='sign_in.exception')
		FROM company_sign_in_exceptions e JOIN users u ON u.id=e.user_id WHERE e.company_id=$1 ORDER BY u.email`, companyID)
	if err != nil {
		return rule, err
	}
	rule.Exceptions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Exception])
	rule.Shut = rule.Required && !slices.ContainsFunc(rule.Exceptions, func(e Exception) bool { return e.Usable })
	return rule, err
}

func (r *Rules) change(ctx context.Context, companyID, actorID int64, action string, meta map[string]any, do func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		// One change at a time, so that two people do not remove the last two exceptions, here or by closing an account.
		if err := signin.LockAccess(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT 1 FROM companies WHERE id=$1 FOR NO KEY UPDATE`, companyID); err != nil {
			return err
		}
		if err := do(tx); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: actorID, Action: action, Entity: "sign_in_rule", EntityID: fmt.Sprint(companyID), Meta: meta})
	})
}

// kept refuses a rule without somebody who can switch it off again.
func (r *Rules) kept(ctx context.Context, tx pgx.Tx, companyID int64) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM company_sign_in_exceptions e JOIN users u ON u.id=e.user_id WHERE e.company_id=$1 AND `+usable+`)`, companyID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return errNobodyLeft
	}
	return nil
}

// Require lets the people of a company sign in with a connection only. Somebody has done so lately, and somebody keeps a
// password, so that nobody shuts everybody out with a provider that does not work.
func (r *Rules) Require(ctx context.Context, companyID, actorID, connectionID int64) error {
	return r.change(ctx, companyID, actorID, "require", map[string]any{"connection": connectionID}, func(tx pgx.Tx) error {
		var used bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_identities i JOIN connector_connections n ON n.company_id=i.company_id AND n.id=$2 AND n.provider='oidc' AND n.status<>'disabled' WHERE i.company_id=$1 AND i.connection_id=n.id AND i.used_at>NOW()-INTERVAL '30 days')`, companyID, connectionID).Scan(&used); err != nil {
			return err
		}
		if !used {
			return errNeverUsed
		}
		if err := r.kept(ctx, tx, companyID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO company_sign_in(company_id,connection_id,required_by) VALUES($1,$2,$3) ON CONFLICT (company_id) DO UPDATE SET connection_id=$2,required_by=$3,required_at=NOW()`, companyID, connectionID, actorID)
		return err
	})
}

// Release lets people use their passwords again.
func (r *Rules) Release(ctx context.Context, companyID, actorID int64) error {
	return r.change(ctx, companyID, actorID, "release", nil, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM company_sign_in WHERE company_id=$1`, companyID)
		return err
	})
}

// Except lets somebody use their password although the others may not.
func (r *Rules) Except(ctx context.Context, companyID, actorID int64, email string) error {
	email = strings.ToLower(strings.TrimSpace(email))
	return r.change(ctx, companyID, actorID, "except", map[string]any{"email": email}, func(tx pgx.Tx) error {
		var userID int64
		var ok bool
		err := tx.QueryRow(ctx, `SELECT u.id,`+usable+` FROM users u WHERE u.email=$2 AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND (a.valid_to IS NULL OR a.valid_to>NOW()))`, companyID, email).Scan(&userID, &ok)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotHere
		}
		if err != nil {
			return err
		}
		if !ok {
			return errNoException
		}
		_, err = tx.Exec(ctx, `INSERT INTO company_sign_in_exceptions(company_id,user_id,added_by) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`, companyID, userID, actorID)
		return err
	})
}

// Remove takes the exception of somebody back, except the last one while the rule holds.
func (r *Rules) Remove(ctx context.Context, companyID, actorID, userID int64) error {
	return r.change(ctx, companyID, actorID, "end_exception", map[string]any{"user_id": userID}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM company_sign_in_exceptions WHERE company_id=$1 AND user_id=$2`, companyID, userID); err != nil {
			return err
		}
		var required bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM company_sign_in WHERE company_id=$1)`, companyID).Scan(&required); err != nil || !required {
			return err
		}
		return r.kept(ctx, tx, companyID)
	})
}

// LoggedOutEvent is what the connector of an identity provider says when somebody has signed out there.
const LoggedOutEvent = "auth.user.logged_out"

// EndAtProvider ends the sessions of somebody that began at a provider at which they have signed out, or from which their
// company has removed them. Sessions that began with a password go on.
func EndAtProvider(pool *pgxpool.Pool) outbox.Handler {
	return func(ctx context.Context, event outbox.Event) error {
		var who struct {
			Issuer  string `json:"issuer"`
			Subject string `json:"subject"`
			Session string `json:"session_id"`
			Issued  string `json:"issued_at"`
		}
		if err := json.Unmarshal(event.Payload, &who); err != nil || who.Issuer == "" || who.Subject == "" && who.Session == "" {
			return fmt.Errorf("auth: the notice names nobody: %w", outbox.ErrPermanent)
		}
		// Whoever has signed in again since is not signed out by an old notice, also when it is sent once more. The clock of
		// the provider may be a little behind ours.
		at := event.CreatedAt
		if issued, err := time.Parse(time.RFC3339, who.Issued); err == nil && issued.Year() > 2000 && issued.Add(time.Minute).Before(at) { // some providers leave it out
			at = issued.Add(time.Minute)
		}
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			rows, err := tx.Query(ctx, `UPDATE user_identities i SET signed_out_at=GREATEST(i.signed_out_at,$5) WHERE i.company_id=$1 AND i.issuer=$2
				AND (i.subject=$3 OR $3='' AND (i.provider_session=$4 OR EXISTS (SELECT 1 FROM sessions s WHERE s.user_id=i.user_id AND s.provider_session=$4))) RETURNING i.user_id`, event.CompanyID, who.Issuer, who.Subject, who.Session, at)
			if err != nil {
				return err
			}
			users, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return err
			}
			for _, userID := range users {
				if err := shared.RecordAudit(ctx, tx, shared.AuditLog{ActorID: userID, Action: "sign_out.provider", Entity: signin.AuditEntity, EntityID: fmt.Sprint(userID)}); err != nil {
					return err
				}
			}
			return nil // nobody, if they have never linked an account
		})
	}
}

// TellAboutException tells those who may change connections that somebody has signed in with a password that is kept for the
// day on which the provider does not answer.
func (r *Rules) TellAboutException(ctx context.Context, notifier Notifier, userID int64) error {
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT u.id,e.company_id,x.email FROM company_sign_in_exceptions e JOIN company_sign_in s ON s.company_id=e.company_id JOIN users x ON x.id=e.user_id
		JOIN rbac_user_role_assignments a ON a.company_id=e.company_id AND a.branch_id IS NULL AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())
		JOIN role_permissions rp ON rp.role_id=a.role_id JOIN permissions p ON p.id=rp.permission_id AND p.name='org.edit' JOIN users u ON u.id=a.user_id AND u.is_active WHERE e.user_id=$1`, userID)
	if err != nil {
		return err
	}
	type person struct {
		ID, Company int64
		Email       string
	}
	people, err := pgx.CollectRows(rows, pgx.RowToStructByPos[person])
	for _, p := range people {
		err = errors.Join(err, notifier.Dispatch(ctx, notifications.Message{RecipientID: p.ID, Type: notifications.TypeSignInException, DedupeKey: fmt.Sprintf("sign-in-exception:%d:%d", userID, time.Now().UnixNano()),
			Title: "Masuk dengan password darurat / Signed in with an emergency password", Body: notifications.Plain(p.Email), URL: shared.InCompany("/settings/integrations", p.Company)}))
	}
	return err
}

// Watch tells those who may change connections, once a day, that nobody is left who could take the rule back if the provider
// did not answer: accounts are closed, and roles end by themselves.
func (r *Rules) Watch(ctx context.Context, notifier Notifier) error {
	companies, err := signin.WithoutWayIn(ctx, r.pool, false)
	if err != nil || len(companies) == 0 {
		return err
	}
	rows, err := r.pool.Query(ctx, `SELECT DISTINCT a.user_id,a.company_id FROM rbac_user_role_assignments a JOIN users u ON u.id=a.user_id AND u.is_active JOIN role_permissions rp ON rp.role_id=a.role_id JOIN permissions p ON p.id=rp.permission_id AND p.name='org.edit'
		WHERE a.company_id=ANY($1) AND a.branch_id IS NULL AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()) ORDER BY 2,1`, companies)
	if err != nil {
		return err
	}
	people, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ User, Company int64 }])
	for _, p := range people {
		err = errors.Join(err, notifier.Dispatch(ctx, notifications.Message{RecipientID: p.User, Type: notifications.TypeSignInException, DedupeKey: fmt.Sprintf("sign-in-shut:%d:%s", p.Company, time.Now().UTC().Format(time.DateOnly)),
			Title: "Tidak ada jalan masuk darurat / No way in for emergencies", Body: "Bila penyedia identitas tidak menjawab, tidak ada yang dapat masuk. Pilih akun yang tetap boleh memakai password. / If the identity provider does not answer, nobody can sign in. Choose an account that may still use its password.", URL: shared.InCompany("/settings/integrations", p.Company)}))
	}
	return err
}

// Show returns the Rule for the page of a connection.
func (r *Rules) Show(ctx context.Context, companyID, connectionID int64) (any, error) {
	return r.Of(ctx, companyID, connectionID)
}

// Mount registers what the buttons on the page of a connection do.
func (r *Rules) Mount(router chi.Router) { router.Post("/{id}/sign-in", r.act) }

func (r *Rules) act(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	who, _ := shared.IdentityFromContext(ctx)
	connection, _ := strconv.ParseInt(chi.URLParam(req, "id"), 10, 64)
	message, err := "", error(errSSOChanged)
	switch req.PostFormValue("action") {
	case "require":
		message, err = "Mulai sekarang karyawan perusahaan ini masuk lewat penyedia ini / From now on the people of this company sign in with this provider", r.Require(ctx, who.CompanyID, who.UserID, connection)
	case "release":
		message, err = "Password dapat dipakai lagi / Passwords can be used again", r.Release(ctx, who.CompanyID, who.UserID)
	case "except":
		message, err = "Akun ini tetap boleh memakai password / This account may still use its password", r.Except(ctx, who.CompanyID, who.UserID, req.PostFormValue("email"))
	case "end":
		user, _ := strconv.ParseInt(req.PostFormValue("user_id"), 10, 64)
		message, err = "Pengecualian dihapus / The exception was removed", r.Remove(ctx, who.CompanyID, who.UserID, user)
	}
	flash := shared.FlashMessage{Kind: "success", Message: message}
	if err != nil {
		flash = shared.FlashMessage{Kind: "danger", Message: shared.UserMessage(err)}
	}
	if sess := shared.SessionFromContext(ctx); sess != nil {
		sess.AddFlash(flash)
	}
	http.Redirect(w, req, fmt.Sprintf("/settings/integrations/%d", connection), http.StatusSeeOther)
}
