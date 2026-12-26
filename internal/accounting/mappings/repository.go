package mappings

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

type Repository interface {
	// Get returns the account that a company posts to: its own choice, or else that for all companies.
	Get(ctx context.Context, companyID int64, module, key string) (AccountMapping, error)
}

type db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

type repository struct {
	db db
}

func NewRepository(db db) Repository {
	return &repository{db: db}
}

// OnTx returns the repository reading on the transaction.
func (r *repository) OnTx(tx pgx.Tx) Repository { return &repository{db: tx} }

// Get resolves an account mapping for the specified key. An account that is no
// longer active takes no new postings, as if none had been chosen. That holds for the choice of a company as well: what
// it does not want any more must not go to the account of the others in silence.
func (r *repository) Get(ctx context.Context, companyID int64, module, key string) (AccountMapping, error) {
	if module == "" || key == "" {
		return AccountMapping{}, errors.New("accounting: module and key required")
	}
	normalized := strings.ToUpper(module)
	var mapping AccountMapping
	err := r.db.QueryRow(ctx, `SELECT m.module, m.key, m.account_id, m.created_at, m.updated_at FROM (SELECT * FROM account_mappings WHERE module=$1 AND key=$2 AND (company_id=$3 OR company_id IS NULL) ORDER BY company_id NULLS LAST LIMIT 1) m JOIN accounts a ON a.id=m.account_id AND a.is_active`, normalized, key, companyID).
		Scan(&mapping.Module, &mapping.Key, &mapping.AccountID, &mapping.CreatedAt, &mapping.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AccountMapping{}, shared.ErrMappingNotFound
		}
		return AccountMapping{}, err
	}
	return mapping, nil
}
