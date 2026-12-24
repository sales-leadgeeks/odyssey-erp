// Package access administers people: their accounts, the roles they hold in a
// company, reviews of these roles, and what a role allows.
//
// A database holds companies whose administrators do not trust each other. Two
// rules follow. Nobody gives, takes or takes over more than they hold themselves.
// And an account, which is the same in every company, is only changed by somebody
// who administers people in all the companies its owner works in.
package access

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
)

var (
	ErrNotFound      = errors.New("access: not found")
	ErrOwn           = errors.New("access: own account")
	ErrMoreRights    = errors.New("access: more rights than the actor holds")
	ErrOtherCompany  = errors.New("access: person works in a company the actor does not administer")
	ErrAlready       = errors.New("access: role is held already")
	ErrRole          = errors.New("access: role does not exist")
	ErrGlobalRole    = errors.New("access: role works in every company")
	ErrInvalid       = errors.New("access: invalid input")
	ErrEmailTaken    = errors.New("access: email has an account")
	ErrReviewClosed  = errors.New("access: review is closed")
	ErrChanged       = errors.New("access: role has been changed since")
	ErrEveryCompany  = errors.New("access: roles are the same in every company")
	ErrLastOfItsKind = errors.New("access: the actor would lose access to this page")
)

func init() {
	for err, message := range map[error]string{
		ErrNotFound:      "Tidak ditemukan di perusahaan ini / Not found in this company",
		ErrOwn:           "Akses sendiri diubah oleh administrator lain / Your own access is changed by another administrator",
		ErrMoreRights:    "Orang atau peran ini memiliki hak yang tidak Anda miliki / This person or role has rights that you do not hold",
		ErrOtherCompany:  "Orang ini juga bekerja di perusahaan yang tidak Anda kelola; akunnya hanya dapat diubah oleh administrator semua perusahaan itu / This person also works in a company you do not administer; only an administrator of all of them can change the account",
		ErrAlready:       "Orang ini sudah memegang peran itu / This person holds that role already",
		ErrRole:          "Pilih peran yang ada / Choose a role that exists",
		ErrGlobalRole:    "Peran ini berlaku di semua perusahaan dan hanya dikelola oleh operator server / This role works in every company, and only the operator of the server manages it",
		ErrInvalid:       "Periksa kembali isian: ada nilai yang kurang atau tidak dapat dipakai / Check the form: a value is missing or cannot be used",
		ErrEmailTaken:    "Email ini sudah memiliki akun / This email has an account already",
		ErrReviewClosed:  "Tinjauan ini sudah diputuskan / This review has been decided",
		ErrChanged:       "Seseorang telah mengubah peran ini sejak halaman dibuka; periksa lagi / Somebody has changed this role since the page was opened; check it again",
		ErrEveryCompany:  "Peran berlaku di semua perusahaan; hanya administrator organisasi yang dapat mengubahnya / A role is the same in every company; only an administrator of the organization can change it",
		ErrLastOfItsKind: "Anda akan kehilangan akses ke halaman ini / You would lose access to this page",
	} {
		shared.RegisterUserSafeMessage(err, message)
	}
}

// Actor is the administrator who asks.
type Actor struct {
	UserID, CompanyID int64
	Companies         []int64 // where the actor may work
	Organization      bool    // may change what every company shares
}

// Service administers people and roles.
type Service struct {
	pool           *pgxpool.Pool
	audit          *shared.AuditLogger
	globalRoles    []string
	rolesInCompany bool
}

// NewService returns a service. globalRoles work in every company and are never
// given here. rolesInCompany says that the profile reads permissions from the roles
// held in a company.
func NewService(pool *pgxpool.Pool, globalRoles []string, rolesInCompany bool) *Service {
	s := &Service{pool: pool, audit: shared.NewAuditLogger(pool), rolesInCompany: rolesInCompany, globalRoles: []string{}}
	for _, role := range globalRoles {
		s.globalRoles = append(s.globalRoles, strings.ToLower(strings.TrimSpace(role)))
	}
	return s
}

// lasting is the condition that an assignment a counts now or later.
const lasting = `(a.valid_to IS NULL OR a.valid_to>NOW())`

// holds is the condition that user $1 has the permission of rp now: in company $2
// on a profile that reads permissions there ($3), otherwise through any role.
const holds = `CASE WHEN $3 THEN EXISTS (SELECT 1 FROM rbac_user_role_assignments m JOIN role_permissions mp ON mp.role_id=m.role_id
		WHERE m.user_id=$1 AND m.company_id=$2 AND m.branch_id IS NULL AND m.valid_from<=NOW() AND (m.valid_to IS NULL OR m.valid_to>NOW()) AND mp.permission_id=rp.permission_id)
	ELSE EXISTS (SELECT 1 FROM user_roles m JOIN role_permissions mp ON mp.role_id=m.role_id WHERE m.user_id=$1 AND mp.permission_id=rp.permission_id) END`

// person is what decides about an account.
type person struct {
	ID          int64
	Email, Name string
	Active      bool
	Here        bool    // works in the company of the actor
	Companies   []int64 // in which the person works or will, or has a portal
	Portal      bool    // a customer, a supplier or an employee with a portal
	Global      bool    // holds a role that works in every company
}

// find returns an account the actor may see: of somebody who works in the active
// company, and for an administrator of the organization also of whoever works
// elsewhere, but only in companies where the actor does too, or nowhere yet.
func (s *Service) find(ctx context.Context, tx pgx.Tx, actor Actor, userID int64, lock string) (person, error) {
	var p person
	err := tx.QueryRow(ctx, `SELECT u.id,u.email,u.name,u.is_active,
			EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$2 AND `+lasting+`),
			ARRAY(SELECT a.company_id FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND `+lasting+` UNION SELECT m.company_id FROM portal_users m WHERE m.user_id=u.id ORDER BY 1),
			EXISTS (SELECT 1 FROM portal_users m WHERE m.user_id=u.id),
			`+global("u.id", "$3")+`
		FROM users u WHERE u.id=$1 `+lock, userID, actor.CompanyID, s.globalRoles).Scan(&p.ID, &p.Email, &p.Name, &p.Active, &p.Here, &p.Companies, &p.Portal, &p.Global)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	if !p.Here && (!actor.Organization || p.Portal || !actor.worksInAll(p.Companies)) {
		return p, ErrNotFound
	}
	return p, nil
}

const forUpdate = `FOR NO KEY UPDATE OF u`

// global is the condition that a user holds one of the roles that work in every
// company.
func global(user, roles string) string {
	return `EXISTS (SELECT 1 FROM user_roles g JOIN roles r ON r.id=g.role_id WHERE g.user_id=` + user + ` AND LOWER(TRIM(r.name))=ANY(` + roles + `))`
}

func (a Actor) worksInAll(companies []int64) bool {
	return !slices.ContainsFunc(companies, func(id int64) bool { return !slices.Contains(a.Companies, id) })
}

// mayChangeAccount refuses changes that reach beyond the companies of the actor, or
// would let the actor act with more rights than their own.
func (s *Service) mayChangeAccount(ctx context.Context, tx pgx.Tx, actor Actor, p person) error {
	if p.ID == actor.UserID {
		return ErrOwn
	}
	if !actor.worksInAll(p.Companies) {
		return ErrOtherCompany
	}
	var actorGlobal, more bool
	// Rights are compared over all roles, and where a profile reads them in a
	// company also in each company in which the person has some.
	err := tx.QueryRow(ctx, `SELECT `+global("$1", "$3")+`,
		EXISTS (SELECT 1 FROM user_roles t JOIN role_permissions rp ON rp.role_id=t.role_id WHERE t.user_id=$2
			AND NOT EXISTS (SELECT 1 FROM user_roles m JOIN role_permissions mp ON mp.role_id=m.role_id WHERE m.user_id=$1 AND mp.permission_id=rp.permission_id))
		OR $4 AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id WHERE a.user_id=$2 AND `+lasting+`
			AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments m JOIN role_permissions mp ON mp.role_id=m.role_id
				WHERE m.user_id=$1 AND m.company_id=a.company_id AND m.branch_id IS NULL AND m.valid_from<=NOW() AND (m.valid_to IS NULL OR m.valid_to>NOW()) AND mp.permission_id=rp.permission_id))`,
		actor.UserID, p.ID, s.globalRoles, s.rolesInCompany).Scan(&actorGlobal, &more)
	if err != nil {
		return err
	}
	if more || (p.Global && !actorGlobal) {
		return ErrMoreRights
	}
	return nil
}

// isGlobal reports whether a role works in every company.
func (s *Service) isGlobal(role string) bool {
	return slices.Contains(s.globalRoles, strings.ToLower(strings.TrimSpace(role)))
}

// role returns the name of a role the actor can give and end in the company: one
// whose rights the actor holds there.
func (s *Service) role(ctx context.Context, tx pgx.Tx, actor Actor, roleID int64) (name string, err error) {
	var more bool
	err = tx.QueryRow(ctx, `SELECT r.name, EXISTS (SELECT 1 FROM role_permissions rp WHERE rp.role_id=r.id AND NOT `+holds+`)
		FROM roles r WHERE r.id=$4 FOR SHARE OF r`, actor.UserID, actor.CompanyID, s.rolesInCompany, roleID).Scan(&name, &more)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return "", ErrRole
	case err != nil:
		return "", err
	case s.isGlobal(name):
		return "", ErrGlobalRole
	case more:
		return "", ErrMoreRights
	}
	return name, nil
}

// Rights lists the permissions the actor can pass on in the company. Those held for
// a branch only are not among them.
func (s *Service) Rights(ctx context.Context, actor Actor) ([]string, error) {
	rows, err := s.pool.Query(ctx, `SELECT p.name FROM permissions p CROSS JOIN LATERAL (SELECT p.id AS permission_id) rp WHERE `+holds+` ORDER BY p.name`, actor.UserID, actor.CompanyID, s.rolesInCompany)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Service) record(ctx context.Context, tx pgx.Tx, actor Actor, action, entity string, id int64, meta map[string]any) error {
	if meta == nil {
		meta = map[string]any{}
	}
	meta["company_id"] = actor.CompanyID
	return s.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: actor.UserID, Action: action, Entity: entity, EntityID: strconv.FormatInt(id, 10), Meta: meta})
}

func (s *Service) change(ctx context.Context, actor Actor, userID int64, do func(tx pgx.Tx, p person) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		p, err := s.find(ctx, tx, actor, userID, forUpdate)
		if err != nil {
			return err
		}
		return do(tx, p)
	})
}

// NewRole is a role given to somebody in the company of the actor.
type NewRole struct {
	RoleID   int64
	BranchID *int64
	From     *time.Time // now when nil
	Until    *time.Time
}

// GiveRole gives a role in the company, for a time or for good.
func (s *Service) GiveRole(ctx context.Context, actor Actor, userID int64, in NewRole) (assignmentID int64, err error) {
	err = s.change(ctx, actor, userID, func(tx pgx.Tx, p person) error {
		if p.ID == actor.UserID {
			return ErrOwn
		}
		name, err := s.role(ctx, tx, actor, in.RoleID)
		if err != nil {
			return err
		}
		// Where a role counts in every company its holder works in, giving it here
		// gives it there as well.
		if !s.rolesInCompany && !actor.worksInAll(p.Companies) {
			return ErrOtherCompany
		}
		var held, over bool
		if err := tx.QueryRow(ctx, `SELECT $5::timestamptz IS NOT NULL AND $5<=GREATEST(NOW(),$6::timestamptz), EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id=$2 AND a.role_id=$3 AND a.branch_id IS NOT DISTINCT FROM $4 AND `+lasting+`)`, userID, actor.CompanyID, in.RoleID, in.BranchID, in.Until, in.From).Scan(&over, &held); err != nil {
			return err
		}
		if over {
			return ErrInvalid
		}
		if held {
			return ErrAlready
		}
		err = tx.QueryRow(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,branch_id,valid_from,valid_to) VALUES($1,$2,$3,$4,COALESCE($5,NOW()),$6) RETURNING id`, actor.CompanyID, userID, in.RoleID, in.BranchID, in.From, in.Until).Scan(&assignmentID)
		if constraint(err) == "rbac_user_role_assignments_branch_company_fk" {
			return ErrInvalid
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO user_roles(user_id,role_id) SELECT user_id,role_id FROM rbac_user_role_assignments WHERE id=$1 AND valid_from<=NOW() ON CONFLICT DO NOTHING`, assignmentID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "users.role_given", "user", userID, map[string]any{"role": name, "assignment_id": assignmentID, "until": in.Until})
	})
	return assignmentID, err
}

func constraint(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.ConstraintName
	}
	return ""
}

// EndRole takes a role away in the company of the actor.
func (s *Service) EndRole(ctx context.Context, actor Actor, assignmentID int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var userID, roleID int64
		err := tx.QueryRow(ctx, `SELECT user_id,role_id FROM rbac_user_role_assignments a WHERE id=$1 AND company_id=$2 AND `+lasting, assignmentID, actor.CompanyID).Scan(&userID, &roleID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if userID == actor.UserID {
			return ErrOwn
		}
		if _, err := s.find(ctx, tx, actor, userID, forUpdate); err != nil {
			return err
		}
		name, err := s.role(ctx, tx, actor, roleID)
		if err != nil {
			return err
		}
		if err := endAssignments(ctx, tx, `a.id=$1`, assignmentID); err != nil {
			return err
		}
		if err := s.syncRoles(ctx, tx, &userID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "users.role_ended", "user", userID, map[string]any{"role": name, "assignment_id": assignmentID})
	})
}

// endAssignments ends what has begun and removes what has not.
func endAssignments(ctx context.Context, tx pgx.Tx, which string, args ...any) error {
	if _, err := tx.Exec(ctx, `DELETE FROM rbac_user_role_assignments a WHERE `+which+` AND a.valid_from>=NOW()`, args...); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE rbac_user_role_assignments a SET valid_to=NOW() WHERE `+which+` AND `+lasting, args...)
	return err
}

// syncRoles makes user_roles, from which some profiles read all permissions, follow
// the roles held in companies: a role whose time has begun is added, and one that is
// held in no company any more is taken out. Three things are left alone: roles that
// were never held in a company, those that work in every company, and a role that is
// missing although it was not given ahead of time, because somebody took it away
// there. userID nil means everybody.
func (s *Service) syncRoles(ctx context.Context, tx pgx.Tx, userID *int64) error {
	const where = `($1::bigint IS NULL OR %[1]s.user_id=$1) AND NOT EXISTS (SELECT 1 FROM roles r WHERE r.id=%[1]s.role_id AND LOWER(TRIM(r.name))=ANY($2))`
	const current = `a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW())`
	if _, err := tx.Exec(ctx, `INSERT INTO user_roles(user_id,role_id) SELECT DISTINCT a.user_id,a.role_id FROM rbac_user_role_assignments a WHERE `+fmt.Sprintf(where, "a")+` AND `+current+` AND a.valid_from>a.created_at ON CONFLICT DO NOTHING`, userID, s.globalRoles); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM user_roles ur WHERE `+fmt.Sprintf(where, "ur")+`
		AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=ur.user_id AND a.role_id=ur.role_id)
		AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=ur.user_id AND a.role_id=ur.role_id AND `+current+`)`, userID, s.globalRoles)
	return err
}

// SyncRoles applies the roles whose time has begun or is over.
func (s *Service) SyncRoles(ctx context.Context) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// So that no role is given between reading what is held and taking away the rest.
		if _, err := tx.Exec(ctx, `LOCK TABLE rbac_user_role_assignments IN SHARE MODE`); err != nil {
			return err
		}
		return s.syncRoles(ctx, tx, nil)
	})
}

// Rename changes name and email of an account.
func (s *Service) Rename(ctx context.Context, actor Actor, userID int64, name, email string) error {
	name, email = strings.TrimSpace(name), strings.TrimSpace(email)
	if addr, err := mail.ParseAddress(email); name == "" || len(name) > 200 || len(email) > 254 || err != nil || addr.Address != email {
		return ErrInvalid
	}
	return s.change(ctx, actor, userID, func(tx pgx.Tx, p person) error {
		if err := s.mayChangeAccount(ctx, tx, actor, p); err != nil {
			return err
		}
		var taken bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE LOWER(email)=LOWER($1) AND id<>$2)`, email, userID).Scan(&taken); err != nil {
			return err
		}
		if taken {
			return ErrEmailTaken
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET name=$2,email=$3,updated_at=NOW() WHERE id=$1`, userID, name, email); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "users.renamed", "user", userID, map[string]any{"email_changed": email != p.Email})
	})
}

// SetActive closes an account, which ends its sessions, or opens it again.
func (s *Service) SetActive(ctx context.Context, actor Actor, userID int64, active bool) error {
	return s.change(ctx, actor, userID, func(tx pgx.Tx, p person) error {
		if err := s.mayChangeAccount(ctx, tx, actor, p); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET is_active=$2,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1 AND is_active<>$2`, userID, active); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, map[bool]string{true: "users.reopened", false: "users.closed"}[active], "user", userID, nil)
	})
}

// ResetPassword returns a new password for somebody who has forgotten theirs. Its
// sessions end, and the owner has to choose another one after signing in. The second
// step stays.
func (s *Service) ResetPassword(ctx context.Context, actor Actor, userID int64) (string, error) {
	code := rand.Text()
	password := code[:5] + "-" + code[5:10] + "-" + code[10:15] + "-" + code[15:20]
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	err = s.change(ctx, actor, userID, func(tx pgx.Tx, p person) error {
		if err := s.mayChangeAccount(ctx, tx, actor, p); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2,password_change_required=TRUE,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1`, userID, string(hash)); err != nil {
			return err
		}
		if err := s.record(ctx, tx, actor, "users.password_reset", "user", userID, nil); err != nil {
			return err
		}
		return s.audit.RecordTx(ctx, tx, shared.AuditLog{ActorID: userID, Action: "password.reset_by_administrator", Entity: signin.AuditEntity, EntityID: strconv.FormatInt(userID, 10), Meta: map[string]any{"by": actor.UserID}})
	})
	if err != nil {
		return "", err
	}
	return password, nil
}

// OpenReview asks for a decision whether somebody keeps the roles in the company.
// The key tells reviews of the same person apart, such as 2026-Q4.
func (s *Service) OpenReview(ctx context.Context, actor Actor, userID int64, key string) (reviewID int64, err error) {
	if key = strings.TrimSpace(key); key == "" || len(key) > 100 {
		return 0, ErrInvalid
	}
	err = s.change(ctx, actor, userID, func(tx pgx.Tx, p person) error {
		if !p.Here {
			return ErrNotFound
		}
		err := tx.QueryRow(ctx, `INSERT INTO rbac_access_reviews(company_id,subject_user_id,review_key,opened_by_user_id) VALUES($1,$2,$3,$4)
			ON CONFLICT (company_id,subject_user_id,review_key) DO UPDATE SET review_key=EXCLUDED.review_key RETURNING id`, actor.CompanyID, userID, key, actor.UserID).Scan(&reviewID)
		if err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "access_review.opened", "access_review", reviewID, map[string]any{"user_id": userID, "key": key})
	})
	return reviewID, err
}

// DecideReview lets the person keep the roles, or ends all of them in the company.
// Nobody decides about their own.
func (s *Service) DecideReview(ctx context.Context, actor Actor, reviewID int64, keep bool) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var userID int64
		var status string
		err := tx.QueryRow(ctx, `SELECT subject_user_id,status FROM rbac_access_reviews WHERE id=$1 AND company_id=$2 FOR UPDATE`, reviewID, actor.CompanyID).Scan(&userID, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if userID == actor.UserID {
			return ErrOwn
		}
		if status != "OPEN" {
			return ErrReviewClosed
		}
		decision := "APPROVE"
		if !keep {
			decision = "REVOKE"
			p, err := s.find(ctx, tx, actor, userID, forUpdate)
			if err != nil && !errors.Is(err, ErrNotFound) { // may have left meanwhile
				return err
			}
			if p.Global {
				return ErrGlobalRole
			}
			if err := endAssignments(ctx, tx, `a.user_id=$1 AND a.company_id=$2`, userID, actor.CompanyID); err != nil {
				return err
			}
			if err := s.syncRoles(ctx, tx, &userID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE rbac_access_reviews SET status='COMPLETED',decision=$2,decided_by_user_id=$3,decided_at=NOW(),updated_at=NOW() WHERE id=$1`, reviewID, decision, actor.UserID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "access_review."+strings.ToLower(decision), "access_review", reviewID, map[string]any{"user_id": userID})
	})
}

// RolePermission is one permission on the page of a role.
type RolePermission struct {
	ID                int64
	Name, Description string
	Granted           bool
	Mine              bool // the actor holds it, and may give or take it
}

// Role returns a role and every permission there is.
func (s *Service) Role(ctx context.Context, actor Actor, roleID int64) (name string, permissions []RolePermission, err error) {
	return s.readRole(ctx, s.pool, actor, roleID)
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s *Service) readRole(ctx context.Context, db querier, actor Actor, roleID int64) (name string, permissions []RolePermission, err error) {
	if err := db.QueryRow(ctx, `SELECT name FROM roles WHERE id=$1`, roleID).Scan(&name); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			err = ErrNotFound
		}
		return "", nil, err
	}
	rows, err := db.Query(ctx, `SELECT p.id,p.name,COALESCE(p.description,''),
			EXISTS (SELECT 1 FROM role_permissions g WHERE g.role_id=$4 AND g.permission_id=p.id),
			`+holds+`
		FROM permissions p CROSS JOIN LATERAL (SELECT p.id AS permission_id) rp ORDER BY p.name`, actor.UserID, actor.CompanyID, s.rolesInCompany, roleID)
	if err != nil {
		return "", nil, err
	}
	permissions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[RolePermission])
	return name, permissions, err
}

// SetRole changes what a role allows, in every company. opened are the permissions
// the page showed as granted, granted those it was sent back with.
func (s *Service) SetRole(ctx context.Context, actor Actor, roleID int64, opened, granted []int64) error {
	if !actor.Organization {
		return ErrEveryCompany
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM roles WHERE id=$1 FOR UPDATE`, roleID); err != nil {
			return err
		}
		name, permissions, err := s.readRole(ctx, tx, actor, roleID)
		if err != nil {
			return err
		}
		if s.isGlobal(name) {
			return ErrGlobalRole
		}
		var given, taken []string
		for _, p := range permissions {
			was, want := slices.Contains(opened, p.ID), slices.Contains(granted, p.ID)
			if was == want || p.Granted == want {
				continue
			}
			if p.Granted != was {
				return ErrChanged
			}
			if !p.Mine {
				return ErrMoreRights
			}
			if want {
				given = append(given, p.Name)
				_, err = tx.Exec(ctx, `INSERT INTO role_permissions(role_id,permission_id) VALUES($1,$2) ON CONFLICT DO NOTHING`, roleID, p.ID)
			} else {
				taken = append(taken, p.Name)
				_, err = tx.Exec(ctx, `DELETE FROM role_permissions WHERE role_id=$1 AND permission_id=$2`, roleID, p.ID)
			}
			if err != nil {
				return err
			}
		}
		if len(given)+len(taken) == 0 {
			return nil
		}
		if slices.Contains(taken, shared.PermPermissionsAssign) {
			_, left, err := s.readRole(ctx, tx, actor, roleID)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(left, func(p RolePermission) bool { return p.Name == shared.PermPermissionsAssign && p.Mine }) {
				return ErrLastOfItsKind
			}
		}
		return s.record(ctx, tx, actor, "roles.permissions_changed", "role", roleID, map[string]any{"role": name, "given": given, "taken": taken})
	})
}
