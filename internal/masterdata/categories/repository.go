package categories

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

type Repository interface {
	List(ctx context.Context, filters shared.ListFilters) ([]Category, int, error)
	Get(ctx context.Context, companyID, id int64) (Category, error)
	Create(ctx context.Context, category Category) (Category, error)
	Update(ctx context.Context, companyID, id int64, category Category) error
	Delete(ctx context.Context, id int64) error
}

type repository struct {
	pool    *pgxpool.Pool
	queries *sqlc.Queries
}

func NewRepository(pool *pgxpool.Pool) Repository {
	return &repository{
		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// List uses dynamic query (not sqlc) due to filter complexity
func (r *repository) List(ctx context.Context, filters shared.ListFilters) ([]Category, int, error) {
	query := `SELECT id, code, name, parent_id FROM categories t WHERE ` + shared.Categories.Visible
	args := shared.ScopeFrom(ctx).Args()
	argCount := len(args)

	if filters.Search != "" {
		argCount++
		query += ` AND (name ILIKE $` + strconv.Itoa(argCount) + ` OR code ILIKE $` + strconv.Itoa(argCount) + `)`
		args = append(args, "%"+filters.Search+"%")
	}

	// Count
	countQuery := `SELECT COUNT(*) FROM categories t WHERE ` + shared.Categories.Visible
	countArgs := shared.ScopeFrom(ctx).Args()
	if filters.Search != "" {
		countArgs = append(countArgs, "%"+filters.Search+"%")
		countQuery += ` AND (name ILIKE $3 OR code ILIKE $3)`
	}

	var total int
	err := r.pool.QueryRow(ctx, countQuery, countArgs...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	query += " ORDER BY " + sortOrder(filters.SortBy, filters.SortDir)

	if filters.Limit > 0 {
		argCount++
		query += ` LIMIT $` + strconv.Itoa(argCount)
		args = append(args, filters.Limit)

		argCount++
		query += ` OFFSET $` + strconv.Itoa(argCount)
		offset := (filters.Page - 1) * filters.Limit
		if offset < 0 {
			offset = 0
		}
		args = append(args, offset)
	}

	rows, err := r.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var categories []Category
	for rows.Next() {
		var c Category
		err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.ParentID)
		if err != nil {
			return nil, 0, err
		}
		categories = append(categories, c)
	}
	return categories, total, rows.Err()
}

// Get uses sqlc generated query
func (r *repository) Get(ctx context.Context, companyID, id int64) (Category, error) {
	if err := shared.Find(ctx, r.pool, shared.Categories, id, false); err != nil {
		return Category{}, err
	}
	row, err := r.queries.GetCategory(ctx, sqlc.GetCategoryParams{CompanyID: companyID, ID: id})
	if err != nil {
		return Category{}, err
	}
	return Category{
		ID:   row.ID,
		Code: row.Code,
		Name: row.Name,
	}, nil
}

// Create uses sqlc generated query
func (r *repository) Create(ctx context.Context, category Category) (Category, error) {
	owner, err := shared.OwnerOf(ctx, false)
	if err != nil {
		return Category{}, err
	}
	now := time.Now()
	row, err := r.queries.CreateCategory(ctx, sqlc.CreateCategoryParams{
		CompanyID: shared.Int8(owner),
		Code:      category.Code,
		Name:      category.Name,
		CreatedAt: pgtype.Timestamptz{Time: now, Valid: true},
		UpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return Category{}, err
	}
	return Category{
		ID:   row.ID,
		Code: row.Code,
		Name: row.Name,
	}, nil
}

// Update uses sqlc generated query
func (r *repository) Update(ctx context.Context, companyID, id int64, category Category) error {
	if err := shared.Find(ctx, r.pool, shared.Categories, id, true); err != nil {
		return err
	}
	return appshared.Changed(r.queries.UpdateCategory(ctx, sqlc.UpdateCategoryParams{
		CompanyID: companyID,
		Code:      category.Code,
		Name:      category.Name,
		UpdatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		ID:        id,
	}))
}

func (r *repository) Delete(ctx context.Context, id int64) error {
	return shared.Delete(ctx, r.pool, shared.Categories, id)
}

func sortOrder(sortBy, sortDir string) string {
	dir := "ASC"
	if sortDir == "desc" {
		dir = "DESC"
	}
	switch sortBy {
	case "code":
		return "code " + dir
	case "name":
		return "name " + dir
	default:
		return "name " + dir
	}
}
