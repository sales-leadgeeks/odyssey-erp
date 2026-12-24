package access

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// Entry is a line of the list of people.
type Entry struct {
	ID          int64
	Email, Name string
	Active      bool
	SecondStep  bool
	Global      bool   // works in every company
	Roles       string // in the company
	LastSignIn  *time.Time
}

// People lists the accounts the actor may see.
func (s *Service) People(ctx context.Context, actor Actor) ([]Entry, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id,u.email,u.name,u.is_active,u.mfa_enabled,`+global("u.id", "$4")+`,
			COALESCE((SELECT STRING_AGG(DISTINCT r.name,', ' ORDER BY r.name) FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id WHERE a.user_id=u.id AND a.company_id=$1 AND `+lasting+`),''),
			(SELECT MAX(created_at) FROM sessions s WHERE s.user_id=u.id)
		FROM users u WHERE `+visible+`
		ORDER BY u.is_active DESC,LOWER(u.name),u.email,u.id`, actor.CompanyID, actor.Organization, actor.companies(), s.globalRoles)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Entry])
}

// Assignment is a role somebody holds in the company.
type Assignment struct {
	ID     int64
	Role   string
	Branch string
	From   time.Time
	Until  *time.Time
	Ended  bool
	RoleID int64
	Kept   string // why the actor cannot end it, if so
}

// Option is a choice in a form.
type Option struct {
	ID   int64
	Name string
}

// Person is the page of somebody.
type Person struct {
	Entry
	Own         bool
	Here        bool
	Refusal     error // why the actor may not change the account, if so
	GiveRefusal error // why the actor may not give a role, if so
	Assignments []Assignment
	Operator    string   // roles that the operator gave, which count besides these; none that would tell of another company
	Roles       []Option // that the actor can give
}

// refusal keeps the reasons why something is not allowed apart from failures.
func refusal(err error) (why, failure error) {
	for _, reason := range []error{ErrOwn, ErrMoreRights, ErrOtherCompany, ErrGlobalRole} {
		if errors.Is(err, reason) {
			return reason, nil
		}
	}
	return nil, err
}

// Person returns the page of an account the actor may see.
func (s *Service) Person(ctx context.Context, actor Actor, userID int64) (Person, error) {
	var page Person
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		p, err := s.find(ctx, tx, actor, userID)
		if err != nil {
			return err
		}
		page.Entry = Entry{ID: p.ID, Email: p.Email, Name: p.Name, Active: p.Active, Global: p.Global}
		page.Own, page.Here = p.ID == actor.UserID, p.Here
		if page.Refusal, err = refusal(s.mayChangeAccount(ctx, tx, actor, p)); err != nil {
			return err
		}
		if page.GiveRefusal, err = refusal(s.mayGive(ctx, tx, actor, p)); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT mfa_enabled,(SELECT MAX(created_at) FROM sessions s WHERE s.user_id=u.id),
				COALESCE((SELECT STRING_AGG(r.name,', ' ORDER BY r.name) FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=u.id AND (NOT ur.from_company OR LOWER(TRIM(r.name))=ANY($3))
					AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.role_id=r.id AND a.company_id<>$2)),'')
			FROM users u WHERE id=$1`, userID, actor.CompanyID, s.globalRoles).Scan(&page.SecondStep, &page.LastSignIn, &page.Operator); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT a.id,r.name,COALESCE(b.name,''),a.valid_from,a.valid_to,NOT `+lasting+`,a.role_id,'' FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id LEFT JOIN branches b ON b.id=a.branch_id
			WHERE a.user_id=$1 AND a.company_id=$2 ORDER BY NOT `+lasting+`,r.name,a.valid_from DESC LIMIT 100`, userID, actor.CompanyID)
		if err != nil {
			return err
		}
		if page.Assignments, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Assignment]); err != nil {
			return err
		}
		for i, assignment := range page.Assignments {
			_, err := s.role(ctx, tx, actor, assignment.RoleID)
			why, err := refusal(err)
			if err != nil {
				return err
			}
			if why != nil {
				page.Assignments[i].Kept = shared.UserSafeMessage(why)
			}
		}
		page.Roles, err = s.rolesToGive(ctx, tx, actor)
		return err
	})
	return page, err
}

func (s *Service) rolesToGive(ctx context.Context, tx pgx.Tx, actor Actor) ([]Option, error) {
	rows, err := tx.Query(ctx, `SELECT id,name FROM roles ORDER BY name,id`)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Option])
	if err != nil {
		return nil, err
	}
	var give []Option
	for _, role := range all {
		switch _, err := s.role(ctx, tx, actor, role.ID); {
		case err == nil:
			give = append(give, role)
		case err != ErrGlobalRole && err != ErrMoreRights:
			return nil, err
		}
	}
	return give, nil
}

// Review is an open question whether somebody keeps the roles in the company.
type Review struct {
	ID       int64
	UserID   int64
	Person   string
	Roles    string
	Key      string
	OpenedBy string
	OpenedAt time.Time
}

// Reviews lists the open reviews of the company.
func (s *Service) Reviews(ctx context.Context, actor Actor) ([]Review, error) {
	rows, err := s.pool.Query(ctx, `SELECT v.id,v.subject_user_id,u.email,
			COALESCE((SELECT STRING_AGG(DISTINCT r.name,', ' ORDER BY r.name) FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id WHERE a.user_id=u.id AND a.company_id=v.company_id AND `+lasting+`),''),
			v.review_key,o.email,v.created_at
		FROM rbac_access_reviews v JOIN users u ON u.id=v.subject_user_id JOIN users o ON o.id=v.opened_by_user_id
		WHERE v.company_id=$1 AND v.status='OPEN' ORDER BY v.created_at,v.id`, actor.CompanyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Review])
}
