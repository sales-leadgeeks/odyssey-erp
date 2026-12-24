package mappings

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/shared"
)

type Repository interface {
	Get(ctx context.Context, module, key string) (AccountMapping, error)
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
// longer active takes no new postings, as if none had been chosen.
func (r *repository) Get(ctx context.Context, module, key string) (AccountMapping, error) {
	if module == "" || key == "" {
		return AccountMapping{}, errors.New("accounting: module and key required")
	}
	normalized := strings.ToUpper(module)
	var mapping AccountMapping
	err := r.db.QueryRow(ctx, `SELECT m.module, m.key, m.account_id, m.created_at, m.updated_at FROM account_mappings m JOIN accounts a ON a.id=m.account_id AND a.is_active WHERE m.module=$1 AND m.key=$2`, normalized, key).
		Scan(&mapping.Module, &mapping.Key, &mapping.AccountID, &mapping.CreatedAt, &mapping.UpdatedAt)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return AccountMapping{}, shared.ErrMappingNotFound
		}
		return AccountMapping{}, err
	}
	return mapping, nil
}
