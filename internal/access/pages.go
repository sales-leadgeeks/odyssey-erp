package access

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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

// Review is the question whether somebody keeps the roles in the company, and what was decided.
type Review struct {
	ID         int64
	UserID     int64
	Key        string
	Person     string // email
	Name       string
	Active     bool
	SecondStep bool
	LastSignIn *time.Time
	Roles      string // held now, or when it was decided
	Combined   string // conflicts of duties, with the reasons for them, now or then
	Open       bool
	Kept       bool
	OpenedBy   string
	OpenedAt   time.Time
	DecidedBy  string
	DecidedAt  *time.Time
	Rights     string // a digest of what the roles allow
}

// Seen changes when the roles, what they allow, or the pairs do.
func (r Review) Seen() string {
	return shared.Digest(strings.Join([]string{r.Roles, r.Combined, r.Rights}, "\x00"))[:32]
}

// records reads the reviews of a company: one, those of a name, or with neither all, up to most if that is not 0. What has
// been decided is as it was then: people change their names, and work elsewhere. Reviews of earlier releases kept no more
// than the decision. Whoever has no role here any more is a number, also while a review is open: their name, their email and
// when they sign in are a matter of where they work now.
func records(ctx context.Context, db querier, companyID, reviewID int64, key string, most int) ([]Review, error) {
	rows, err := db.Query(ctx, `SELECT v.id,v.subject_user_id,v.review_key,CASE WHEN h.here THEN u.email ELSE 'user '||u.id END,CASE WHEN h.here THEN u.name ELSE '' END,
			u.is_active AND h.now,u.mfa_enabled AND h.now,CASE WHEN h.now THEN (SELECT MAX(created_at) FROM sessions s WHERE s.user_id=u.id) END,
			CASE WHEN v.status='OPEN' THEN COALESCE((SELECT STRING_AGG(DISTINCT r.name,', ' ORDER BY r.name) FROM rbac_user_role_assignments a JOIN roles r ON r.id=a.role_id WHERE a.user_id=u.id AND a.company_id=v.company_id AND `+lasting+`),'') ELSE '' END,
			'',v.status='OPEN',COALESCE(v.decision='APPROVE',FALSE),CASE WHEN `+hereStill("v.opened_by_user_id")+` THEN o.email ELSE 'user '||o.id END,v.created_at,COALESCE(CASE WHEN `+hereStill("v.decided_by_user_id")+` THEN d.email ELSE 'user '||d.id END,''),v.decided_at,
			CASE WHEN h.now THEN COALESCE((SELECT MD5(STRING_AGG(DISTINCT a.role_id||':'||rp.permission_id,',' ORDER BY a.role_id||':'||rp.permission_id)) FROM rbac_user_role_assignments a JOIN role_permissions rp ON rp.role_id=a.role_id WHERE a.user_id=u.id AND a.company_id=v.company_id AND `+lasting+`),'') ELSE '' END,v.record
		FROM rbac_access_reviews v JOIN users u ON u.id=v.subject_user_id JOIN users o ON o.id=v.opened_by_user_id LEFT JOIN users d ON d.id=v.decided_by_user_id
			CROSS JOIN LATERAL (SELECT x.here,x.here AND v.status='OPEN' AS now FROM (SELECT `+hereStill("v.subject_user_id")+` AS here) x) h
		WHERE v.company_id=$1 AND ($2::bigint=0 OR v.id=$2) AND ($3::text='' OR v.review_key=$3)
		ORDER BY v.status DESC,v.decided_at DESC,v.created_at,LOWER(u.name),u.email,v.id LIMIT NULLIF($4::int,0)`, companyID, reviewID, key, most)
	if err != nil {
		return nil, err
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		Review
		Record []byte
	}])
	if err != nil {
		return nil, err
	}
	all := make([]Review, len(found))
	for i, f := range found {
		all[i] = f.Review
		if f.Record != nil {
			if err := json.Unmarshal(f.Record, &all[i]); err != nil {
				return nil, err
			}
			all[i].Open, all[i].Kept, all[i].DecidedAt = false, f.Kept, f.DecidedAt
		}
	}
	var only int64
	if reviewID > 0 && len(all) == 1 {
		only = all[0].UserID
	}
	pairs, err := combinations(ctx, db, companyID, only)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if !all[i].Open {
			continue
		}
		var lines []string
		for _, c := range pairs {
			if c.UserID == all[i].UserID {
				_, text, _ := strings.Cut(c.Conflict.Text, " / ")
				if c.AcceptedAt != nil {
					text += " (" + c.By + ": " + c.Reason + ")"
				}
				lines = append(lines, text)
			}
		}
		all[i].Combined = strings.Join(lines, "; ")
	}
	return all, nil
}

// hereStill is the condition that somebody has a role in the company of review v.
func hereStill(user string) string {
	return `EXISTS (SELECT 1 FROM rbac_user_role_assignments a WHERE a.user_id=` + user + ` AND a.company_id=v.company_id AND ` + lasting + `)`
}

// Reviews lists the reviews of the company, the open ones first: all of one name, or without one up to most of all.
func (s *Service) Reviews(ctx context.Context, actor Actor, key string, most int) ([]Review, error) {
	return records(ctx, s.pool, actor.CompanyID, 0, strings.TrimSpace(key), most)
}
