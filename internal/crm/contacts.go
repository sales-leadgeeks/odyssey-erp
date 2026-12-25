package crm

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// worksHere refuses an owner who does not work in a company. Whoever does the work themselves is asked for
// their permission elsewhere.
func worksHere(ctx context.Context, q rowQuerier, companyID, owner, actor int64) error {
	if owner == actor {
		return nil
	}
	var works bool
	if err := q.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM rbac_user_role_assignments a JOIN users u ON u.id=a.user_id AND u.is_active WHERE a.user_id=$2 AND a.company_id=$1 AND a.valid_from<=NOW() AND (a.valid_to IS NULL OR a.valid_to>NOW()))`, companyID, owner).Scan(&works); err != nil {
		return err
	}
	if !works {
		return ErrOwner
	}
	return nil
}

// ChangeLead implements Store.
func (r *Repository) ChangeLead(ctx context.Context, scope Scope, id int64, c LeadChange) error {
	return r.changed(ctx, scope, "LEAD", id, "CHANGED", nil, ErrNotNew, `UPDATE crm_leads SET source=$5,name=$6,organization=$7,email=$8,phone=$9,notes=$10,updated_at=NOW() WHERE id=$1 AND company_id=$2 AND ($3 OR owner_id=$4) AND status='NEW'`, c.Source, c.Name, c.Organization, c.Email, c.Phone, c.Notes)
}

// SetLeadStatus implements Store.
func (r *Repository) SetLeadStatus(ctx context.Context, scope Scope, id int64, from, to, reason string) error {
	event := to
	if to == "NEW" {
		event = "REOPENED"
	}
	return r.changed(ctx, scope, "LEAD", id, event, map[string]any{"reason": reason}, ErrNotNew, `UPDATE crm_leads SET status=$6,updated_at=NOW() WHERE id=$1 AND company_id=$2 AND ($3 OR owner_id=$4) AND status=$5`, from, to)
}

// ChangeOpportunity implements Store.
func (r *Repository) ChangeOpportunity(ctx context.Context, scope Scope, id int64, c OpportunityChange) error {
	return r.changed(ctx, scope, "OPPORTUNITY", id, "CHANGED", map[string]any{"expected_value": c.ExpectedValue}, ErrInvalidStage, `UPDATE crm_opportunities SET name=$5,expected_value=$6,close_date=$7,updated_at=NOW() WHERE id=$1 AND company_id=$2 AND ($3 OR owner_id=$4) AND status='OPEN'`, c.Name, c.ExpectedValue, c.CloseDate)
}

// changed runs an update of one record that its owner may see, and adds it to the history. Nothing to
// update is the error none.
func (r *Repository) changed(ctx context.Context, scope Scope, entity string, id int64, event string, details map[string]any, none error, update string, args ...any) error {
	if details == nil {
		details = map[string]any{}
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, update, append([]any{id, scope.CompanyID, scope.ViewAll, scope.UserID}, args...)...)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return none
		}
		_, err = tx.Exec(ctx, `INSERT INTO crm_events(company_id,entity_type,entity_id,event_type,actor_id,details) VALUES($1,$2,$3,$4,$5,$6)`, scope.CompanyID, entity, id, event, scope.UserID, details)
		return err
	})
}

// Whoever does not see everything sees the people they entered and those of their own records.
const (
	contactColumns  = `c.id,c.company_id,c.customer_id,c.lead_id,c.name,c.email,c.phone,c.title,COALESCE((SELECT k.name FROM customers k WHERE k.id=c.customer_id),''),c.created_at`
	visibleContacts = ` FROM crm_contacts c WHERE c.company_id=$1 AND ($2 OR c.created_by=$3 OR EXISTS (SELECT 1 FROM crm_opportunities o WHERE o.contact_id=c.id AND o.owner_id=$3) OR EXISTS (SELECT 1 FROM crm_leads l WHERE l.converted_contact_id=c.id AND l.owner_id=$3))`
)

// Contacts implements Store.
func (r *Repository) Contacts(ctx context.Context, scope Scope, search string, limit, offset int) ([]Contact, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+contactColumns+visibleContacts+` AND ($4='' OR STRPOS(LOWER(c.name||' '||c.email||' '||c.phone||' '||COALESCE((SELECT k.name FROM customers k WHERE k.id=c.customer_id),'')),LOWER($4))>0) ORDER BY LOWER(c.name),c.id LIMIT $5 OFFSET $6`, scope.CompanyID, scope.ViewAll, scope.UserID, search, limit, offset)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanContact)
}

func scanContact(row pgx.CollectableRow) (Contact, error) {
	var c Contact
	err := row.Scan(&c.ID, &c.CompanyID, &c.CustomerID, &c.LeadID, &c.Name, &c.Email, &c.Phone, &c.Title, &c.Customer, &c.CreatedAt)
	return c, err
}

// Contact implements Store.
func (r *Repository) Contact(ctx context.Context, scope Scope, id int64) (Contact, []Opportunity, error) {
	rows, err := r.pool.Query(ctx, `SELECT `+contactColumns+visibleContacts+` AND c.id=$4`, scope.CompanyID, scope.ViewAll, scope.UserID, id)
	if err != nil {
		return Contact{}, nil, err
	}
	contact, err := pgx.CollectExactlyOneRow(rows, scanContact)
	if errors.Is(err, pgx.ErrNoRows) {
		return contact, nil, ErrNotFound
	}
	if err != nil {
		return contact, nil, err
	}
	rows, err = r.pool.Query(ctx, `SELECT `+opportunityColumns+ofOpportunities+`WHERE o.company_id=$1 AND ($2 OR o.owner_id=$3) AND o.contact_id=$4 ORDER BY o.created_at DESC,o.id DESC LIMIT 200`, scope.CompanyID, scope.ViewAll, scope.UserID, id)
	if err != nil {
		return contact, nil, err
	}
	opportunities, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Opportunity, error) {
		var x Opportunity
		err := scanOpportunity(row, &x)
		return x, err
	})
	return contact, opportunities, err
}

// SaveContact implements Store.
func (r *Repository) SaveContact(ctx context.Context, scope Scope, c Contact) (int64, error) {
	if c.ID != 0 {
		if _, _, err := r.Contact(ctx, scope, c.ID); err != nil {
			return 0, err
		}
		tag, err := r.pool.Exec(ctx, `UPDATE crm_contacts SET name=$3,email=$4,phone=$5,title=$6,customer_id=(SELECT id FROM customers WHERE id=$7 AND company_id=$2),updated_at=NOW() WHERE id=$1 AND company_id=$2`, c.ID, scope.CompanyID, c.Name, c.Email, c.Phone, c.Title, c.CustomerID)
		if err == nil && tag.RowsAffected() != 1 {
			err = ErrNotFound
		}
		return c.ID, duplicateContact(err)
	}
	err := r.pool.QueryRow(ctx, `INSERT INTO crm_contacts(company_id,customer_id,name,email,phone,title,created_by) VALUES($1,(SELECT id FROM customers WHERE id=$2 AND company_id=$1),$3,$4,$5,$6,$7) RETURNING id`, scope.CompanyID, c.CustomerID, c.Name, c.Email, c.Phone, c.Title, scope.UserID).Scan(&c.ID)
	return c.ID, duplicateContact(err)
}
