// Package banks shows the statements that were imported for the bank accounts of a company, and reads amounts as banks
// write them. Statements are imported by internal/finance/banking alone (ADR-0006).
package banks

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/odyssey-erp/odyssey-erp/internal/shared"
)

// ErrNotFound is returned for a statement that the company does not have.
var ErrNotFound = errors.New("banks: statement not found")

// Statement is what the bank wrote on one sheet, or what stood in one file.
type Statement struct {
	ID        int64
	AccountID int64
	Account   string
	Currency  string // of the account
	Day       time.Time
	Imported  time.Time
	Rows      int
	In, Out   string
	Checked   bool // somebody has compared it with the bank
}

// Line is a row of a statement.
type Line struct {
	Day         time.Time
	Description string
	Reference   string
	Amount      string
	Out         bool
	Invoice     *int64 // of a customer, that an earlier release proposed
	InvoiceNo   string
}

// Account is a bank account.
type Account struct {
	ID     int64
	Name   string
	Active bool // a statement can be imported for it
}

// Service reads the statements of a company.
type Service struct{ pool *pgxpool.Pool }

// NewService returns a service.
func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

const pageSize = 100

// Statements returns a page of the statements of a company, the latest first, of one account if one is given. more
// says that others follow.
func (s *Service) Statements(ctx context.Context, companyID, accountID int64, page int) (list []Statement, more bool, err error) {
	if list, err = s.read(ctx, companyID, `($2=0 OR a.id=$2)`, accountID, pageSize+1, max(page-1, 0)*pageSize); len(list) > pageSize {
		return list[:pageSize], true, err
	}
	return list, false, err
}

// Statement returns one of them.
func (s *Service) Statement(ctx context.Context, companyID, id int64) (Statement, error) {
	list, err := s.read(ctx, companyID, `s.id=$2`, id, 1, 0)
	if err != nil {
		return Statement{}, err
	}
	if len(list) == 0 {
		return Statement{}, ErrNotFound
	}
	return list[0], nil
}

// read takes the statements first and adds up only their rows: a company has many.
func (s *Service) read(ctx context.Context, companyID int64, which string, id int64, limit, offset int) ([]Statement, error) {
	rows, err := s.pool.Query(ctx, `SELECT s.id,s.account,s.name,s.currency,s.statement_date,s.imported_at,l.rows,l.into::numeric(18,2)::text,l.out::numeric(18,2)::text,s.status='RECONCILED'
		FROM (SELECT s.id,a.id AS account,a.name,a.currency::text AS currency,s.statement_date,s.imported_at,s.status FROM bank_statements s JOIN bank_accounts a ON a.id=s.bank_account_id
			WHERE a.company_id=$1 AND `+which+` ORDER BY s.statement_date DESC,s.id DESC LIMIT $3 OFFSET $4) s
		CROSS JOIN LATERAL (SELECT COUNT(*)::int AS rows,COALESCE(SUM(amount) FILTER (WHERE amount>0),0) AS into,COALESCE(-SUM(amount) FILTER (WHERE amount<0),0) AS out FROM bank_statement_lines WHERE statement_id=s.id) l
		ORDER BY s.statement_date DESC,s.id DESC`, companyID, id, limit, offset)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Statement])
}

// Lines returns the rows of a statement of a company.
func (s *Service) Lines(ctx context.Context, companyID, statementID int64) ([]Line, error) {
	rows, err := s.pool.Query(ctx, `SELECT l.trx_date,l.description,COALESCE(l.reference_number,''),l.amount::numeric(18,2)::text,l.amount<0,i.id,COALESCE(i.number,'')
		FROM bank_statement_lines l JOIN bank_statements s ON s.id=l.statement_id JOIN bank_accounts a ON a.id=s.bank_account_id
			LEFT JOIN ar_invoices i ON l.matched_doc_type='AR_INVOICE' AND i.id=l.matched_doc_id AND EXISTS (SELECT 1 FROM customers c WHERE c.id=i.customer_id AND c.company_id=a.company_id)
		WHERE s.id=$1 AND a.company_id=$2 ORDER BY l.trx_date,l.id`, statementID, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Line])
}

// Accounts returns the accounts of a company.
func (s *Service) Accounts(ctx context.Context, companyID int64) ([]Account, error) {
	rows, err := s.pool.Query(ctx, `SELECT id,name||CASE WHEN COALESCE(account_number,'')<>'' THEN ' · '||account_number ELSE '' END,is_active FROM bank_accounts WHERE company_id=$1 ORDER BY name,id LIMIT 500`, companyID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Account])
}

// Check notes that somebody has compared a statement with the bank. It changes no transaction, and its import can
// not be undone any more.
func (s *Service) Check(ctx context.Context, companyID, userID, statementID int64) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var checked bool
		err := tx.QueryRow(ctx, `SELECT s.status='RECONCILED' FROM bank_statements s JOIN bank_accounts a ON a.id=s.bank_account_id WHERE s.id=$1 AND a.company_id=$2 FOR UPDATE OF s`, statementID, companyID).Scan(&checked)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil || checked {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE bank_statements SET status='RECONCILED',updated_at=NOW() WHERE id=$1`, statementID); err != nil {
			return err
		}
		return shared.RecordAudit(ctx, tx, shared.AuditLog{CompanyID: companyID, ActorID: userID, Action: "bank_statement.checked", Entity: "bank_statement", EntityID: strconv.FormatInt(statementID, 10)})
	})
}
