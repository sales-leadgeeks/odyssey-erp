package branches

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
	List(ctx context.Context, filters shared.ListFilters) ([]Branch, int, error)
	Get(ctx context.Context, companyID, id int64) (Branch, error)
	Create(ctx context.Context, branch Branch) (Branch, error)
	Update(ctx context.Context, id int64, branch Branch) error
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
func (r *repository) List(ctx context.Context, filters shared.ListFilters) ([]Branch, int, error) {
	query := `SELECT id, company_id, code, name, address FROM branches t WHERE ` + shared.Branches.Visible
	args := shared.ScopeFrom(ctx).Args()
	argCount := len(args)

	if filters.CompanyID != nil {
		argCount++
		query += ` AND company_id = $` + strconv.Itoa(argCount)
		args = append(args, *filters.CompanyID)
	}

	if filters.Search != "" {
		argCount++
		query += ` AND (name ILIKE $` + strconv.Itoa(argCount) + ` OR code ILIKE $` + strconv.Itoa(argCount) + `)`
		args = append(args, "%"+filters.Search+"%")
	}

	// Count
	countQuery := `SELECT COUNT(*) FROM branches t WHERE ` + shared.Branches.Visible
	countArgs := shared.ScopeFrom(ctx).Args()
	countArgCount := len(countArgs)

	if filters.CompanyID != nil {
		countArgCount++
		countQuery += ` AND company_id = $` + strconv.Itoa(countArgCount)
		countArgs = append(countArgs, *filters.CompanyID)
	}
	if filters.Search != "" {
		countArgCount++
		countQuery += ` AND (name ILIKE $` + strconv.Itoa(countArgCount) + ` OR code ILIKE $` + strconv.Itoa(countArgCount) + `)`
		countArgs = append(countArgs, "%"+filters.Search+"%")
	}

	var total int
	err := r.pool.QueryRow(ctx, countQuery, countArgs...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	// Sorting
	query += " ORDER BY " + sortOrder(filters.SortBy, filters.SortDir)

	// Pagination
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

	var branches []Branch
	for rows.Next() {
		var b Branch
		err := rows.Scan(&b.ID, &b.CompanyID, &b.Code, &b.Name, &b.Address)
		if err != nil {
			return nil, 0, err
		}
		branches = append(branches, b)
	}
	return branches, total, rows.Err()
}

// Get uses sqlc generated query
func (r *repository) Get(ctx context.Context, companyID, id int64) (Branch, error) {
	if err := shared.Find(ctx, r.pool, shared.Branches, id, false); err != nil {
		return Branch{}, err
	}
	row, err := r.queries.GetBranch(ctx, sqlc.GetBranchParams{CompanyID: companyID, ID: id})
	if err != nil {
		return Branch{}, err
	}
	return Branch{
		ID:        row.ID,
		CompanyID: row.CompanyID,
		Code:      row.Code,
		Name:      row.Name,
		Address:   row.Address,
	}, nil
}

// Create uses sqlc generated query
func (r *repository) Create(ctx context.Context, branch Branch) (Branch, error) {
	// A branch belongs to the company it is created in.
	owner, err := shared.OwnerOf(ctx, false)
	if err != nil {
		return Branch{}, err
	}
	branch.CompanyID = *owner
	now := time.Now()
	row, err := r.queries.CreateBranch(ctx, sqlc.CreateBranchParams{
		CompanyID: branch.CompanyID,
		Code:      branch.Code,
		Name:      branch.Name,
		Address:   branch.Address,
		CreatedAt: pgtype.Timestamptz{Time: now, Valid: true},
		UpdatedAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return Branch{}, err
	}
	return Branch{
		ID:        row.ID,
		CompanyID: row.CompanyID,
		Code:      row.Code,
		Name:      row.Name,
		Address:   row.Address,
	}, nil
}

// Update uses sqlc generated query
func (r *repository) Update(ctx context.Context, id int64, branch Branch) error {
	if err := shared.Find(ctx, r.pool, shared.Branches, id, true); err != nil {
		return err
	}
	return appshared.Changed(r.queries.UpdateBranch(ctx, sqlc.UpdateBranchParams{
		CompanyID: branch.CompanyID,
		Code:      branch.Code,
		Name:      branch.Name,
		Address:   branch.Address,
		UpdatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		ID:        id,
	}))
}

func (r *repository) Delete(ctx context.Context, id int64) error {
	return shared.Delete(ctx, r.pool, shared.Branches, id)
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
