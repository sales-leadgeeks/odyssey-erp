package access

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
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

// People lists the accounts that find returns, without the portals.
func (s *Service) People(ctx context.Context, actor Actor) ([]Entry, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.id,u.email,u.name,u.is_active,u.mfa_enabled,`+global("u.id", "$3")+`,
			COALESCE((SELECT STRING_AGG(DISTINCT r.name,', ' ORDER BY r.name) FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id WHERE a.user_id=u.id AND a.company_id=$1 AND `+lasting+`),''),
			(SELECT MAX(created_at) FROM sessions s WHERE s.user_id=u.id)
		FROM users u
		WHERE EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id=$1 AND `+lasting+`)
		   OR $2 AND NOT EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=u.id AND a.company_id<>ALL($4) AND `+lasting+`) AND NOT EXISTS (SELECT 1 FROM portal_users m WHERE m.user_id=u.id)
		ORDER BY u.is_active DESC,LOWER(u.name),u.email,u.id`, actor.CompanyID, actor.Organization, s.globalRoles, append([]int64{}, actor.Companies...))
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
	Refusal     error // why the actor may not change the account, if so
	Assignments []Assignment
	Roles       []Option // that the actor can give
	Branches    []Option
}

// Person returns the page of an account the actor may see.
func (s *Service) Person(ctx context.Context, actor Actor, userID int64) (Person, error) {
	var page Person
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		p, err := s.find(ctx, tx, actor, userID, "")
		if err != nil {
			return err
		}
		page.Entry = Entry{ID: p.ID, Email: p.Email, Name: p.Name, Active: p.Active, Global: p.Global}
		page.Own = p.ID == actor.UserID
		if page.Refusal = s.mayChangeAccount(ctx, tx, actor, p); page.Refusal != nil && !refusal(page.Refusal) {
			return page.Refusal
		}
		if err := tx.QueryRow(ctx, `SELECT mfa_enabled,(SELECT MAX(created_at) FROM sessions s WHERE s.user_id=u.id) FROM users u WHERE id=$1`, userID).Scan(&page.SecondStep, &page.LastSignIn); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT a.id,r.name,COALESCE(b.name,''),a.valid_from,a.valid_to,NOT `+lasting+` FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id LEFT JOIN branches b ON b.id=a.branch_id
			WHERE a.user_id=$1 AND a.company_id=$2 ORDER BY NOT `+lasting+`,r.name,a.valid_from DESC LIMIT 100`, userID, actor.CompanyID)
		if err != nil {
			return err
		}
		if page.Assignments, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Assignment]); err != nil {
			return err
		}
		if page.Roles, err = s.rolesToGive(ctx, tx, actor); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `SELECT id,name FROM branches WHERE company_id=$1 ORDER BY name,id`, actor.CompanyID)
		if err != nil {
			return err
		}
		page.Branches, err = pgx.CollectRows(rows, pgx.RowToStructByPos[Option])
		return err
	})
	return page, err
}

func refusal(err error) bool { return err == ErrOwn || err == ErrMoreRights || err == ErrOtherCompany }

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
