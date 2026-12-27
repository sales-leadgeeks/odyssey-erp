package shared

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	internalShared "github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
)

// Scope is what a request may reach in the master data. The zero value reaches
// only what every company uses, and changes nothing.
type Scope struct {
	UserID    int64
	CompanyID int64   // the active company
	Companies []int64 // the companies the user may work in
	Shared    bool    // may change companies and records that every company uses
}

type scopeKey struct{}

// WithScope attaches the scope of a request.
func WithScope(ctx context.Context, scope Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}

// ScopeFrom returns the scope of a request.
func ScopeFrom(ctx context.Context) Scope {
	scope, _ := ctx.Value(scopeKey{}).(Scope)
	return scope
}

var (
	// ErrSharedRecord refuses a change to something every company uses.
	ErrSharedRecord = errors.New("masterdata: record is used by every company")
	// ErrInUse refuses to delete a record that others refer to.
	ErrInUse = errors.New("masterdata: record is in use")
)

func init() {
	internalShared.RegisterUserSafeMessage(ErrNotFound, "Data tidak ditemukan / Not found")
	internalShared.RegisterUserSafeMessage(ErrValidation, "Periksa kembali isian: ada nilai atau pilihan yang tidak dapat dipakai / Check the form: a value or choice cannot be used")
	internalShared.RegisterUserSafeMessage(ErrSharedRecord, "Data ini dipakai semua perusahaan; hanya administrator organisasi yang dapat mengubahnya / Every company uses this record; only an organization administrator can change it")
	internalShared.RegisterUserSafeMessage(ErrInUse, "Data masih dipakai dan tidak dapat dihapus / The record is in use and cannot be deleted")
}

// Table names a master data table and says which of its rows, aliased t, a
// request sees: $1 is the active company and $2 the companies of the user.
// Owner is the company of a row, or NULL when every company uses it.
type Table struct {
	Name, Owner, Visible string
	// Column is what other tables call a reference to a row.
	Column string
	// Setup lists the tables that a new row fills by itself. They go with it
	// and do not keep it from being deleted.
	Setup []string
}

var (
	Companies  = Table{Name: "companies", Column: "company_id", Owner: "NULL::bigint", Visible: "$1::bigint IS NOT NULL AND t.id = ANY($2::bigint[])", Setup: []string{"company_logos", "crm_pipeline_stages", "finance_automation_settings", "rbac_user_role_assignments"}}
	Branches   = Table{Name: "branches", Column: "branch_id", Owner: "t.company_id", Visible: "t.company_id = $1::bigint AND $2::bigint[] IS NOT NULL"}
	Warehouses = Table{Name: "warehouses", Column: "warehouse_id", Owner: "(SELECT b.company_id FROM branches b WHERE b.id = t.branch_id)", Visible: "EXISTS (SELECT 1 FROM branches b WHERE b.id = t.branch_id AND b.company_id = $1::bigint) AND $2::bigint[] IS NOT NULL"}
	Products   = Table{Name: "products", Column: "product_id", Owner: "t.company_id", Visible: ownOrShared}
	Suppliers  = Table{Name: "suppliers", Column: "supplier_id", Owner: "t.company_id", Visible: ownOrShared}
	Categories = Table{Name: "categories", Column: "category_id", Owner: "t.company_id", Visible: ownOrShared}
	Units      = Table{Name: "units", Column: "unit_id", Owner: "NULL::bigint", Visible: everyone}
	Taxes      = Table{Name: "taxes", Column: "tax_id", Owner: "NULL::bigint", Visible: everyone}
)

const (
	ownOrShared = "(t.company_id = $1::bigint OR t.company_id IS NULL) AND $2::bigint[] IS NOT NULL"
	everyone    = "$1::bigint IS NOT NULL AND $2::bigint[] IS NOT NULL"
)

// Args returns the arguments of Visible.
func (s Scope) Args() []any {
	companies := s.Companies
	if companies == nil {
		companies = []int64{}
	}
	return []any{s.CompanyID, companies}
}

// Find reports whether the request sees a row, and with change whether it may
// change it. Otherwise it returns ErrNotFound or ErrSharedRecord.
func Find(ctx context.Context, db sqlc.DBTX, table Table, id int64, change bool) error {
	err := find(ctx, db, table, id, change, "")
	if err == nil && change {
		err = internalShared.StillAsSeen(ctx)
	}
	return err
}

func find(ctx context.Context, db sqlc.DBTX, table Table, id int64, change bool, lock string) error {
	scope := ScopeFrom(ctx)
	var owner *int64
	err := db.QueryRow(ctx, "SELECT "+table.Owner+" FROM "+table.Name+" t WHERE "+table.Visible+" AND t.id = $3"+lock, append(scope.Args(), id)...).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("masterdata: find in %s: %w", table.Name, err)
	}
	if change && owner == nil && !scope.Shared {
		return ErrSharedRecord
	}
	return nil
}

// OwnerOf returns the company a new record belongs to, or nil for one that
// every company uses.
func OwnerOf(ctx context.Context, forEveryone bool) (*int64, error) {
	scope := ScopeFrom(ctx)
	if forEveryone {
		if !scope.Shared {
			return nil, ErrSharedRecord
		}
		return nil, nil
	}
	if scope.CompanyID <= 0 {
		return nil, ErrValidation
	}
	return &scope.CompanyID, nil
}

// Int8 converts the owner of a new record for sqlc.
func Int8(owner *int64) pgtype.Int8 {
	if owner == nil {
		return pgtype.Int8{}
	}
	return pgtype.Int8{Int64: *owner, Valid: true}
}

// Choice checks a record that a form refers to; 0 means none was chosen.
func Choice(ctx context.Context, db sqlc.DBTX, table Table, id int64) error {
	if id == 0 {
		return nil
	}
	if err := Find(ctx, db, table, id, false); errors.Is(err, ErrNotFound) {
		return ErrValidation
	} else if err != nil {
		return err
	}
	return nil
}

// Delete removes a row that nothing refers to. Many foreign keys cascade, up
// to the ledger of a company, so the row is locked and every reference looked
// for first.
func Delete(ctx context.Context, pool *pgxpool.Pool, table Table, id int64) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := find(ctx, tx, table, id, true, " FOR UPDATE OF t"); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT c.relname::text, a.attname::text FROM pg_constraint k
			JOIN pg_class c ON c.oid = k.conrelid
			JOIN pg_attribute a ON a.attrelid = k.conrelid AND a.attnum = ANY(k.conkey)
			JOIN pg_attribute target ON target.attrelid = k.confrelid AND target.attname = 'id'
			WHERE k.contype = 'f' AND k.confrelid = $1::regclass
			  AND k.confkey[ARRAY_POSITION(k.conkey, a.attnum)] = target.attnum
			  AND c.relname <> ALL($2::text[])
			UNION
			-- Columns that name the record without a foreign key, such as
			-- journal_lines.dim_company_id. One that refers to another table
			-- only has the same name.
			SELECT c.relname::text, a.attname::text FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
			WHERE c.relkind = 'r' AND c.relnamespace = 'public'::regnamespace AND NOT a.attisdropped AND a.atttypid = 'bigint'::regtype
			  AND (a.attname = $3 OR a.attname LIKE '%\_' || $3) AND c.relname <> $1::text AND c.relname <> ALL($2::text[]) AND c.relname <> 'audit_logs' -- a record of what was
			  AND NOT EXISTS (SELECT 1 FROM pg_constraint f WHERE f.conrelid = c.oid AND f.contype = 'f' AND a.attnum = ANY(f.conkey))
			ORDER BY 1, 2`, table.Name, append([]string{}, table.Setup...), table.Column)
		if err != nil {
			return err
		}
		type reference struct{ Table, Column string }
		references, err := pgx.CollectRows(rows, pgx.RowToStructByPos[reference])
		if err != nil {
			return err
		}
		var checks []string
		for _, r := range references {
			checks = append(checks, "EXISTS (SELECT 1 FROM "+pgx.Identifier{r.Table}.Sanitize()+" WHERE "+pgx.Identifier{r.Column}.Sanitize()+" = $1)")
		}
		if len(checks) > 0 {
			var used bool
			if err := tx.QueryRow(ctx, "SELECT "+strings.Join(checks, " OR "), id).Scan(&used); err != nil {
				return err
			}
			if used {
				return ErrInUse
			}
		}
		_, err = tx.Exec(ctx, "DELETE FROM "+table.Name+" WHERE id = $1", id)
		return err
	})
}
