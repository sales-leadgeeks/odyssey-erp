package companies

import (
	"context"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/masterdata/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

type Repository interface {
	List(ctx context.Context, filters shared.ListFilters) ([]Company, int, error)
	Get(ctx context.Context, id int64) (Company, error)
	MayOpen(ctx context.Context, id int64, change bool) error
	Create(ctx context.Context, company Company) (Company, error)
	Update(ctx context.Context, id int64, company Company) error
	Delete(ctx context.Context, id int64) error
}

type repository struct {
	pool        *pgxpool.Pool
	queries     *sqlc.Queries
	globalRoles []string
}

// NewRepository returns a repository. globalRoles are the roles that work in every company; the operator gives and
// takes them, see access.Service.
func NewRepository(pool *pgxpool.Pool, globalRoles ...string) Repository {
	if globalRoles == nil {
		globalRoles = []string{}
	}
	return &repository{
		globalRoles: globalRoles,

		pool:    pool,
		queries: sqlc.New(pool),
	}
}

// List uses dynamic query (not sqlc) due to filter complexity
func (r *repository) List(ctx context.Context, filters shared.ListFilters) ([]Company, int, error) {
	query := `SELECT id, code, name, address, tax_id, created_at, updated_at FROM companies t WHERE ` + shared.Companies.Visible
	args := shared.ScopeFrom(ctx).Args()
	argCount := len(args)

	if filters.Search != "" {
		argCount++
		query += ` AND (name ILIKE $` + strconv.Itoa(argCount) + ` OR code ILIKE $` + strconv.Itoa(argCount) + `)`
		args = append(args, "%"+filters.Search+"%")
	}

	// Count query
	countQuery := `SELECT COUNT(*) FROM companies t WHERE ` + shared.Companies.Visible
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

	var companies []Company
	for rows.Next() {
		var c Company
		var createdAt, updatedAt pgtype.Timestamptz
		err := rows.Scan(&c.ID, &c.Code, &c.Name, &c.Address, &c.TaxID, &createdAt, &updatedAt)
		if err != nil {
			return nil, 0, err
		}
		if createdAt.Valid {
			c.CreatedAt = createdAt.Time
		}
		if updatedAt.Valid {
			c.UpdatedAt = updatedAt.Time
		}
		companies = append(companies, c)
	}
	return companies, total, rows.Err()
}

// MayOpen finds a company in the scope of a request.
func (r *repository) MayOpen(ctx context.Context, id int64, change bool) error {
	return shared.Find(ctx, r.pool, shared.Companies, id, change)
}

// Get uses sqlc generated query
func (r *repository) Get(ctx context.Context, id int64) (Company, error) {
	if err := shared.Find(ctx, r.pool, shared.Companies, id, false); err != nil {
		return Company{}, err
	}
	row, err := r.queries.MdGetCompany(ctx, id)
	if err != nil {
		return Company{}, err
	}
	c := Company{
		ID:      row.ID,
		Code:    row.Code,
		Name:    row.Name,
		Address: row.Address,
		TaxID:   row.TaxID,

		Currency:        row.BaseCurrency,
		ARReminderDays:  int(row.ArReminderIntervalDays.Int32),
		FiscalYearStart: int(row.FiscalYearStartMonth),

		RefuseExpiredLots: row.RefuseExpiredLots,
		ExpiryNoticeDays:  int(row.ExpiryNoticeDays.Int32),
	}
	if row.CreatedAt.Valid {
		c.CreatedAt = row.CreatedAt.Time
	}
	if row.UpdatedAt.Valid {
		c.UpdatedAt = row.UpdatedAt.Time
	}
	return c, nil
}

// Create uses sqlc generated query
func (r *repository) Create(ctx context.Context, company Company) (Company, error) {
	if !shared.ScopeFrom(ctx).Shared {
		return Company{}, shared.ErrSharedRecord
	}
	now := time.Now()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return Company{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := r.queries.WithTx(tx).CreateCompany(ctx, sqlc.CreateCompanyParams{
		Code:         company.Code,
		Name:         company.Name,
		Address:      company.Address,
		TaxID:        company.TaxID,
		BaseCurrency: company.Currency,
		CreatedAt:    pgtype.Timestamptz{Time: now, Valid: true},
		UpdatedAt:    pgtype.Timestamptz{Time: now, Valid: true},

		ArReminderIntervalDays: days(company.ARReminderDays),
		RefuseExpiredLots:      company.RefuseExpiredLots,
		ExpiryNoticeDays:       days(company.ExpiryNoticeDays),
		FiscalYearStartMonth:   pgtype.Int2{Int16: int16(company.FiscalYearStart), Valid: company.FiscalYearStart > 0},
	})
	if err != nil {
		return Company{}, err
	}
	// Nobody works in a new company yet, so nobody could open it: the user who
	// creates it holds the same roles there as where they created it from. The
	// first company of an installation is created from none, with global roles.
	// What is the operator's to take away stays that.
	scope := shared.ScopeFrom(ctx)
	if _, err := tx.Exec(ctx, `INSERT INTO rbac_user_role_assignments(company_id,user_id,role_id,from_global)
		SELECT $1::bigint, user_id, role_id, BOOL_AND(from_global) FROM rbac_user_role_assignments
		WHERE user_id=$2 AND company_id=$3 AND branch_id IS NULL AND valid_from <= NOW() AND (valid_to IS NULL OR valid_to > NOW()) GROUP BY user_id, role_id
		UNION ALL SELECT $1::bigint, ur.user_id, ur.role_id, LOWER(TRIM(r.name))=ANY($4) FROM user_roles ur JOIN roles r ON r.id=ur.role_id WHERE ur.user_id=$2 AND $3::bigint=0`, row.ID, scope.UserID, scope.CompanyID, r.globalRoles); err != nil {
		return Company{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Company{}, err
	}
	return Company{
		ID:      row.ID,
		Code:    row.Code,
		Name:    row.Name,
		Address: row.Address,
		TaxID:   row.TaxID,

		ARReminderDays: company.ARReminderDays,

		RefuseExpiredLots: company.RefuseExpiredLots,
		ExpiryNoticeDays:  company.ExpiryNoticeDays,

		FiscalYearStart: max(company.FiscalYearStart, 1),
		CreatedAt:       now,
		UpdatedAt:       now,
	}, nil
}

// Update uses sqlc generated query
func (r *repository) Update(ctx context.Context, id int64, company Company) error {
	if err := shared.Find(ctx, r.pool, shared.Companies, id, true); err != nil {
		return err
	}
	return r.queries.UpdateCompany(ctx, sqlc.UpdateCompanyParams{
		Code:      company.Code,
		Name:      company.Name,
		Address:   company.Address,
		TaxID:     company.TaxID,
		UpdatedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true},
		ID:        id,

		ArReminderIntervalDays: days(company.ARReminderDays),
		RefuseExpiredLots:      company.RefuseExpiredLots,
		ExpiryNoticeDays:       days(company.ExpiryNoticeDays),
		FiscalYearStartMonth:   pgtype.Int2{Int16: int16(company.FiscalYearStart), Valid: company.FiscalYearStart > 0},
	})
}

func days(n int) pgtype.Int4 { return pgtype.Int4{Int32: int32(n), Valid: n > 0} }

func (r *repository) Delete(ctx context.Context, id int64) error {
	return shared.Delete(ctx, r.pool, shared.Companies, id)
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
	case "created_at":
		return "created_at " + dir
	default:
		return "name " + dir
	}
}
