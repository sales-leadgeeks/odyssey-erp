// Package access administers people: their accounts, the roles they hold in a
// company, reviews of these roles, and what a role allows.
//
// A database holds companies whose administrators do not trust each other. Two
// rules follow. Nobody gives, takes or takes over more than they hold themselves in
// the same company. And an account, which is the same in every company, is only
// changed by somebody who administers people in all the companies its owner belongs
// to.
//
// All changes wait for each other, and read the rights of the actor afterwards: two
// administrators cannot take the role from each other, and no role is given while
// another change decides what is held.
package access

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"maps"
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
	ErrNoLonger      = errors.New("access: the actor does not hold the permission any more")
	ErrBusy          = errors.New("access: another change takes too long")
	ErrBranch        = errors.New("access: roles for one branch are not supported")
	ErrWayIn         = errors.New("access: the last account that can sign in without the identity provider")
	ErrReviewName    = errors.New("access: a review with this name has been decided")
	ErrDuties        = errors.New("access: conflicts of duties without a reason")
	ErrReviewMoved   = errors.New("access: the roles have changed since the page was opened")
	ErrRoleName      = errors.New("access: a role with this name exists")
)

func init() {
	for err, message := range map[error]string{
		ErrNotFound:      "Tidak ditemukan di perusahaan ini / Not found in this company",
		ErrOwn:           "Akses sendiri diubah oleh administrator lain / Your own access is changed by another administrator",
		ErrMoreRights:    "Orang atau peran ini memiliki hak yang tidak Anda miliki / This person or role has rights that you do not hold",
		ErrOtherCompany:  "Ini juga menyangkut perusahaan yang tidak Anda kelola; hanya administrator semua perusahaan itu, atau operator server, yang dapat mengubahnya / This also concerns a company you do not administer; only an administrator of all of them, or the operator of the server, can change it",
		ErrAlready:       "Orang ini sudah memegang peran itu / This person holds that role already",
		ErrRole:          "Pilih peran yang ada / Choose a role that exists",
		ErrGlobalRole:    "Peran ini berlaku di semua perusahaan dan hanya dikelola oleh operator server / This role works in every company, and only the operator of the server manages it",
		ErrInvalid:       "Periksa kembali isian: ada nilai yang kurang atau tidak dapat dipakai / Check the form: a value is missing or cannot be used",
		ErrEmailTaken:    "Email ini sudah memiliki akun / This email has an account already",
		ErrReviewClosed:  "Tinjauan ini sudah diputuskan / This review has been decided",
		ErrChanged:       "Seseorang telah mengubah peran ini sejak halaman dibuka; periksa lagi / Somebody has changed this role since the page was opened; check it again",
		ErrEveryCompany:  "Peran berlaku di semua perusahaan; hanya administrator organisasi yang dapat mengubahnya / A role is the same in every company; only an administrator of the organization can change it",
		ErrNoLonger:      "Anda tidak lagi memiliki izin untuk ini / You no longer have the permission for this",
		ErrBusy:          "Perubahan lain sedang berjalan; coba lagi sebentar / Another change is under way; try again shortly",
		ErrBranch:        "Peran untuk satu cabang belum didukung / Roles for one branch are not supported yet",
		ErrReviewName:    "Tinjauan dengan nama ini sudah diputuskan; pilih nama lain / A review with this name has been decided; choose another name",
		ErrDuties:        "Dengan peran ini orang itu memegang tugas yang saling mengawasi; berikan alasan / With this role the person holds duties that check each other; give a reason",
		ErrReviewMoved:   "Peran orang ini berubah sejak halaman dibuka; periksa lagi / The roles of this person have changed since the page was opened; look again",
		ErrRoleName:      "Peran dengan nama ini sudah ada / A role with this name exists already",
		ErrWayIn:         "Ini akun terakhir yang dapat masuk bila penyedia identitas tidak menjawab; pilih dulu yang lain di halaman integrasi / This is the last account that can sign in when the identity provider does not answer; choose another first, on the page of the integration",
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

// lasting is the condition that an assignment a counts now or later, and holding the
// condition that m counts now, in the whole company.
const (
	lasting = `(a.valid_to IS NULL OR a.valid_to>clock_timestamp())`
	holding = `(m.branch_id IS NULL AND m.valid_from<=clock_timestamp() AND (m.valid_to IS NULL OR m.valid_to>clock_timestamp()))`
)

// everywhere is the condition that every profile reads permission p from user_roles,
// because it is about the installation: see installationWide in the sweep of the
// routes.
const everywhere = `(p.name LIKE 'roles.%' OR p.name LIKE 'system.%')`

// may is the condition that user $1 has a permission in a company: read there on a
// profile that does so ($3), otherwise through any role. Whether the user works in the
// company at all is another question.
func may(permissionID, company string) string {
	return `CASE WHEN $3::boolean AND NOT EXISTS (SELECT 1 FROM permissions p WHERE p.id=` + permissionID + ` AND ` + everywhere + `)
		THEN EXISTS (SELECT 1 FROM rbac_user_role_assignments m JOIN role_permissions mp ON mp.role_id=m.role_id
			WHERE m.user_id=$1 AND m.company_id=` + company + ` AND ` + holding + ` AND mp.permission_id=` + permissionID + `)
		ELSE EXISTS (SELECT 1 FROM user_roles m JOIN role_permissions mp ON mp.role_id=m.role_id WHERE m.user_id=$1 AND mp.permission_id=` + permissionID + `) END`
}

// begin runs a change after all others, for an actor who still works in the company
// and has the permission.
func (s *Service) begin(ctx context.Context, actor Actor, permission string, do func(tx pgx.Tx) error) error {
	return busy(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := s.enter(ctx, tx, actor, permission); err != nil {
			return err
		}
		before, err := signin.WithoutWayIn(ctx, tx, true)
		if err != nil {
			return err
		}
		if err := do(tx); err != nil {
			return err
		}
		after, err := signin.WithoutWayIn(ctx, tx, true)
		if err == nil && slices.ContainsFunc(after, func(company int64) bool { return !slices.Contains(before, company) }) {
			return ErrWayIn
		}
		return err
	}))
}

func (s *Service) enter(ctx context.Context, tx pgx.Tx, actor Actor, permission string) error {
	if err := lock(ctx, tx); err != nil {
		return err
	}
	var still bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM users WHERE id=$1 AND is_active)
			AND (`+global("$1", "$5")+` OR EXISTS (SELECT 1 FROM rbac_user_role_assignments m WHERE m.user_id=$1 AND m.company_id=$2
				AND (NOT $3 OR m.branch_id IS NULL) AND m.valid_from<=clock_timestamp() AND (m.valid_to IS NULL OR m.valid_to>clock_timestamp())))
			AND COALESCE(BOOL_OR(`+may("q.id", "$2")+`),FALSE)
		FROM permissions q WHERE q.name=$4`, actor.UserID, actor.CompanyID, s.rolesInCompany, permission, s.globalRoles).Scan(&still)
	if err == nil && !still {
		return ErrNoLonger
	}
	return err
}

// RightsToCreate makes the creation of an account wait like every other change, and
// returns the permissions its creator can pass on at that moment.
func (s *Service) RightsToCreate(ctx context.Context, tx pgx.Tx, actorID, companyID int64) ([]string, error) {
	actor := Actor{UserID: actorID, CompanyID: companyID}
	if err := s.enter(ctx, tx, actor, shared.PermUsersEdit); err != nil {
		return nil, busy(err)
	}
	return s.rights(ctx, tx, actor)
}

// lock makes changes of access wait for each other. They are rare, and most of them
// read who holds what in several tables. Whoever waits for ten seconds, here or for a
// person that another module is changing, is asked to try again instead of holding up
// everybody else.
func lock(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SET LOCAL lock_timeout='10s'`); err != nil {
		return err
	}
	return signin.LockAccess(ctx, tx)
}

// busy tells a lock that did not come from other failures.
func busy(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "55P03" {
		return ErrBusy
	}
	return err
}

// person is what decides about an account.
type person struct {
	ID          int64
	Email, Name string
	Active      bool
	Here        bool    // has a role in the company of the actor, now or later
	Works       []int64 // where the person has one
	Belongs     []int64 // where the person has or had a role, a portal or an employment
	Portal      bool    // a customer, a supplier or an employee with a portal
	Global      bool    // holds a role that works in every company
}

// belongs lists the companies of user u. Somebody who has left a company still belongs
// to it: their account opens their payslips there, and may be needed again.
const belongs = `(SELECT a.company_id FROM rbac_user_role_assignments a WHERE a.user_id=u.id
	UNION SELECT m.company_id FROM portal_users m WHERE m.user_id=u.id UNION SELECT e.company_id FROM hr_employees e WHERE e.user_id=u.id)`

// visible is the condition that the actor may see user u: somebody who has a role in
// the active company ($1), or belongs to no other. An administrator of the
// organization ($2) also sees who belongs only to companies in which the actor works
// ($3), or to none yet. Portals have pages of their own.
const visible = `(EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND ` + lasting + `)
	OR NOT EXISTS (SELECT 1 FROM portal_users m WHERE m.user_id=u.id)
		AND (NOT EXISTS (SELECT 1 FROM ` + belongs + ` b WHERE b.company_id<>$1) AND EXISTS (SELECT 1 FROM ` + belongs + ` b)
			OR $2 AND NOT EXISTS (SELECT 1 FROM ` + belongs + ` b WHERE b.company_id<>ALL($3))))`

// find returns an account the actor may see.
func (s *Service) find(ctx context.Context, db querier, actor Actor, userID int64) (person, error) {
	var p person
	err := db.QueryRow(ctx, `SELECT u.id,u.email,u.name,u.is_active,
			ARRAY(SELECT DISTINCT a.company_id FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND `+lasting+` ORDER BY 1),
			ARRAY(SELECT company_id FROM `+belongs+` b ORDER BY 1),
			EXISTS (SELECT 1 FROM portal_users m WHERE m.user_id=u.id),
			`+hasGlobalRole+`$4))
		FROM users u WHERE u.id=$5 AND `+visible, actor.CompanyID, actor.Organization, actor.companies(), s.globalRoles, userID).Scan(&p.ID, &p.Email, &p.Name, &p.Active, &p.Works, &p.Belongs, &p.Portal, &p.Global)
	if errors.Is(err, pgx.ErrNoRows) {
		return p, ErrNotFound
	}
	p.Here = slices.Contains(p.Works, actor.CompanyID)
	return p, err
}

// hasGlobalRole is the condition that user u has a role that works in every company. The parameter with the names of these roles
// and two closing parentheses follow it.
const hasGlobalRole = `EXISTS (SELECT 1 FROM user_roles g JOIN roles r ON r.id=g.role_id WHERE g.user_id=u.id AND LOWER(TRIM(r.name))=ANY(`

// global is the condition that a user holds one of the roles that work in every
// company.
func global(user, roles string) string {
	return `EXISTS (SELECT 1 FROM user_roles g JOIN roles r ON r.id=g.role_id WHERE g.user_id=` + user + ` AND LOWER(TRIM(r.name))=ANY(` + roles + `))`
}

func (a Actor) companies() []int64 { return append([]int64{}, a.Companies...) }

// administers reports whether the actor has a permission in all of the companies.
func (s *Service) administers(ctx context.Context, db querier, actor Actor, permission string, companies []int64) (bool, error) {
	if slices.ContainsFunc(companies, func(id int64) bool { return !slices.Contains(actor.Companies, id) }) {
		return false, nil
	}
	var missing bool
	err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM UNNEST($2::bigint[]) c(id) WHERE NOT EXISTS (SELECT 1 FROM permissions q WHERE q.name=$4 AND `+may("q.id", "c.id")+`))`, actor.UserID, append([]int64{}, companies...), s.rolesInCompany, permission).Scan(&missing)
	return !missing, err
}

// mayChangeAccount refuses changes that reach beyond the companies of the actor, or
// would let the actor act with more rights than their own.
func (s *Service) mayChangeAccount(ctx context.Context, db querier, actor Actor, p person) error {
	if p.ID == actor.UserID {
		return ErrOwn
	}
	all, err := s.administers(ctx, db, actor, shared.PermUsersEdit, p.Belongs)
	if err != nil {
		return err
	}
	if !all {
		return ErrOtherCompany
	}
	more, err := s.holdsMore(ctx, db, actor, p)
	if err == nil && more {
		return ErrMoreRights
	}
	return err
}

// holdsMore reports whether the person has a right that the actor does not have in the
// same place, now or once a role that is already given begins.
func (s *Service) holdsMore(ctx context.Context, db querier, actor Actor, p person) (more bool, err error) {
	err = db.QueryRow(ctx, `SELECT `+global("$4", "$5")+` AND NOT `+global("$1", "$5")+`
		OR EXISTS (SELECT 1 FROM user_roles t JOIN role_permissions rp ON rp.role_id=t.role_id JOIN permissions p ON p.id=rp.permission_id
			WHERE t.user_id=$4 AND (NOT $3 OR `+everywhere+`)
			AND NOT EXISTS (SELECT 1 FROM user_roles m JOIN role_permissions mp ON mp.role_id=m.role_id WHERE m.user_id=$1 AND mp.permission_id=rp.permission_id))
		OR EXISTS (SELECT 1 FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id
			WHERE a.user_id=$4 AND $2::bigint IS NOT NULL AND `+lasting+` AND NOT (`+may("rp.permission_id", "a.company_id")+`))`,
		actor.UserID, actor.CompanyID, s.rolesInCompany, p.ID, s.globalRoles).Scan(&more)
	return more, err
}

// isGlobal reports whether a role works in every company.
func (s *Service) isGlobal(role string) bool {
	return slices.Contains(s.globalRoles, strings.ToLower(strings.TrimSpace(role)))
}

// role returns the name of a role the actor can give and end in the company: one
// whose rights the actor holds there.
func (s *Service) role(ctx context.Context, db querier, actor Actor, roleID int64) (name string, err error) {
	var more bool
	err = db.QueryRow(ctx, `SELECT r.name, EXISTS (SELECT 1 FROM role_permissions rp WHERE rp.role_id=r.id AND NOT (`+may("rp.permission_id", "$2")+`))
		FROM roles r WHERE r.id=$4`, actor.UserID, actor.CompanyID, s.rolesInCompany, roleID).Scan(&name, &more)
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
	return s.rights(ctx, s.pool, actor)
}

func (s *Service) rights(ctx context.Context, db querier, actor Actor) ([]string, error) {
	rows, err := db.Query(ctx, `SELECT q.name FROM permissions q WHERE `+may("q.id", "$2")+` ORDER BY q.name`, actor.UserID, actor.CompanyID, s.rolesInCompany)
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

// recordAccount records what happens to an account in every company that its user works in or is a guest of,
// as it takes effect in all of them.
func (s *Service) recordAccount(ctx context.Context, tx pgx.Tx, actor Actor, action string, userID int64, meta map[string]any) error {
	rows, err := tx.Query(ctx, `SELECT company_id FROM rbac_user_role_assignments WHERE user_id=$1 UNION SELECT company_id FROM portal_users WHERE user_id=$1 AND company_id IS NOT NULL UNION SELECT $2::bigint WHERE $2::bigint>0 ORDER BY 1`, userID, actor.CompanyID)
	if err != nil {
		return err
	}
	companies, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, company := range companies {
		where := map[string]any{"company_id": actor.CompanyID} // the one in which it was done
		maps.Copy(where, meta)
		if err := s.audit.RecordTx(ctx, tx, shared.AuditLog{CompanyID: company, ActorID: actor.UserID, Action: action, Entity: "user", EntityID: strconv.FormatInt(userID, 10), Meta: where}); err != nil {
			return err
		}
	}
	return nil
}

// change changes something about an account the actor may see.
func (s *Service) change(ctx context.Context, actor Actor, permission string, userID int64, do func(tx pgx.Tx, p person) error) error {
	return s.begin(ctx, actor, permission, func(tx pgx.Tx) error {
		// As strong as a new email needs it: to ask for more later could deadlock.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id=$1 FOR UPDATE`, userID); err != nil {
			return err
		}
		p, err := s.find(ctx, tx, actor, userID)
		if err != nil {
			return err
		}
		return do(tx, p)
	})
}

// NewRole is a role given to somebody in the company of the actor.
type NewRole struct {
	RoleID   int64
	BranchID *int64     // refused: no profile limits rights to a branch yet
	From     *time.Time // now when nil
	Until    *time.Time
	Reason   string // why the person may hold duties that check each other, if the role makes them
}

// mayGive refuses to give a role to somebody. On a profile that reads the roles of a
// person together, a role given here also counts in the other companies the person
// works in, and somebody who is new here brings along all the rights they have.
func (s *Service) mayGive(ctx context.Context, db querier, actor Actor, p person) error {
	if p.ID == actor.UserID {
		return ErrOwn
	}
	if s.rolesInCompany {
		return nil
	}
	all, err := s.administers(ctx, db, actor, shared.PermPermissionsAssign, p.Works)
	if err != nil {
		return err
	}
	if !all {
		return ErrOtherCompany
	}
	if p.Here {
		return nil
	}
	more, err := s.holdsMore(ctx, db, actor, p)
	if err == nil && more {
		return ErrMoreRights
	}
	return err
}

// GiveRole gives a role in the company, for a time or for good.
func (s *Service) GiveRole(ctx context.Context, actor Actor, userID int64, in NewRole) (assignmentID int64, err error) {
	if in.BranchID != nil {
		return 0, ErrBranch
	}
	err = s.change(ctx, actor, shared.PermPermissionsAssign, userID, func(tx pgx.Tx, p person) error {
		if err := s.mayGive(ctx, tx, actor, p); err != nil {
			return err
		}
		name, err := s.role(ctx, tx, actor, in.RoleID)
		if err != nil {
			return err
		}
		var now time.Time
		var held bool
		if err := tx.QueryRow(ctx, `SELECT clock_timestamp(), EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id=$2 AND a.role_id=$3 AND a.branch_id IS NULL AND `+lasting+`)`, userID, actor.CompanyID, in.RoleID).Scan(&now, &held); err != nil {
			return err
		}
		if held {
			return ErrAlready
		}
		from := now
		if in.From != nil {
			from = *in.From
		}
		if in.Until != nil && (!in.Until.After(from) || !in.Until.After(now)) {
			return ErrInvalid
		}
		later := from.After(now)
		if err := s.giveDuties(ctx, tx, actor, userID, in.Reason, func() error {
			return tx.QueryRow(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,valid_from,valid_to,pending) VALUES($1,$2,$3,$4,$5,$6) RETURNING id`, actor.CompanyID, userID, in.RoleID, from, in.Until, later).Scan(&assignmentID)
		}); err != nil {
			return err
		}
		if !later {
			if _, err := tx.Exec(ctx, `INSERT INTO user_roles(user_id,role_id,from_company) VALUES($1,$2,TRUE) ON CONFLICT DO NOTHING`, userID, in.RoleID); err != nil {
				return err
			}
		}
		return s.record(ctx, tx, actor, "users.role_given", "user", userID, map[string]any{"role": name, "assignment_id": assignmentID, "from": from, "until": in.Until})
	})
	return assignmentID, err
}

// EndRole takes a role away in the company of the actor.
func (s *Service) EndRole(ctx context.Context, actor Actor, assignmentID int64) error {
	return s.begin(ctx, actor, shared.PermPermissionsAssign, func(tx pgx.Tx) error {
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
		name, err := s.role(ctx, tx, actor, roleID)
		if err != nil {
			return err
		}
		if err := s.end(ctx, tx, userID, []int64{assignmentID}); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "users.role_ended", "user", userID, map[string]any{"role": name, "assignment_id": assignmentID})
	})
}

// end ends assignments of somebody that have begun and removes those that have not.
func (s *Service) end(ctx context.Context, tx pgx.Tx, userID int64, assignments []int64) error {
	if _, err := tx.Exec(ctx, `DELETE FROM rbac_user_role_assignments WHERE id=ANY($1) AND valid_from>=clock_timestamp()`, assignments); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE rbac_user_role_assignments SET valid_to=clock_timestamp(),pending=FALSE WHERE id=ANY($1)`, assignments); err != nil {
		return err
	}
	return s.syncRoles(ctx, tx, &userID)
}

// syncRoles makes user_roles, from which some profiles read all permissions, follow
// the roles held in companies: one that was given ahead of time is added when it
// begins, and one that is held in no company any more is taken out. Rows without the
// mark from_company, and roles that work in every company, are the operator's and stay,
// and what somebody took out by hand does not come back. userID nil means everybody.
func (s *Service) syncRoles(ctx context.Context, tx pgx.Tx, userID *int64) error {
	if err := s.syncGlobal(ctx, tx, userID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `WITH begun AS (UPDATE rbac_user_role_assignments a SET pending=FALSE WHERE pending AND a.valid_from<=clock_timestamp() AND ($1::bigint IS NULL OR a.user_id=$1) RETURNING a.user_id,a.role_id,`+lasting+` AS lasts)
		INSERT INTO user_roles(user_id,role_id,from_company) SELECT DISTINCT user_id,role_id,TRUE FROM begun WHERE lasts ON CONFLICT DO NOTHING`, userID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `DELETE FROM user_roles ur WHERE ur.from_company AND ($1::bigint IS NULL OR ur.user_id=$1)
		AND NOT EXISTS (SELECT 1 FROM roles r WHERE r.id=ur.role_id AND LOWER(TRIM(r.name))=ANY($2))
		AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=ur.user_id AND a.role_id=ur.role_id AND a.valid_from<=clock_timestamp() AND `+lasting+`)`, userID, s.globalRoles)
	return err
}

// syncGlobal writes a role that works in every company down for each of them, where rights are read in the active
// company, and takes it away again when the operator has: from the person, or from the list of such roles.
func (s *Service) syncGlobal(ctx context.Context, tx pgx.Tx, userID *int64) error {
	names := s.globalRoles
	if !s.rolesInCompany || names == nil {
		names = []string{}
	}
	if _, err := tx.Exec(ctx, `DELETE FROM rbac_user_role_assignments a WHERE a.from_global AND ($1::bigint IS NULL OR a.user_id=$1)
		AND NOT EXISTS (SELECT 1 FROM user_roles ur JOIN roles r ON r.id=ur.role_id AND LOWER(TRIM(r.name))=ANY($2) WHERE ur.user_id=a.user_id AND ur.role_id=a.role_id)`, userID, names); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,from_global) SELECT c.id,ur.user_id,ur.role_id,TRUE FROM user_roles ur JOIN roles r ON r.id=ur.role_id AND LOWER(TRIM(r.name))=ANY($2) CROSS JOIN companies c
		WHERE ($1::bigint IS NULL OR ur.user_id=$1) AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments m WHERE m.company_id=c.id AND m.user_id=ur.user_id AND m.role_id=ur.role_id AND `+holding+`)`, userID, names)
	return err
}

// SyncRoles applies the roles whose time has begun or is over.
func (s *Service) SyncRoles(ctx context.Context) error {
	return busy(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := lock(ctx, tx); err != nil {
			return err
		}
		return s.syncRoles(ctx, tx, nil)
	}))
}

// Rename changes name and email of an account.
func (s *Service) Rename(ctx context.Context, actor Actor, userID int64, name, email string) error {
	name, email = strings.TrimSpace(name), strings.TrimSpace(email)
	if addr, err := mail.ParseAddress(email); name == "" || len(name) > 200 || len(email) > 254 || err != nil || addr.Address != email {
		return ErrInvalid
	}
	return s.change(ctx, actor, shared.PermUsersEdit, userID, func(tx pgx.Tx, p person) error {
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
		return s.recordAccount(ctx, tx, actor, "users.renamed", userID, map[string]any{"email_changed": email != p.Email})
	})
}

// SetActive closes an account, which ends its sessions, or opens it again.
func (s *Service) SetActive(ctx context.Context, actor Actor, userID int64, active bool) error {
	return s.change(ctx, actor, shared.PermUsersEdit, userID, func(tx pgx.Tx, p person) error {
		if err := s.mayChangeAccount(ctx, tx, actor, p); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET is_active=$2,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1 AND is_active<>$2`, userID, active); err != nil {
			return err
		}
		return s.recordAccount(ctx, tx, actor, map[bool]string{true: "users.reopened", false: "users.closed"}[active], userID, nil)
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
	err = s.change(ctx, actor, shared.PermUsersEdit, userID, func(tx pgx.Tx, p person) error {
		if err := s.mayChangeAccount(ctx, tx, actor, p); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE users SET password_hash=$2,password_change_required=TRUE,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1`, userID, string(hash)); err != nil {
			return err
		}
		if err := s.recordAccount(ctx, tx, actor, "users.password_reset", userID, nil); err != nil {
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
	err = s.change(ctx, actor, shared.PermPermissionsReview, userID, func(tx pgx.Tx, p person) error {
		if !p.Here {
			return ErrNotFound
		}
		var status string
		err := tx.QueryRow(ctx, `SELECT id,status FROM rbac_access_reviews WHERE company_id=$1 AND subject_user_id=$2 AND review_key=$3`, actor.CompanyID, userID, key).Scan(&reviewID, &status)
		if err == nil && status != "OPEN" {
			return ErrReviewName
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO rbac_access_reviews(company_id,subject_user_id,review_key,opened_by_user_id) VALUES($1,$2,$3,$4) RETURNING id`, actor.CompanyID, userID, key, actor.UserID).Scan(&reviewID); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "access_review.opened", "access_review", reviewID, map[string]any{"user_id": userID, "key": key})
	})
	return reviewID, err
}

// OpenReviews asks about everybody who has a role in the company, now or later, and returns for how many it is new.
// The page leaves out the actor's own, which somebody else opens or decides.
func (s *Service) OpenReviews(ctx context.Context, actor Actor, key string) (opened int64, err error) {
	if key = strings.TrimSpace(key); key == "" || len(key) > 100 {
		return 0, ErrInvalid
	}
	err = s.begin(ctx, actor, shared.PermPermissionsReview, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, `INSERT INTO rbac_access_reviews(company_id,subject_user_id,review_key,opened_by_user_id)
			SELECT DISTINCT a.company_id,a.user_id,$2,$3::bigint FROM rbac_user_role_assignments a JOIN users u ON u.id=a.user_id WHERE a.company_id=$1 AND u.is_active AND `+lasting+`
			ON CONFLICT (company_id,subject_user_id,review_key) DO NOTHING`, actor.CompanyID, key, actor.UserID)
		if err != nil {
			return err
		}
		if opened = done.RowsAffected(); opened == 0 {
			return nil
		}
		return s.record(ctx, tx, actor, "access_review.opened_for_all", "company", actor.CompanyID, map[string]any{"key": key, "people": opened})
	})
	return opened, err
}

// DecideReview lets the person keep the roles, or ends all of them in the company,
// which takes the rights to end each of them. Nobody decides about their own.
// seen is Review.Seen as the page showed it, so that nobody confirms roles that they have not looked at; a program that
// shows nothing leaves it empty.
func (s *Service) DecideReview(ctx context.Context, actor Actor, reviewID int64, keep bool, seen string) error {
	return s.begin(ctx, actor, shared.PermPermissionsReview, func(tx pgx.Tx) error {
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
		about, err := records(ctx, tx, actor.CompanyID, reviewID, "", 1)
		if err != nil {
			return err
		}
		if seen != "" && seen != about[0].Seen() {
			return ErrReviewMoved
		}
		if err := tx.QueryRow(ctx, `SELECT email FROM users WHERE id=$1`, actor.UserID).Scan(&about[0].DecidedBy); err != nil {
			return err
		}
		record, err := json.Marshal(about[0])
		if err != nil {
			return err
		}
		decision := "APPROVE"
		if !keep {
			decision = "REVOKE"
			rows, err := tx.Query(ctx, `SELECT a.id,a.role_id FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id=$2 AND `+lasting, userID, actor.CompanyID)
			if err != nil {
				return err
			}
			held, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ ID, RoleID int64 }])
			if err != nil {
				return err
			}
			var assignments []int64
			for _, assignment := range held {
				if _, err := s.role(ctx, tx, actor, assignment.RoleID); err != nil {
					return err
				}
				assignments = append(assignments, assignment.ID)
			}
			if err := s.end(ctx, tx, userID, assignments); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE rbac_access_reviews SET status='COMPLETED',decision=$2,decided_by_user_id=$3,decided_at=NOW(),updated_at=NOW(),record=$4 WHERE id=$1`, reviewID, decision, actor.UserID, record); err != nil {
			return err
		}
		return s.record(ctx, tx, actor, "access_review."+strings.ToLower(decision), "access_review", reviewID, map[string]any{"user_id": userID})
	})
}

// Departure is what became of an account when its owner left a company.
type Departure struct {
	Closed bool
	// Ended are the roles held in the company that the operator of the server had also
	// given for the installation, and Remaining those that they gave without the
	// company, which still count for an account that stays open.
	Ended, Remaining []string
}

// Leave ends what somebody holds in a company because their employment there has
// ended, in the transaction of the offboarding. The account is closed unless its owner
// has a role, a portal or an employment in another company now or later; it then stays
// with those who administer that company. Unlike a role that an administrator ends,
// this does not depend on the rights that the leaver has: whoever may complete an
// offboarding may complete that of an administrator.
func (s *Service) Leave(ctx context.Context, tx pgx.Tx, companyID, userID, actorID int64) (left Departure, err error) {
	if userID == actorID {
		return left, ErrOwn
	}
	actor := Actor{UserID: actorID, CompanyID: companyID}
	if err := s.enter(ctx, tx, actor, shared.PermHRChecklistAdmin); err != nil {
		return left, busy(err)
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id=$1 FOR UPDATE`, userID); err != nil {
		return left, busy(err)
	}
	// A statement of its own, which sees what whoever held the lock has written.
	var elsewhere, operator bool
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id<>$2 AND `+lasting+`)
			OR EXISTS (SELECT 1 FROM portal_users m WHERE m.user_id=u.id AND m.company_id<>$2 AND m.active)
			OR EXISTS (SELECT 1 FROM hr_employees e WHERE e.user_id=u.id AND e.company_id<>$2 AND e.status='ACTIVE'),
		`+hasGlobalRole+`$3)) FROM users u WHERE id=$1`, userID, companyID, s.globalRoles).Scan(&elsewhere, &operator)
	if err != nil {
		return left, err
	}
	if operator {
		return left, ErrGlobalRole
	}
	rows, err := tx.Query(ctx, `SELECT a.id FROM rbac_user_role_assignments a WHERE a.user_id=$1 AND a.company_id=$2 AND `+lasting, userID, companyID)
	if err != nil {
		return left, err
	}
	held, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return left, err
	}
	// What the operator wrote in both tables ends in both, unless it is held elsewhere.
	rows, err = tx.Query(ctx, `UPDATE user_roles ur SET from_company=TRUE FROM roles r WHERE r.id=ur.role_id AND ur.user_id=$1 AND NOT ur.from_company
		AND EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.id=ANY($2) AND a.role_id=ur.role_id)
		AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=ur.user_id AND a.role_id=ur.role_id AND a.company_id<>$3 AND `+lasting+`) RETURNING r.name`, userID, held, companyID)
	if err != nil {
		return left, err
	}
	if left.Ended, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return left, err
	}
	if err := s.end(ctx, tx, userID, held); err != nil {
		return left, err
	}
	if _, err := tx.Exec(ctx, `UPDATE portal_users SET active=FALSE WHERE user_id=$1 AND company_id=$2 AND portal_type='EMPLOYEE'`, userID, companyID); err != nil {
		return left, err
	}
	if left.Closed = !elsewhere; left.Closed {
		if _, err := tx.Exec(ctx, `UPDATE users SET is_active=FALSE,session_epoch=session_epoch+1,updated_at=NOW() WHERE id=$1`, userID); err != nil {
			return left, err
		}
	} else {
		// Without those that were ever given in another company, of which HR knows nothing.
		rows, err := tx.Query(ctx, `SELECT r.name FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=$1
			AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=ur.user_id AND a.role_id=ur.role_id AND a.company_id<>$2) ORDER BY 1`, userID, companyID)
		if err != nil {
			return left, err
		}
		if left.Remaining, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return left, err
		}
	}
	return left, s.record(ctx, tx, actor, "users.left", "user", userID, map[string]any{"roles_ended": len(held), "account_closed": left.Closed, "roles_of_the_operator_ended": left.Ended, "roles_of_the_operator": left.Remaining})
}

// RolePermission is one permission on the page of a role.
type RolePermission struct {
	ID                int64
	Name, Description string
	Granted           bool
	Mine              bool // the actor holds it, and may give or take it
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

// RolePage is what a role allows, and why the actor may not change it, if so.
type RolePage struct {
	Name        string
	Permissions []RolePermission
	Refusal     error
	held        []int64 // the companies in which somebody has it
}

// Role returns a role and every permission there is.
func (s *Service) Role(ctx context.Context, actor Actor, roleID int64) (RolePage, error) {
	return s.readRole(ctx, s.pool, actor, roleID)
}

// readRole reads a role. Because it is the same in every company, a permission of it
// is the actor's to give or take only if the actor holds it wherever somebody has the
// role, and the role is only changed by who gives roles in all of these companies. A role
// in user_roles counts wherever its holder works, except that a profile which reads
// roles in a company reads only there what an administrator gave.
func (s *Service) readRole(ctx context.Context, db querier, actor Actor, roleID int64) (page RolePage, err error) {
	var held []int64
	err = db.QueryRow(ctx, `SELECT name,ARRAY(SELECT a.company_id FROM rbac_user_role_assignments a WHERE a.role_id=r.id AND `+lasting+`
			UNION SELECT a.company_id FROM user_roles ur JOIN rbac_user_role_assignments a ON a.user_id=ur.user_id WHERE ur.role_id=r.id AND NOT ($2 AND ur.from_company) AND `+lasting+`) FROM roles r WHERE id=$1`, roleID, s.rolesInCompany).Scan(&page.Name, &held)
	if errors.Is(err, pgx.ErrNoRows) {
		return page, ErrNotFound
	}
	if err != nil {
		return page, err
	}
	page.held = held
	all, err := s.administers(ctx, db, actor, shared.PermPermissionsAssign, held)
	if err != nil {
		return page, err
	}
	switch {
	case !actor.Organization:
		page.Refusal = ErrEveryCompany
	case s.isGlobal(page.Name):
		page.Refusal = ErrGlobalRole
	case !all:
		page.Refusal = ErrOtherCompany
	}
	rows, err := db.Query(ctx, `SELECT q.id,q.name,COALESCE(q.description,''),
			EXISTS (SELECT 1 FROM role_permissions g WHERE g.role_id=$4 AND g.permission_id=q.id),
			NOT EXISTS (SELECT 1 FROM UNNEST($2::bigint[]) c(id) WHERE NOT (`+may("q.id", "c.id")+`))
		FROM permissions q ORDER BY q.name`, actor.UserID, append(held, actor.CompanyID), s.rolesInCompany, roleID)
	if err != nil {
		return page, err
	}
	page.Permissions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[RolePermission])
	return page, err
}

// SetRole changes what a role allows, in every company. opened are the permissions
// the page showed as granted, granted those it was sent back with.
func (s *Service) SetRole(ctx context.Context, actor Actor, roleID int64, opened, granted []int64) error {
	return s.begin(ctx, actor, shared.PermPermissionsAssign, func(tx pgx.Tx) error {
		page, err := s.readRole(ctx, tx, actor, roleID)
		if err != nil {
			return err
		}
		if page.Refusal != nil {
			return page.Refusal
		}
		var given, taken []string
		for _, p := range page.Permissions {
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
			still, err := s.administers(ctx, tx, actor, shared.PermPermissionsAssign, []int64{actor.CompanyID})
			if err != nil {
				return err
			}
			if !still {
				return ErrLastOfItsKind
			}
		}
		if len(taken) > 0 {
			if err := forgetReasons(ctx, tx, page.held); err != nil {
				return err
			}
		}
		return s.audit.RecordTx(ctx, tx, shared.AuditLog{CompanyID: shared.NoCompany, ActorID: actor.UserID, Action: "roles.permissions_changed", Entity: "role", EntityID: strconv.FormatInt(roleID, 10),
			Meta: map[string]any{"role": page.Name, "given": given, "taken": taken}})
	})
}
