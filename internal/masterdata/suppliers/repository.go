package suppliers

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	appshared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

type Repository interface {
	List(ctx context.Context, filters shared.ListFilters) ([]Supplier, int, error)
	Get(ctx context.Context, companyID, id int64) (Supplier, error)
	Create(ctx context.Context, supplier Supplier) (Supplier, error)
	Update(ctx context.Context, companyID, id int64, supplier Supplier) error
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
func (r *repository) List(ctx context.Context, filters shared.ListFilters) ([]Supplier, int, error) {
	query := `SELECT id, code, name, address, email, phone, is_active FROM suppliers t WHERE ` + shared.Suppliers.Visible
	args := shared.ScopeFrom(ctx).Args()
	argCount := len(args)

	if filters.Search != "" {
		argCount++
		query += ` AND (name ILIKE $` + strconv.Itoa(argCount) + ` OR code ILIKE $` + strconv.Itoa(argCount) + `)`
		args = append(args, "%"+filters.Search+"%")
	}

	// Count
	countQuery := `SELECT COUNT(*) FROM suppliers t WHERE ` + shared.Suppliers.Visible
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

	var suppliers []Supplier
	for rows.Next() {
		var s Supplier
		err := rows.Scan(&s.ID, &s.Code, &s.Name, &s.Address, &s.Email, &s.Phone, &s.IsActive)
		if err != nil {
			return nil, 0, err
		}
		suppliers = append(suppliers, s)
	}
	return suppliers, total, rows.Err()
}

// Get uses sqlc generated query
func (r *repository) Get(ctx context.Context, companyID, id int64) (Supplier, error) {
	if err := shared.Find(ctx, r.pool, shared.Suppliers, id, false); err != nil {
		return Supplier{}, err
	}
	row, err := r.queries.GetSupplier(ctx, sqlc.GetSupplierParams{CompanyID: companyID, ID: id})
	if err != nil {
		return Supplier{}, err
	}
	return Supplier{
		ID:       row.ID,
		Code:     row.Code,
		Name:     row.Name,
		Phone:    row.Phone,
		Email:    row.Email,
		Address:  row.Address,
		TaxID:    row.TaxID,
		IsActive: row.IsActive,
	}, nil
}

// Create uses sqlc generated query
func (r *repository) Create(ctx context.Context, supplier Supplier) (Supplier, error) {
	owner, err := shared.OwnerOf(ctx, supplier.ForEveryone)
	if err != nil {
		return Supplier{}, err
	}
	row, err := r.queries.CreateSupplier(ctx, sqlc.CreateSupplierParams{
		Code:      supplier.Code,
		Name:      supplier.Name,
		Phone:     supplier.Phone,
		Email:     supplier.Email,
		Address:   supplier.Address,
		TaxID:     supplier.TaxID,
		IsActive:  supplier.IsActive,
		CompanyID: shared.Int8(owner),
	})
	if err != nil {
		return Supplier{}, err
	}
	supplier.ID = row.ID
	// timestamps not available
	return supplier, nil
}

// Update uses sqlc generated query
func (r *repository) Update(ctx context.Context, companyID, id int64, supplier Supplier) error {
	if err := shared.Find(ctx, r.pool, shared.Suppliers, id, true); err != nil {
		return err
	}
	return appshared.Changed(r.queries.UpdateSupplier(ctx, sqlc.UpdateSupplierParams{
		CompanyID: companyID,
		Code:      supplier.Code,
		Name:      supplier.Name,
		Phone:     supplier.Phone,
		Email:     supplier.Email,
		Address:   supplier.Address,
		TaxID:     supplier.TaxID,
		IsActive:  supplier.IsActive,
		ID:        id,
	}))
}

func (r *repository) Delete(ctx context.Context, id int64) error {
	return shared.Delete(ctx, r.pool, shared.Suppliers, id)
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
