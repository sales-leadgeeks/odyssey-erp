package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/odyssey-erp/odyssey-erp/internal/accounting/mappings"
	"github.com/odyssey-erp/odyssey-erp/internal/shared"
	"github.com/odyssey-erp/odyssey-erp/internal/signin"
	"github.com/odyssey-erp/odyssey-erp/internal/sqlc"
	"github.com/odyssey-erp/odyssey-erp/scripts/seed/sample"
	"golang.org/x/crypto/bcrypt"
)

func main() {
	dsn := getenv("PG_DSN", "postgres://odyssey:odyssey@localhost:5432/odyssey?sslmode=disable")
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		log.Fatalf("connect postgres: %v", err)
	}
	defer pool.Close()
	if err := signin.DemonstrationData(ctx, pool, os.Getenv("APP_ENV")); err != nil {
		log.Fatal(err)
	}

	if err := seedAll(ctx, pool); err != nil {
		log.Fatal(err)
	}
	fmt.Println("Seed complete at", time.Now().Format(time.RFC3339))
}

// seedAll fills an empty database. Once it has, it only adds the permissions of a newer
// release and gives them to the role admin: people work with the demo data, and "docker
// compose up" runs it every time.
func seedAll(ctx context.Context, pool *pgxpool.Pool) error {
	if err := seedPermissions(ctx, pool); err != nil {
		return fmt.Errorf("seed permissions: %w", err)
	}
	var seeded bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_entries WHERE source_module = 'SEED') AND EXISTS (SELECT 1 FROM inventory_tx WHERE code = 'INV-SEED-001')`).Scan(&seeded); err != nil {
		return fmt.Errorf("look for the demo data: %w", err)
	}
	if seeded {
		fmt.Println("→ The demo data are there already; nothing is changed.")
		return nil
	}
	for _, step := range []struct {
		name string
		run  func(context.Context, *pgxpool.Pool) error
	}{
		{"users", seedUsers},
		{"RBAC", seedRBAC},
		{"master data", seedMasterData},
		{"global role assignments", func(ctx context.Context, pool *pgxpool.Pool) error { return syncGlobalRoleAssignments(ctx, pool) }},
		{"accounting", seedAccounting},
		{"consolidation", seedConsolidation},
		{"procurement", seedProcurement},
		{"sales", seedSales},
		{"eliminations", seedEliminations},
		{"variance", seedVariance},
		{"inventory", seedInventory},
		{"board pack templates", seedBoardPackTemplates},
		// Needs the rules, templates and periods from above.
		{"listing fixtures", seedListingFixtures},
		// The policy needs the supplier, the mappings need the chart of accounts.
		{"AP matching policy and account mappings", seedMatchingPolicyAndMappings},
		// Both need the companies.
		{"company assignments", seedAssignments},
		{"MRP governance policies", func(ctx context.Context, pool *pgxpool.Pool) error { return seedMRPGovernancePolicies(ctx, pool) }},
		// Last: they say that everything else is there.
		{"journals", seedJournals},
	} {
		fmt.Printf("→ Seeding %s...\n", step.name)
		if err := step.run(ctx, pool); err != nil {
			return fmt.Errorf("seed %s: %w", step.name, err)
		}
	}
	return nil
}

// mrpGovernanceRecordTypes are the canonical controlled-record type names
// (internal/mrp normalizeRecordType). Policies use them because the gate page
// looks policies up by the canonical name and signatures store it.
var mrpGovernanceRecordTypes = []string{"BOM", "WORK_ORDER", "OPERATION", "ROUTING", "INSPECTION", "QUALITY_HOLD", "NCR", "CAPA"}

// seedMRPGovernancePoliciesSQL inserts a default signing policy per canonical
// record type for each seeded company. The table's unique key is
// case-sensitive while signing matches record_type with LOWER(TRIM()), so the
// NOT EXISTS guard skips a type that already has a row in any case; existing
// rows are never modified. ON CONFLICT guards a concurrent run.
const seedMRPGovernancePoliciesSQL = `
	INSERT INTO mrp_controlled_record_policies (
		company_id, record_type, requires_signature, retention_days, active, approver_roles, reauthentication_required
	)
	SELECT c.id, t.record_type, true, 2555, true, ARRAY['admin','manager'], true
	FROM companies c
	CROSS JOIN unnest($1::text[]) AS t(record_type)
	WHERE c.code = ANY($2)
	  AND NOT EXISTS (
		SELECT 1 FROM mrp_controlled_record_policies p
		WHERE p.company_id = c.id AND LOWER(TRIM(p.record_type)) = LOWER(TRIM(t.record_type))
	  )
	ON CONFLICT (company_id, record_type) DO NOTHING`

// seedMRPGovernancePolicies seeds the default controlled-record policies
// (signature and reauthentication required, approvers admin and manager) for
// ODY-01 and ODY-02. Idempotent.
func seedMRPGovernancePolicies(ctx context.Context, db seedExecutor) error {
	tag, err := db.Exec(ctx, seedMRPGovernancePoliciesSQL, mrpGovernanceRecordTypes, []string{"ODY-01", "ODY-02"})
	if err != nil {
		return err
	}
	fmt.Printf("  mrp governance policies: %d new\n", tag.RowsAffected())
	return nil
}

// seedAssignments gives every seeded user role a company-wide assignment in
// every company (the shape migration 000124 materialised), so the seeded
// users can select a company in the workspace. Idempotent.
func seedAssignments(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT ur.user_id, ur.role_id
			FROM user_roles ur
			JOIN users u ON u.id = ur.user_id
			WHERE u.email = ANY($1)
			ORDER BY ur.user_id, ur.role_id`, seededUserEmails())
		if err != nil {
			return err
		}
		type grant struct{ userID, roleID int64 }
		var grants []grant
		for rows.Next() {
			var g grant
			if err := rows.Scan(&g.userID, &g.roleID); err != nil {
				rows.Close()
				return err
			}
			grants = append(grants, g)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		q := sqlc.New(tx)
		var total int64
		for _, g := range grants {
			n, err := q.GrantCompanyWideAssignment(ctx, sqlc.GrantCompanyWideAssignmentParams{UserID: g.userID, RoleID: g.roleID})
			if err != nil {
				return fmt.Errorf("grant user %d role %d: %w", g.userID, g.roleID, err)
			}
			total += n
		}
		fmt.Printf("  company-wide assignments: %d new\n", total)
		return nil
	})
}

// devMappings give every automatic posting an account of the dev chart, so that a new developer
// can post documents without setting up the account mapping first.
var devMappings = map[string]string{
	"ar.invoice.ar": "1210", "ar.payment.ar": "1210", "ar.invoice.revenue": "4100", "ar.invoice.tax": "2120", "ar.payment.cash": "1120", "ar.return.cogs": "5100", "ar.advance": "2160", "ar.advance.difference": "4200",
	"pos.cash": "1110", "pos.card": "1140", "pos.transfer": "1140", "pos.fee": "5300", "pos.difference": "5300", "pos.sales": "4100",
	"grn.inventory": "1300", "grn.grir": "2140", "grn.variance": "5300",
	"freight.accrued": "2150", "freight.difference": "5100", "freight.expense": "5200", "freight.own": "5200",
	"ap.invoice.ap": "2110", "ap.payment.ap": "2110", "ap.debit_note.ap": "2110", "ap.invoice.expense": "5200", "ap.debit_note.expense": "5200", "ap.invoice.inventory": "1300", "ap.debit_note.inventory": "1300",
	"ap.invoice.tax_input": "1230", "ap.payment.cash": "1120", "ap.payment.fee": "5300", "ap.payment.fx_loss": "5300", "ap.advance": "1240", "ap.advance.difference": "5300",
	"inventory.adjustment.inventory": "1300", "inventory.adjustment.gain": "4200", "inventory.adjustment.loss": "5300", "inventory.maintenance.expense": "5200", "inventory.transfer.in_transit": "1350", "manufacturing.wip.inventory": "1300", "manufacturing.finished_goods.inventory": "1300",
	"manufacturing.work.absorbed": "5210", "manufacturing.subcontract.cost": "5200", "manufacturing.variance": "5300",
	"fx.realized.gain": "4200", "fx.realized.loss": "5300", "fx.revaluation.gain": "4200", "fx.revaluation.loss": "5300",
	"opening.clearing": "3900",
}

// seedMatchingPolicyAndMappings adds, only when absent, a
// zero-tolerance AP matching policy scoped to the dev supplier (company_id
// NULL; a global policy would trip the ISO-004 seeder guard) and the account
// mappings. An existing mapping is never overwritten.
func seedMatchingPolicyAndMappings(ctx context.Context, pool *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var supplierID int64
		err := tx.QueryRow(ctx, `SELECT id FROM suppliers WHERE code = 'SUP-001'`).Scan(&supplierID)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			fmt.Println("  AP matching policy: skipped (supplier SUP-001 absent)")
		case err != nil:
			return err
		default:
			tag, err := tx.Exec(ctx, `
				INSERT INTO ap_matching_policies (name, company_id, supplier_id, effective_from)
				SELECT 'DEV-MATCH-SUP-001', NULL, $1, DATE '2000-01-01'
				WHERE NOT EXISTS (SELECT 1 FROM ap_matching_policies WHERE name = 'DEV-MATCH-SUP-001' AND supplier_id = $1)`, supplierID)
			if err != nil {
				return fmt.Errorf("ap matching policy: %w", err)
			}
			fmt.Printf("  AP matching policy for SUP-001: %d new\n", tag.RowsAffected())
		}
		var created int64
		for _, posting := range mappings.Postings {
			tag, err := tx.Exec(ctx, `
				INSERT INTO account_mappings (module, key, account_id)
				SELECT $1, $2, a.id FROM accounts a WHERE a.code = $3
				ON CONFLICT (module, key, company_id) DO NOTHING`, posting.Module, posting.Key, devMappings[posting.Key])
			if err != nil {
				return fmt.Errorf("account mapping %s: %w", posting.Key, err)
			}
			created += tag.RowsAffected()
		}
		fmt.Printf("  account mappings: %d new\n", created)
		return nil
	})
}

// =============================================================================
// HELPERS
// =============================================================================

func getenv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

type seedExecutor interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

const syncGlobalRoleAssignmentsSQL = `
	INSERT INTO rbac_user_role_assignments (
		company_id,
		user_id,
		role_id,
		branch_id,
		valid_from,
		valid_to
	)
	SELECT
		c.id,
		ur.user_id,
		ur.role_id,
		NULL,
		TIMESTAMPTZ '1970-01-01 00:00:00+00',
		NULL
	FROM companies c
	CROSS JOIN user_roles ur
	JOIN users u ON u.id = ur.user_id
	WHERE c.code LIKE 'ODY-%' AND u.email LIKE '%@odyssey.local'
	ON CONFLICT (company_id, user_id, role_id, valid_from)
		WHERE branch_id IS NULL
	DO NOTHING`

// syncGlobalRoleAssignments lets the demo users work in the demo companies with
// the roles they have. Other users and companies are none of its business.
func syncGlobalRoleAssignments(ctx context.Context, db seedExecutor) error {
	if _, err := db.Exec(ctx, syncGlobalRoleAssignmentsSQL); err != nil {
		return fmt.Errorf("materialize global roles in company scopes: %w", err)
	}
	return nil
}

// =============================================================================
// USERS
// =============================================================================

func seedUsers(ctx context.Context, pool *pgxpool.Pool) error {
	users := []struct {
		email    string
		password string
	}{
		{"admin@odyssey.local", "admin123"},
		{"manager@odyssey.local", "manager123"},
		{"accountant@odyssey.local", "accountant123"},
	}

	for _, u := range users {
		hash, _ := bcrypt.GenerateFromPassword([]byte(u.password), bcrypt.DefaultCost)
		_, err := pool.Exec(ctx, `
			INSERT INTO users (email, password_hash, is_active, created_at, updated_at)
			VALUES ($1, $2, TRUE, NOW(), NOW())
			ON CONFLICT (email) DO NOTHING`, u.email, string(hash))
		if err != nil {
			return err
		}
	}
	return nil
}

// =============================================================================
// RBAC
// =============================================================================

// seedPermissions adds the permissions of this release, and gives all to the role admin if
// there is one: it has full access by definition.
func seedPermissions(ctx context.Context, pool *pgxpool.Pool) error {
	perms := []struct {
		name        string
		description string
	}{
		// Core platform permissions
		{"users.view", "View users"},
		{"users.edit", "Manage users"},
		{"roles.view", "View roles"},
		{"roles.edit", "Manage roles"},
		{"permissions.view", "View permissions"},
		{"permissions.assign", "Assign roles in a company or branch scope"},
		{"permissions.review", "Open and decide access reviews"},
		{"org.view", "View organization data"},
		{"org.edit", "Manage organization data"},
		{"master.view", "View master data"},
		{"master.edit", "Manage master data"},
		{"master.import", "Import master data via CSV"},
		{"rbac.view", "View RBAC setup"},
		{"rbac.edit", "Manage RBAC configuration"},
		{"report.view", "Access reports"},
		{"report.run", "Put reports together, look at them and take them as files, of the data that one may see"},
		{"report.share", "Share reports with the company, and look after those that are shared"},
		{"report.schedule.manage", "Send reports to people and to connected storage by a timetable"},
		{"report.settings.manage", "Decide what the reports of the company show of people"},
		// Inventory
		{"inventory.view", "View inventory transactions"},
		{"inventory.edit", "Post inventory transactions"},
		// Procurement
		{"procurement.view", "View procurement documents"},
		{"procurement.edit", "Manage procurement documents"},
		{"procurement.receive", "Record and post goods receipts"},
		{"procurement.contract.view", "View supplier contracts"},
		{"procurement.contract.manage", "Manage supplier contracts and overrides"},
		{"procurement.contract.create", "Create supplier contracts"},
		{"procurement.contract.submit", "Submit contracts for approval"},
		{"procurement.contract.approve", "Approve supplier contracts"},
		{"procurement.contract.terminate", "Terminate supplier contracts"},
		{"procurement.supplier_rating.view", "View supplier ratings"},
		{"procurement.supplier_rating.create", "Create supplier ratings"},
		{"procurement.supplier_rating.publish", "Publish supplier ratings"},
		{"procurement.price_history.view", "View supplier price history"},
		{"procurement.variance.view", "View PO variances"},
		{"procurement.variance.approve", "Approve PO variances"},
		// Finance
		{"finance.ap.view", "View AP documents"},
		{"finance.ap.edit", "Manage AP documents"},
		{"finance.ap.create", "Create AP documents"},
		{"finance.ap.post", "Post AP documents"},
		{"finance.ap.void", "Void AP documents"},
		{"finance.ap.payment", "Create AP payments"},
		{"finance.ap.advance", "Pay suppliers in advance, without an invoice"},
		{"finance.gl.view", "View General Ledger"},
		{"finance.view_analytics", "View Finance Analytics"},
		{"finance.export_analytics", "Export Finance Analytics"},
		{"finance.view_insights", "View Finance Insights"},
		{"finance.export_insights", "Export Finance Insights"},
		{"finance.view_audit", "View Finance Audit Timeline"},
		{"finance.boardpack", "Generate Board Pack"},
		{"finance.ar.view", "View AR documents"},
		{"finance.ar.edit", "Manage AR documents"},
		{"finance.fx.view", "View transaction FX rates and valuation results"},
		{"finance.fx.manage", "Manage transaction FX configuration and fetches"},
		{"finance.fx.revalue", "Execute FX revaluation"},
		{"finance.fx.override", "Approve manual FX rate overrides"},
		{"wms.view", "View warehouse execution"},
		{"wms.manage", "Manage bins and picking"},
		{"mrp.view", "View manufacturing planning"},
		{"mrp.manage", "Manage BOMs and work orders"},
		{"mrp.quality.approve", "Release quality holds and dispositions"},
		{"mrp.policy.manage", "Say which steps of production need a decision, and whose"},
		{"pos.view", "View point of sale"},
		{"pos.sell", "Open a till, sell and take payments"},
		{"pos.manage", "Manage terminals and POS sessions"},
		{"projects.view", "View projects and timesheets"},
		{"projects.manage", "Manage projects and approvals"},
		{"projects.schedule.view", "See the calculated schedule of projects"},
		{"projects.schedule.manage", "Plan projects: durations, links, working days and baselines"},
		{"projects.schedule.override", "Put another baseline in the place of the active one"},
		{"api.manage", "Manage API keys and integrations"},
		{"webhooks.manage", "Manage webhook subscriptions"},
		{"portal.manage", "Manage portal users"},
		// Sales
		{"sales.customer.view", "View customer data"},
		{"sales.customer.create", "Create new customers"},
		{"sales.customer.edit", "Edit customer information"},
		{"sales.customer.delete", "Delete or deactivate customers"},
		{"sales.quotation.view", "View sales quotations"},
		{"sales.quotation.create", "Create new quotations"},
		{"sales.quotation.edit", "Edit quotations"},
		{"sales.quotation.approve", "Approve or reject quotations"},
		{"sales.quotation.reject", "Reject quotations"},
		{"sales.quotation.convert", "Convert quotations to sales orders"},
		{"sales.order.view", "View sales orders"},
		{"sales.order.create", "Create new sales orders"},
		{"sales.order.edit", "Edit sales orders"},
		{"sales.order.confirm", "Confirm sales orders"},
		{"sales.order.credit", "Confirm a sales order of somebody else that exceeds the credit limit of the customer"},
		{"sales.order.cancel", "Cancel sales orders"},
		{"sales.price.manage", "Write price lists and choose whose they are"},
		{"sales.price.override", "Type another price or a discount into a quotation or an order"},
		{"hr.expense.pay", "Post and pay approved expense claims of other people"},
		// Consolidation
		{"finance.view_consolidation", "View consolidated financial reports"},
		{"finance.post_elimination", "Post elimination journal entries"},
		{"finance.manage_consolidation", "Manage rules and runs"},
		{"finance.export_consolidation", "Export consolidated data"},
		{"finance.period.close", "Manage period closing"},
		// Delivery
		{"delivery.order.view", "View delivery orders"},
		{"delivery.order.create", "Create delivery orders"},
		{"delivery.order.edit", "Edit delivery orders"},
		{"delivery.order.confirm", "Confirm delivery orders"},
		{"delivery.order.ship", "Ship delivery orders"},
		{"delivery.order.complete", "Complete delivery orders"},
		{"delivery.order.cancel", "Cancel delivery orders"},
	}
	for _, permission := range shared.Phase1To6Permissions {
		perms = append(perms, struct {
			name        string
			description string
		}{permission.Name, permission.Description})
	}
	for _, permission := range shared.CMMSQMSDocumentsPermissions {
		perms = append(perms, struct {
			name        string
			description string
		}{permission.Name, permission.Description})
	}
	described := make(map[string]bool, len(perms))
	for _, perm := range perms {
		described[perm.name] = true
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	for _, perm := range perms {
		if _, err := tx.Exec(ctx, `
			INSERT INTO permissions (name, description)
			VALUES ($1, $2)
			ON CONFLICT (name) DO UPDATE SET description = EXCLUDED.description`, perm.name, perm.description); err != nil {
			return err
		}
	}

	// Permissions the application checks but nothing above describes. A
	// migration may already have described them better.
	for _, name := range shared.AllPermissionNames() {
		if described[name] {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO permissions (name, description) VALUES ($1, 'Odyssey application permission') ON CONFLICT (name) DO NOTHING`, name); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO role_permissions (role_id, permission_id) SELECT r.id, p.id FROM roles r CROSS JOIN permissions p WHERE LOWER(TRIM(r.name)) = 'admin' ON CONFLICT DO NOTHING`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func seedRBAC(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	roles := []struct {
		name        string
		description string
		permissions []string
	}{
		// The administrator is granted every permission below.
		{"admin", "Full access to all modules", nil},
		{"manager", "Manage operations", []string{
			"org.view", "org.edit", "master.view", "master.edit", "master.import", "report.view",
			"inventory.view", "inventory.edit",
			// Approves the transfers of the logistics manager, and writes off what never arrived.
			"distribution.transfers.view", "distribution.transfers.approve", "distribution.transfers.close",
			"procurement.view", "procurement.edit", "procurement.receive",
			// Decides about the contracts of the buyers, and accepts orders that differ from them.
			"procurement.contract.view", "procurement.contract.approve", "procurement.variance.view", "procurement.variance.approve",
			"procurement.supplier_rating.view", "procurement.supplier_rating.create", "procurement.supplier_rating.publish",
			// Awards what the buyers have asked for, whose answers they entered.
			"procurement.rfq.view", "procurement.rfq.award",
			"finance.ap.view", "finance.boardpack", "finance.ar.view", "finance.ar.edit",
			"sales.customer.view", "sales.customer.create", "sales.customer.edit",
			"sales.quotation.view", "sales.quotation.create", "sales.quotation.edit", "sales.quotation.approve", "sales.quotation.reject", "sales.quotation.convert",
			"sales.order.view", "sales.order.create", "sales.order.edit", "sales.order.confirm", "sales.order.cancel",
			// Signs MRP governance decisions without operating MRP
			// (no mrp.manage): separation of duties.
			"mrp.view", "mrp.quality.approve",
		}},
		{"viewer", "Read-only access", []string{
			"org.view", "master.view", "report.view",
			"inventory.view", "procurement.view", "finance.ap.view",
			"sales.customer.view", "sales.quotation.view", "sales.order.view",
		}},
		{"procurement_officer", "Source, order and receive goods", []string{
			"org.view", "master.view", "report.view", "inventory.view", "finance.ap.view",
			"procurement.view", "procurement.edit", "procurement.receive",
			"procurement.rfq.view", "procurement.rfq.manage",
			"procurement.contract.view", "procurement.contract.manage", "procurement.contract.create", "procurement.contract.submit",
			"procurement.supplier_rating.view", "procurement.supplier_rating.create",
			"procurement.price_history.view", "procurement.variance.view", "procurement.p2p_exception.view",
		}},
		{"logistics_manager", "Run transport, loads and transfers", append([]string{
			"org.view", "master.view", "report.view", "inventory.view", "sales.order.view",
			"wms.view", "wms.manage",
			"distribution.planning.view", "distribution.planning.manage",
			"distribution.loads.view", "distribution.loads.create", "distribution.loads.dispatch",
			"distribution.routes.view", "distribution.routes.create", "distribution.routes.optimize",
			"distribution.transfers.view", "distribution.transfers.create", "distribution.transfers.approve", "distribution.transfers.dispatch", "distribution.transfers.receive",
			"logistics.carrier.view", "logistics.carrier.manage", "logistics.fleet.view", "logistics.fleet.manage",
			"logistics.plan.view", "logistics.plan.manage", "logistics.dispatch.manage",
			"logistics.freight.view", "logistics.freight.manage",
		}, shared.DeliveryScopes()...)},
		// Payment recovery notices go to the holders of these two role names.
		{"finance manager", "Approve payments, post and close the books", []string{
			"org.view", "master.view", "report.view", "report.run", "report.share", "report.schedule.manage", "procurement.view",
			"finance.gl.view", "finance.gl.edit", "finance.period.close", "finance.boardpack",
			"finance.ar.view", "finance.ar.edit",
			"finance.ap.view", "finance.ap.edit", "finance.ap.create", "finance.ap.post", "finance.ap.void", "finance.ap.payment",
			"finance.payment.view", "finance.payment.approve", "finance.payment.export", "finance.payment.execute",
			"finance.bank_feed.manage", "finance.forecast.view", "finance.forecast.manage",
			"finance.fx.view", "finance.fx.manage", "finance.fx.revalue",
			"finance.view_analytics", "finance.export_analytics", "finance.view_insights", "finance.export_insights", "finance.view_audit",
			"finance.view_consolidation", "finance.manage_consolidation", "finance.export_consolidation", "finance.post_elimination",
			"procurement.p2p_exception.view", "procurement.p2p_exception.resolve",
			"approvals.inbox",
		}},
		{"finance user", "Prepare invoices, payments and journals", []string{
			"org.view", "master.view", "report.view", "report.run", "procurement.view",
			"finance.gl.view", "finance.gl.edit",
			"finance.ar.view", "finance.ar.edit",
			"finance.ap.view", "finance.ap.edit", "finance.ap.create", "finance.ap.post", "finance.ap.payment",
			"finance.payment.view", "finance.payment.propose",
			"finance.bank_feed.manage", "finance.forecast.view", "finance.fx.view",
			"finance.view_analytics", "finance.view_insights", "procurement.p2p_exception.view",
		}},
	}

	roleIDs := make(map[string]int64, len(roles))
	for _, role := range roles {
		var roleID int64
		err := tx.QueryRow(ctx, `SELECT id FROM roles WHERE LOWER(TRIM(name)) = LOWER(TRIM($1)) ORDER BY id LIMIT 1`, role.name).Scan(&roleID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `
				INSERT INTO roles (name, description)
				VALUES ($1, $2)
				RETURNING id`, role.name, role.description).Scan(&roleID)
		}
		if err != nil {
			return err
		}
		// Seeded role names are canonical lowercase names. Existing mixed-case
		// roles are matched case-insensitively above and retained for compatibility.
		if _, err := tx.Exec(ctx, `UPDATE roles SET description = $2, updated_at = NOW() WHERE id = $1`, roleID, role.description); err != nil {
			return err
		}
		if role.name == "admin" {
			if _, err := tx.Exec(ctx, `INSERT INTO role_permissions (role_id, permission_id) SELECT $1, id FROM permissions ON CONFLICT DO NOTHING`, roleID); err != nil {
				return err
			}
		}
		for _, permName := range role.permissions {
			var known bool
			if err := tx.QueryRow(ctx, `
				WITH granted AS (
					INSERT INTO role_permissions (role_id, permission_id)
					SELECT $1, id FROM permissions WHERE name = $2
					ON CONFLICT DO NOTHING
				)
				SELECT EXISTS (SELECT 1 FROM permissions WHERE name = $2)`, roleID, permName).Scan(&known); err != nil {
				return err
			}
			if !known { // a misspelt name would otherwise just grant nothing
				return fmt.Errorf("role %s: unknown permission %s", role.name, permName)
			}
		}
		roleIDs[role.name] = roleID
	}

	// Assign roles to users
	userRoles := seededUserRoles()
	for email, roleName := range userRoles {
		var userID int64
		err := tx.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, email).Scan(&userID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO user_roles (user_id, role_id)
			VALUES ($1, $2)
			ON CONFLICT DO NOTHING`, userID, roleIDs[roleName]); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// seededUserRoles maps each seeded user's email to its role name.
func seededUserRoles() map[string]string {
	return map[string]string{
		"admin@odyssey.local":      "admin",
		"manager@odyssey.local":    "manager",
		"accountant@odyssey.local": "finance user",
	}
}

func seededUserEmails() []string {
	emails := make([]string, 0, len(seededUserRoles()))
	for email := range seededUserRoles() {
		emails = append(emails, email)
	}
	return emails
}

// =============================================================================
// MASTER DATA
// =============================================================================

func seedMasterData(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Companies
	companies := []struct {
		code    string
		name    string
		address string
		taxID   string
	}{
		{"ODY-01", "PT Odyssey Utama", "Jl. Sudirman No. 100, Jakarta", "01.234.567.8-901.000"},
		{"ODY-02", "PT Odyssey Cabang", "Jl. Asia Afrika No. 50, Bandung", "02.345.678.9-012.000"},
	}
	for _, c := range companies {
		_, err := tx.Exec(ctx, `
			INSERT INTO companies (code, name, address, tax_id)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (code) DO NOTHING`, c.code, c.name, c.address, c.taxID)
		if err != nil {
			return err
		}
	}

	// Branches
	branches := []struct {
		companyCode string
		code        string
		name        string
		address     string
	}{
		{"ODY-01", "HQ-JKT", "Kantor Pusat Jakarta", "Jl. Sudirman No. 100, Jakarta"},
		{"ODY-01", "BR-SBY", "Cabang Surabaya", "Jl. Pemuda No. 45, Surabaya"},
		{"ODY-02", "BR-BDG", "Kantor Bandung", "Jl. Asia Afrika No. 50, Bandung"},
		{"ODY-02", "BR-SMG", "Cabang Semarang", "Jl. Pandanaran No. 20, Semarang"},
		{"MAIN", "HQ-MAIN", "Kantor Pusat Demo", "Jl. Demo No. 1, Jakarta"},
	}
	for _, b := range branches {
		_, err := tx.Exec(ctx, `
			INSERT INTO branches (company_id, code, name, address)
			SELECT c.id, $2, $3, $4 FROM companies c WHERE c.code = $1
			ON CONFLICT (code, company_id) DO NOTHING`, b.companyCode, b.code, b.name, b.address)
		if err != nil {
			return err
		}
	}

	// Warehouses
	warehouses := []struct {
		branchCode string
		code       string
		name       string
		address    string
	}{
		{"HQ-JKT", "WH-JKT-01", "Gudang Jakarta Pusat", "Jl. Industri No. 1, Jakarta"},
		{"BR-SBY", "WH-SBY-01", "Gudang Surabaya", "Jl. Margomulyo No. 10, Surabaya"},
		{"BR-BDG", "WH-BDG-01", "Gudang Bandung", "Jl. Soekarno Hatta No. 88, Bandung"},
		{"BR-SMG", "WH-SMG-01", "Gudang Semarang", "Jl. Siliwangi No. 55, Semarang"},
		{"HQ-MAIN", "WH-MAIN-01", "Gudang Utama Demo", "Jl. Demo Gudang No. 1, Jakarta"},
	}
	for _, w := range warehouses {
		_, err := tx.Exec(ctx, `
			INSERT INTO warehouses (branch_id, code, name, address)
			SELECT b.id, $2, $3, $4 FROM branches b WHERE b.code = $1
			ON CONFLICT (code, branch_id) DO NOTHING`, w.branchCode, w.code, w.name, w.address)
		if err != nil {
			return err
		}
	}

	// Units
	units := []struct {
		code string
		name string
	}{
		{"PCS", "Pieces"},
		{"BOX", "Box"},
		{"KG", "Kilogram"},
		{"LTR", "Liter"},
		{"MTR", "Meter"},
		{"SET", "Set"},
		{"PKT", "Packet"},
	}
	for _, u := range units {
		_, err := tx.Exec(ctx, `
			INSERT INTO units (code, name)
			VALUES ($1, $2)
			ON CONFLICT (code) DO NOTHING`, u.code, u.name)
		if err != nil {
			return err
		}
	}

	// Taxes
	taxes := []struct {
		code string
		name string
		rate float64
	}{
		{"PPN", "PPN 11%", 11.00},
		{"PPH23", "PPh 23 - 2%", 2.00},
		{"NO-TAX", "Tanpa Pajak", 0.00},
	}
	for _, t := range taxes {
		_, err := tx.Exec(ctx, `
			INSERT INTO taxes (code, name, rate)
			VALUES ($1, $2, $3)
			ON CONFLICT (code) DO NOTHING`, t.code, t.name, t.rate)
		if err != nil {
			return err
		}
	}

	// Categories
	categories := []struct {
		code     string
		name     string
		parentID *int
	}{
		{"ELEC", "Electronics", nil},
		{"OFFICE", "Office Supplies", nil},
		{"RAW", "Raw Materials", nil},
		{"COMP", "Computer & Laptop", nil},
		{"FURNITURE", "Furniture", nil},
	}
	for _, c := range categories {
		_, err := tx.Exec(ctx, `
			INSERT INTO categories (code, name, parent_id)
			VALUES ($1, $2, $3)
			ON CONFLICT (code, company_id) DO NOTHING`, c.code, c.name, c.parentID)
		if err != nil {
			return err
		}
	}

	// Suppliers
	suppliers := []struct {
		code    string
		name    string
		phone   string
		email   string
		address string
	}{
		{"SUP-001", "PT Elektronik Jaya", "021-5551234", "sales@elektronikjaya.co.id", "Jl. Mangga Dua No. 10, Jakarta"},
		{"SUP-002", "CV Kertas Makmur", "022-4445678", "order@kertasmakmur.com", "Jl. Braga No. 55, Bandung"},
		{"SUP-003", "PT Baja Sentosa", "031-3339999", "info@bajasentosa.co.id", "Jl. Rungkut Industri No. 15, Surabaya"},
		{"SUP-004", "UD Mebel Indah", "024-7778888", "sales@mebelindah.com", "Jl. Pandanaran No. 30, Semarang"},
		{"SUP-005", "PT Komputer Nusantara", "021-6662222", "info@komputernusantara.co.id", "Jl. Gunung Sahari No. 88, Jakarta"},
	}
	for _, s := range suppliers {
		_, err := tx.Exec(ctx, `
			INSERT INTO suppliers (code, name, phone, email, address, is_active)
			VALUES ($1, $2, $3, $4, $5, TRUE)
			ON CONFLICT (code, company_id) DO NOTHING`, s.code, s.name, s.phone, s.email, s.address)
		if err != nil {
			return err
		}
	}

	// Products
	products := []struct {
		sku          string
		name         string
		categoryCode string
		unitCode     string
		price        float64
		taxCode      string
	}{
		{"PRD-001", "Laptop ASUS VivoBook 14", "ELEC", "PCS", 8500000, "PPN"},
		{"PRD-002", "Monitor LG 24 inch", "ELEC", "PCS", 2500000, "PPN"},
		{"PRD-003", "Kertas HVS A4 70gr", "OFFICE", "BOX", 45000, "PPN"},
		{"PRD-004", "Pulpen Pilot G2", "OFFICE", "PKT", 35000, "PPN"},
		{"PRD-005", "Baja Plat 2mm", "RAW", "KG", 18000, "PPN"},
		{"PRD-006", "Keyboard Logitech K120", "COMP", "PCS", 175000, "PPN"},
		{"PRD-007", "Mouse Wireless Logitech", "COMP", "PCS", 250000, "PPN"},
		{"PRD-008", "Meja Kerja Executive", "FURNITURE", "PCS", 3500000, "PPN"},
		{"PRD-009", "Kursi Kantor Ergonomis", "FURNITURE", "PCS", 2800000, "PPN"},
		{"PRD-010", "Printer Epson L3150", "ELEC", "PCS", 3200000, "PPN"},
	}
	for _, p := range products {
		_, err := tx.Exec(ctx, `
			INSERT INTO products (sku, name, category_id, unit_id, price, tax_id, is_active)
			SELECT $1, $2, c.id, u.id, $5, t.id, TRUE
			FROM categories c, units u, taxes t
			WHERE c.code = $3 AND u.code = $4 AND t.code = $6
			ON CONFLICT (sku, company_id) DO NOTHING`, p.sku, p.name, p.categoryCode, p.unitCode, p.price, p.taxCode)
		if err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// =============================================================================
// ACCOUNTING
// =============================================================================

func seedAccounting(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Chart of Accounts
	accounts := []struct {
		code     string
		name     string
		accType  string
		parentID *int64
	}{
		// Assets
		{"1000", "ASET", "ASSET", nil},
		{"1100", "Kas dan Bank", "ASSET", nil},
		{"1110", "Kas", "ASSET", nil},
		{"1120", "Bank BCA", "ASSET", nil},
		{"1130", "Bank Mandiri", "ASSET", nil},
		{"1140", "Uang kartu dan QRIS dari kasir", "ASSET", nil},
		{"1200", "Piutang", "ASSET", nil},
		{"1210", "Piutang Usaha", "ASSET", nil},
		{"1220", "Piutang Karyawan", "ASSET", nil},
		{"1230", "PPN Masukan", "ASSET", nil},
		{"1240", "Uang Muka kepada Pemasok", "ASSET", nil},
		{"1300", "Persediaan", "ASSET", nil},
		{"1310", "Persediaan Barang Dagang", "ASSET", nil},
		{"1350", "Barang dalam Perjalanan", "ASSET", nil},
		{"1400", "Aset Tetap", "ASSET", nil},
		{"1410", "Peralatan Kantor", "ASSET", nil},
		{"1420", "Kendaraan", "ASSET", nil},
		// Liabilities
		{"2000", "KEWAJIBAN", "LIABILITY", nil},
		{"2100", "Hutang Lancar", "LIABILITY", nil},
		{"2110", "Hutang Usaha", "LIABILITY", nil},
		{"2120", "Hutang Pajak", "LIABILITY", nil},
		{"2130", "Hutang Gaji", "LIABILITY", nil},
		{"2140", "Barang Diterima Belum Ditagih", "LIABILITY", nil},
		{"2150", "Biaya Pengiriman Belum Ditagih", "LIABILITY", nil},
		{"2160", "Uang Muka Pelanggan", "LIABILITY", nil},
		// Equity
		{"3000", "EKUITAS", "EQUITY", nil},
		{"3100", "Modal Disetor", "EQUITY", nil},
		{"3200", "Laba Ditahan", "EQUITY", nil},
		{"3900", "Saldo Awal", "EQUITY", nil},
		// Revenue
		{"4000", "PENDAPATAN", "REVENUE", nil},
		{"4100", "Pendapatan Penjualan", "REVENUE", nil},
		{"4200", "Pendapatan Lain-lain", "REVENUE", nil},
		// Expenses
		{"5000", "BEBAN", "EXPENSE", nil},
		{"5100", "Beban Pokok Penjualan", "EXPENSE", nil},
		{"5200", "Beban Operasional", "EXPENSE", nil},
		{"5210", "Beban Gaji", "EXPENSE", nil},
		{"5220", "Beban Sewa", "EXPENSE", nil},
		{"5230", "Beban Listrik & Air", "EXPENSE", nil},
		{"5300", "Beban Administrasi", "EXPENSE", nil},
	}
	for _, a := range accounts {
		_, err := tx.Exec(ctx, `
			INSERT INTO accounts (code, name, type, is_active)
			VALUES ($1, $2, $3::account_type, TRUE)
			ON CONFLICT (code, company_id) DO NOTHING`, a.code, a.name, a.accType)
		if err != nil {
			return err
		}
	}

	// The months of this year and of the last one: in January there is still a December to work on.
	first := time.Date(time.Now().Year()-1, time.January, 1, 0, 0, 0, 0, time.UTC)
	for month := range 24 {
		startDate := first.AddDate(0, month, 0)
		endDate := startDate.AddDate(0, 1, -1)
		code := startDate.Format("2006-01")

		_, err := tx.Exec(ctx, `
			INSERT INTO periods (code, start_date, end_date, status)
			VALUES ($1, $2, $3, 'OPEN')
			ON CONFLICT (code) DO NOTHING`, code, startDate, endDate)
		if err != nil {
			return err
		}
	}

	// Seed accounting_periods linked to periods
	_, err = tx.Exec(ctx, `
		INSERT INTO accounting_periods (period_id, company_id, name, start_date, end_date, status, created_at, updated_at)
		SELECT p.id, c.id, p.code || '-' || c.code, p.start_date, p.end_date, 'OPEN', NOW(), NOW()
		FROM periods p
		CROSS JOIN companies c
		ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// =============================================================================
// CONSOLIDATION
// =============================================================================

func seedConsolidation(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Consol Group
	var groupID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO consol_groups (name, reporting_currency, fx_enabled)
		VALUES ('Odyssey Group', 'IDR', FALSE)
		ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name
		RETURNING id`).Scan(&groupID)
	if err != nil {
		return err
	}

	// Add all companies as members
	_, err = tx.Exec(ctx, `
		INSERT INTO consol_members (group_id, company_id, enabled)
		SELECT $1, c.id, TRUE FROM companies c
		ON CONFLICT (group_id, company_id) DO NOTHING`, groupID)
	if err != nil {
		return err
	}

	// Group-level accounts (simplified)
	groupAccounts := []struct {
		code    string
		name    string
		accType string
	}{
		{"G-1000", "Consolidated Assets", "ASSET"},
		{"G-2000", "Consolidated Liabilities", "LIABILITY"},
		{"G-3000", "Consolidated Equity", "EQUITY"},
		{"G-4000", "Consolidated Revenue", "REVENUE"},
		{"G-5000", "Consolidated Expenses", "EXPENSE"},
	}
	for _, ga := range groupAccounts {
		_, err := tx.Exec(ctx, `
			INSERT INTO consol_group_accounts (group_id, code, name, type)
			VALUES ($1, $2, $3, $4::account_type)
			ON CONFLICT (group_id, code) DO NOTHING`, groupID, ga.code, ga.name, ga.accType)
		if err != nil {
			return err
		}
	}

	// Map local accounts to group accounts by type
	_, err = tx.Exec(ctx, `
		INSERT INTO account_map (group_id, company_id, local_account_id, group_account_id)
		SELECT $1, cm.company_id, a.id, cga.id
		FROM consol_members cm
		JOIN accounts a ON TRUE
		JOIN consol_group_accounts cga ON cga.group_id = $1 AND cga.type = a.type
		WHERE cm.group_id = $1
		  AND a.code IN ('1100', '2100', '3100', '4100', '5100')
		ON CONFLICT (group_id, company_id, local_account_id) DO NOTHING`, groupID)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// =============================================================================
// PROCUREMENT
// =============================================================================

func seedProcurement(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Get references
	var supplierID, warehouseID, productID, taxID int64
	err = tx.QueryRow(ctx, `SELECT id FROM suppliers WHERE code = 'SUP-001' LIMIT 1`).Scan(&supplierID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // Skip if no suppliers
		}
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM warehouses WHERE code = 'WH-JKT-01' LIMIT 1`).Scan(&warehouseID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM products WHERE sku = 'PRD-001' LIMIT 1`).Scan(&productID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM taxes WHERE code = 'PPN' LIMIT 1`).Scan(&taxID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			taxID = 0
		}
	}

	// Purchase Orders
	pos := []struct {
		number   string
		status   string
		currency string
		note     string
	}{
		{"PO-202412-0001", "DRAFT", "IDR", "PO untuk kebutuhan kantor"},
		{"PO-202412-0002", "APPROVED", "IDR", "PO untuk restok"},
		{"PO-202412-0003", "CLOSED", "IDR", "PO sudah selesai"},
	}
	for _, po := range pos {
		var poID int64
		err := tx.QueryRow(ctx, `
			INSERT INTO pos (number, supplier_id, status, currency, note, company_id)
			VALUES ($1, $2, $3, $4, $5, (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = $6))
			ON CONFLICT (company_id, number) DO UPDATE SET number = EXCLUDED.number
			RETURNING id`, po.number, supplierID, po.status, po.currency, po.note, warehouseID).Scan(&poID)
		if err != nil {
			return err
		}

		// PO Lines
		_, err = tx.Exec(ctx, `
			INSERT INTO po_lines (po_id, product_id, qty, price, tax_id, note)
			SELECT $1, $2, 10, 8000000, $3, 'Item 1'
			WHERE NOT EXISTS (SELECT 1 FROM po_lines WHERE po_id = $1)`, poID, productID, taxID)
		if err != nil {
			return err
		}
	}

	// Goods Receipt Notes
	var approvedPOID int64
	err = tx.QueryRow(ctx, `SELECT id FROM pos WHERE number = 'PO-202412-0002' LIMIT 1`).Scan(&approvedPOID)
	if err == nil {
		var grnID int64
		err = tx.QueryRow(ctx, `
			INSERT INTO grns (number, po_id, supplier_id, warehouse_id, status, note, company_id)
			VALUES ('GRN-202412-0001', $1, $2, $3, 'POSTED', 'Barang diterima lengkap', (SELECT b.company_id FROM warehouses w JOIN branches b ON b.id = w.branch_id WHERE w.id = $3))
			ON CONFLICT (company_id, number) DO UPDATE SET number = EXCLUDED.number
			RETURNING id`, approvedPOID, supplierID, warehouseID).Scan(&grnID)
		if err != nil {
			return err
		}

		_, err = tx.Exec(ctx, `
			INSERT INTO grn_lines (grn_id, product_id, qty, unit_cost)
			SELECT $1, $2, 10, 8000000
			WHERE NOT EXISTS (SELECT 1 FROM grn_lines WHERE grn_id = $1)`, grnID, productID)
		if err != nil {
			return err
		}

		// AP Invoice
		var invoiceID int64
		err = tx.QueryRow(ctx, `
			INSERT INTO ap_invoices (number, supplier_id, grn_id, currency, subtotal, tax_amount, total, status, issued_at, due_at, created_by, company_id)
			SELECT 'INV-AP-202412-0001', $1, g.id, 'IDR', 80000000, 8800000, 88800000, 'POSTED', CURRENT_DATE, CURRENT_DATE + 30, 1, COALESCE(g.company_id, b.company_id)
			FROM grns g JOIN warehouses w ON w.id = g.warehouse_id JOIN branches b ON b.id = w.branch_id WHERE g.id = $2
			ON CONFLICT (number, company_id) DO UPDATE SET company_id = COALESCE(ap_invoices.company_id, EXCLUDED.company_id)
			RETURNING id`, supplierID, grnID).Scan(&invoiceID)
		if err != nil {
			return err
		}

		// AP Invoice Lines
		_, err = tx.Exec(ctx, `
			INSERT INTO ap_invoice_lines (ap_invoice_id, grn_line_id, product_id, description, quantity, unit_price, discount_pct, tax_pct, subtotal, tax_amount, total)
			SELECT $1, gl.id, gl.product_id, 'Item Seeded', gl.qty, gl.unit_cost, 0, 11, (gl.qty * gl.unit_cost), ((gl.qty * gl.unit_cost) * 0.11), ((gl.qty * gl.unit_cost) * 1.11)
			FROM grn_lines gl WHERE gl.grn_id = $2
			AND NOT EXISTS (SELECT 1 FROM ap_invoice_lines WHERE ap_invoice_id = $1)`, invoiceID, grnID)
		if err != nil {
			return err
		}

		// AP Payment (Partial)
		var paymentID int64
		err = tx.QueryRow(ctx, `
			INSERT INTO ap_payments (number, ap_invoice_id, amount, paid_at, method, note, created_by)
			VALUES ('PAY-AP-202412-0001', $1, 40000000, CURRENT_DATE, 'TRANSFER', 'Partial Payment Seed', 1)
			ON CONFLICT (number, company_id) DO UPDATE SET number = EXCLUDED.number
			RETURNING id`, invoiceID).Scan(&paymentID)
		if err != nil {
			return err
		}

		// Allocation
		_, err = tx.Exec(ctx, `
			INSERT INTO ap_payment_allocations (ap_payment_id, ap_invoice_id, amount)
			SELECT $1, $2, 40000000
			WHERE NOT EXISTS (SELECT 1 FROM ap_payment_allocations WHERE ap_payment_id = $1)`, paymentID, invoiceID)
		if err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// =============================================================================
// SALES
// =============================================================================

func seedSales(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Get admin user and first company
	var adminID, companyID int64
	err = tx.QueryRow(ctx, `SELECT id FROM users WHERE email = 'admin@odyssey.local' LIMIT 1`).Scan(&adminID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.Commit(ctx)
		}
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM companies ORDER BY id ASC LIMIT 1`).Scan(&companyID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.Commit(ctx)
		}
		return err
	}

	// Seed Customers (Phase 9 version with company_id)
	customers := []struct {
		code  string
		name  string
		email string
		phone string
	}{
		{"CUST-000001", "PT Maju Bersama", "purchasing@majubersama.co.id", "021-5550001"},
		{"CUST-000002", "CV Sukses Selalu", "order@suksesselalu.com", "022-5550002"},
		{"CUST-000003", "PT Sejahtera Abadi", "procurement@sejahteraabadi.co.id", "031-5550003"},
		{"CUST-000004", "UD Makmur Jaya", "sales@makmurjaya.com", "024-5550004"},
		{"CUST-000005", "PT Global Trade", "info@globaltrade.co.id", "021-5550005"},
	}
	for _, c := range customers {
		_, err := tx.Exec(ctx, `
			INSERT INTO customers (code, name, company_id, email, phone, country, is_active, created_by)
			VALUES ($1, $2, $3, $4, $5, 'ID', TRUE, $6)
			ON CONFLICT (company_id, code) DO NOTHING`, c.code, c.name, companyID, c.email, c.phone, adminID)
		if err != nil {
			return err
		}
	}

	// Get customer and product IDs
	var customerID, productID int64
	err = tx.QueryRow(ctx, `SELECT id FROM customers WHERE code = 'CUST-000001' AND company_id = $1 LIMIT 1`, companyID).Scan(&customerID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.Commit(ctx)
		}
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM products WHERE sku = 'PRD-001' LIMIT 1`).Scan(&productID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.Commit(ctx)
		}
		return err
	}

	// Quotations
	quotations := []struct {
		docNumber string
		status    string
		notes     string
	}{
		{"QUO-202412-0001", "DRAFT", "Quotation untuk kebutuhan kantor"},
		{"QUO-202412-0002", "APPROVED", "Quotation disetujui"},
		{"QUO-202412-0003", "CONVERTED", "Quotation sudah jadi SO"},
	}
	for _, q := range quotations {
		var quoID int64
		err := tx.QueryRow(ctx, `
			INSERT INTO quotations (doc_number, company_id, customer_id, quote_date, valid_until, status, currency, notes, created_by)
			VALUES ($1, $2, $3, CURRENT_DATE, CURRENT_DATE + 30, $4::quotation_status, 'IDR', $5, $6)
			ON CONFLICT (company_id, doc_number) DO UPDATE SET company_id = EXCLUDED.company_id, customer_id = EXCLUDED.customer_id
			RETURNING id`, q.docNumber, companyID, customerID, q.status, q.notes, adminID).Scan(&quoID)
		if err != nil {
			return err
		}

		// Quotation line
		_, err = tx.Exec(ctx, `
			INSERT INTO quotation_lines (quotation_id, product_id, description, quantity, uom, unit_price, discount_percent, tax_percent, tax_amount, line_total, line_order)
			SELECT $1, $2, 'Laptop ASUS VivoBook 14', 5, 'PCS', 8500000, 0, 11, 4675000, 47175000, 1
			WHERE NOT EXISTS (SELECT 1 FROM quotation_lines WHERE quotation_id = $1)`, quoID, productID)
		if err != nil {
			return err
		}
	}

	// Sales Orders
	salesOrders := []struct {
		docNumber string
		status    string
		notes     string
	}{
		{"SO-202412-0001", "DRAFT", "Sales Order draft"},
		{"SO-202412-0002", "CONFIRMED", "Sales Order dikonfirmasi"},
		{"SO-202412-0003", "PROCESSING", "Sales Order dalam proses pengiriman"},
	}
	for _, so := range salesOrders {
		var soID int64
		err := tx.QueryRow(ctx, `
			INSERT INTO sales_orders (doc_number, company_id, customer_id, order_date, expected_delivery_date, status, currency, notes, created_by)
			VALUES ($1, $2, $3, CURRENT_DATE, CURRENT_DATE + 7, $4::sales_order_status, 'IDR', $5, $6)
			ON CONFLICT (company_id, doc_number) DO UPDATE SET company_id = EXCLUDED.company_id, customer_id = EXCLUDED.customer_id
			RETURNING id`, so.docNumber, companyID, customerID, so.status, so.notes, adminID).Scan(&soID)
		if err != nil {
			return err
		}

		// SO line
		_, err = tx.Exec(ctx, `
			INSERT INTO sales_order_lines (sales_order_id, product_id, description, quantity, uom, unit_price, discount_percent, tax_percent, tax_amount, line_total, line_order)
			SELECT $1, $2, 'Laptop ASUS VivoBook 14', 5, 'PCS', 8500000, 0, 11, 4675000, 47175000, 1
			WHERE NOT EXISTS (SELECT 1 FROM sales_order_lines WHERE sales_order_id = $1)`, soID, productID)
		if err != nil {
			return err
		}
	}

	// Delivery Orders
	var confirmedSOID, warehouseID int64
	err = tx.QueryRow(ctx, `SELECT id FROM sales_orders WHERE doc_number = 'SO-202412-0002' LIMIT 1`).Scan(&confirmedSOID)
	if err == nil {
		// Get a warehouse for this company
		err = tx.QueryRow(ctx, `
			SELECT w.id FROM warehouses w 
			JOIN branches b ON w.branch_id = b.id 
			WHERE b.company_id = $1 LIMIT 1`, companyID).Scan(&warehouseID)
		if err == nil {
			var doID int64
			err = tx.QueryRow(ctx, `
				INSERT INTO delivery_orders (doc_number, company_id, sales_order_id, warehouse_id, customer_id, delivery_date, status, driver_name, vehicle_number, notes, created_by)
				VALUES ('DO-202412-00001', $1, $2, $3, $4, CURRENT_DATE, 'DRAFT'::delivery_order_status, 'Budi Santoso', 'B 1234 ABC', 'Pengiriman ke Jakarta', $5)
				ON CONFLICT (company_id, doc_number) DO UPDATE SET company_id = EXCLUDED.company_id, sales_order_id = EXCLUDED.sales_order_id, warehouse_id = EXCLUDED.warehouse_id, customer_id = EXCLUDED.customer_id
				RETURNING id`, companyID, confirmedSOID, warehouseID, customerID, adminID).Scan(&doID)
			if err != nil {
				return err
			}

			// Get SO line for DO line
			var soLineID int64
			err = tx.QueryRow(ctx, `SELECT id FROM sales_order_lines WHERE sales_order_id = $1 LIMIT 1`, confirmedSOID).Scan(&soLineID)
			if err == nil {
				_, err = tx.Exec(ctx, `
					INSERT INTO delivery_order_lines (delivery_order_id, sales_order_line_id, product_id, quantity_to_deliver, uom, unit_price, line_order)
					SELECT $1, $2, $3, 5, 'PCS', 8500000, 1
					WHERE NOT EXISTS (SELECT 1 FROM delivery_order_lines WHERE delivery_order_id = $1)`, doID, soLineID, productID)
				if err != nil {
					return err
				}
			}
		}
	}

	return tx.Commit(ctx)
}

// =============================================================================
// JOURNALS
// =============================================================================

func seedJournals(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// IDs
	var company1ID, company2ID, adminID int64
	var periodID int64
	var accBank, accRev, accExp, accRec, accPay int64

	_ = pool.QueryRow(ctx, "SELECT id FROM companies WHERE code = 'ODY-01'").Scan(&company1ID)
	_ = pool.QueryRow(ctx, "SELECT id FROM companies WHERE code = 'ODY-02'").Scan(&company2ID)
	_ = pool.QueryRow(ctx, "SELECT id FROM users WHERE email = 'admin@odyssey.local'").Scan(&adminID)

	// Get current period
	year, month, _ := time.Now().Date()
	periodCode := fmt.Sprintf("%d-%02d", year, month)
	_ = pool.QueryRow(ctx, "SELECT id FROM periods WHERE code = $1", periodCode).Scan(&periodID)

	// Get Accounts
	_ = pool.QueryRow(ctx, "SELECT id FROM accounts WHERE code = '1110'").Scan(&accBank) // Kas
	_ = pool.QueryRow(ctx, "SELECT id FROM accounts WHERE code = '4100'").Scan(&accRev)  // Sales
	_ = pool.QueryRow(ctx, "SELECT id FROM accounts WHERE code = '5200'").Scan(&accExp)  // Op Exp
	_ = pool.QueryRow(ctx, "SELECT id FROM accounts WHERE code = '1210'").Scan(&accRec)  // AR
	_ = pool.QueryRow(ctx, "SELECT id FROM accounts WHERE code = '2110'").Scan(&accPay)  // AP

	if periodID == 0 || accBank == 0 {
		// Data missing, skip
		return tx.Commit(ctx)
	}

	for _, j := range []struct {
		company       int64
		memo          string
		debit, credit int64
		amount        float64
		partner       *int64 // the other company of an intercompany sale
	}{
		{company1ID, "Sales Revenue", accRec, accRev, 11000000, nil},
		{company1ID, "Office Expense", accExp, accBank, 5000000, nil},
		{company1ID, "IC Sales to ODY-02", accRec, accRev, 20000000, &company2ID},
		{company2ID, "IC Purchase from ODY-01", accExp, accPay, 20000000, &company1ID},
	} {
		// Once: seeding again changes nothing.
		if _, err := tx.Exec(ctx, `
			WITH entry AS (
				INSERT INTO journal_entries (period_id, date, source_module, memo, status, posted_at, posted_by, company_id)
				SELECT $1, CURRENT_DATE, 'SEED', $2, 'POSTED', NOW(), $3, $4
				WHERE NOT EXISTS (SELECT 1 FROM journal_entries WHERE source_module = 'SEED' AND memo = $2)
				RETURNING id
			)
			INSERT INTO journal_lines (je_id, account_id, debit, credit, ic_party_id, dim_company_id)
			SELECT entry.id, l.account, l.debit, l.credit, $8, $4
			FROM entry, (VALUES ($5::bigint, $7::numeric, 0::numeric), ($6::bigint, 0, $7::numeric)) l(account, debit, credit)`,
			periodID, j.memo, adminID, j.company, j.debit, j.credit, j.amount, j.partner); err != nil {
			return fmt.Errorf("journal %q: %w", j.memo, err)
		}
	}
	return tx.Commit(ctx)
}

// =============================================================================
// ELIMINATIONS & VARIANCE
// =============================================================================

func seedEliminations(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var groupID, c1, c2, adminID int64
	_ = pool.QueryRow(ctx, "SELECT id FROM consol_groups LIMIT 1").Scan(&groupID)
	_ = pool.QueryRow(ctx, "SELECT id FROM companies WHERE code = 'ODY-01'").Scan(&c1)
	_ = pool.QueryRow(ctx, "SELECT id FROM companies WHERE code = 'ODY-02'").Scan(&c2)
	_ = pool.QueryRow(ctx, "SELECT id FROM users WHERE email = 'admin@odyssey.local'").Scan(&adminID)

	if groupID == 0 || c1 == 0 {
		return tx.Commit(ctx)
	}

	// Elimination Rule: IC Revenue vs IC Expense
	// In the journals, we used 4100 (Rev) and 5200 (Exp) for IC logic
	_, err = tx.Exec(ctx, `
		INSERT INTO elimination_rules (
			group_id, name, source_company_id, target_company_id, 
			account_src, account_tgt, is_active, created_by
		) SELECT $1, 'Eliminate IC Sales ODY-01 to ODY-02', $2, $3,
			'4100', '5200', TRUE, $4
		WHERE NOT EXISTS (SELECT 1 FROM elimination_rules WHERE group_id = $1)`, groupID, c1, c2, adminID)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func seedVariance(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var c1, adminID, rawPeriodID, rawPrevPeriodID, acctPeriodID, acctPrevPeriodID int64
	_ = pool.QueryRow(ctx, "SELECT id FROM companies WHERE code = 'ODY-01'").Scan(&c1)
	_ = pool.QueryRow(ctx, "SELECT id FROM users WHERE email = 'admin@odyssey.local'").Scan(&adminID)

	year, month, _ := time.Now().Date()
	periodCode := fmt.Sprintf("%d-%02d", year, month)
	_ = pool.QueryRow(ctx, "SELECT id FROM periods WHERE code = $1", periodCode).Scan(&rawPeriodID)

	// Previous month
	prevDate := time.Now().AddDate(0, -1, 0)
	prevCode := fmt.Sprintf("%d-%02d", prevDate.Year(), prevDate.Month())
	// Try to get prev, if not exists, use ignore
	_ = pool.QueryRow(ctx, "SELECT id FROM periods WHERE code = $1", prevCode).Scan(&rawPrevPeriodID)
	if rawPrevPeriodID == 0 {
		rawPrevPeriodID = rawPeriodID // fallback
	}

	if c1 == 0 || rawPeriodID == 0 {
		return tx.Commit(ctx)
	}

	_ = pool.QueryRow(ctx, "SELECT id FROM accounting_periods WHERE period_id = $1 AND company_id = $2", rawPeriodID, c1).Scan(&acctPeriodID)
	_ = pool.QueryRow(ctx, "SELECT id FROM accounting_periods WHERE period_id = $1 AND company_id = $2", rawPrevPeriodID, c1).Scan(&acctPrevPeriodID)

	if acctPeriodID == 0 {
		// Maybe accounting periods not seeded yet? fallback or return error
		// Logically accounting periods should be seeded in seedAccounting phase
		fmt.Println("Warning: Accounting period not found for variance seeding")
		return tx.Commit(ctx)
	}
	if acctPrevPeriodID == 0 {
		acctPrevPeriodID = acctPeriodID
	}

	// Variance Rule: Month over Month
	_, err = tx.Exec(ctx, `
		INSERT INTO variance_rules (
			company_id, name, comparison_type, base_period_id, compare_period_id,
			threshold_amount, threshold_percent, is_active, created_by
		) SELECT $1, 'Revenue Month-over-Month', 'PERIOD', $2, $3,
			1000000, 10.0, TRUE, $4
		WHERE NOT EXISTS (SELECT 1 FROM variance_rules WHERE company_id = $1)`, c1, acctPeriodID, acctPrevPeriodID, adminID)

	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// =============================================================================

func seedBoardPackTemplates(ctx context.Context, pool *pgxpool.Pool) error {
	const name = "Standard Executive Pack"
	var exists bool
	err := pool.QueryRow(ctx, `SELECT TRUE FROM board_pack_templates WHERE name = $1 LIMIT 1`, name).Scan(&exists)
	if err == nil {
		return nil // Already exists
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}

	var createdBy int64
	if err := pool.QueryRow(ctx, `SELECT id FROM users WHERE email = $1`, "admin@odyssey.local").Scan(&createdBy); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			if err := pool.QueryRow(ctx, `SELECT id FROM users ORDER BY id LIMIT 1`).Scan(&createdBy); err != nil {
				return err
			}
		} else {
			return err
		}
	}

	sections := []map[string]any{
		{"type": "EXEC_SUMMARY", "title": "Executive Summary"},
		{"type": "PL_SUMMARY", "title": "Profit & Loss"},
		{"type": "BS_SUMMARY", "title": "Balance Sheet"},
		{"type": "CASHFLOW_SUMMARY", "title": "Cashflow"},
		{"type": "TOP_VARIANCES", "title": "Top Variances", "options": map[string]any{"limit": 10}},
	}
	payload, err := json.Marshal(sections)
	if err != nil {
		return err
	}

	_, err = pool.Exec(ctx, `
		INSERT INTO board_pack_templates (name, description, sections, is_default, is_active, created_by)
		VALUES ($1,$2,$3,TRUE,TRUE,$4)`, name, "Default sections covering summary, PL, BS, cashflow, dan variance.", payload, createdBy)
	return err
}

// =============================================================================
// INVENTORY
// =============================================================================

func seedInventory(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Get Warehouse and Product for seeding
	var warehouseID, productID int64
	err = tx.QueryRow(ctx, `SELECT id FROM warehouses WHERE code = 'WH-JKT-01' LIMIT 1`).Scan(&warehouseID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.Commit(ctx)
		}
		return err
	}
	err = tx.QueryRow(ctx, `SELECT id FROM products WHERE sku = 'PRD-001' LIMIT 1`).Scan(&productID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return tx.Commit(ctx)
		}
		return err
	}

	// Create a dummy transaction
	now := time.Now()
	var txID int64
	err = tx.QueryRow(ctx, `
		INSERT INTO inventory_tx (code, tx_type, warehouse_id, posted_at, created_at)
		VALUES ('INV-SEED-001', 'IN', $1, $2, $2)
		ON CONFLICT (code) DO UPDATE SET posted_at = EXCLUDED.posted_at
		RETURNING id`, warehouseID, now).Scan(&txID)
	if err != nil {
		return err
	}

	// Create Stock Card Entry
	_, err = tx.Exec(ctx, `
		INSERT INTO inventory_cards (
			warehouse_id, product_id, tx_id, tx_code, tx_type, 
			qty_in, qty_out, balance_qty, unit_cost, balance_cost, 
			posted_at, note
		) SELECT $1, $2, $3, 'INV-SEED-001', 'IN', 
			100, 0, 100, 8500000, 8500000, 
			$4, 'Initial Seed Stock'
		WHERE NOT EXISTS (SELECT 1 FROM inventory_cards WHERE tx_id = $3)`,
		warehouseID, productID, txID, now)
	if err != nil {
		return err
	}

	// Create Balance
	_, err = tx.Exec(ctx, `
		INSERT INTO inventory_balances (warehouse_id, product_id, qty, avg_cost, updated_at)
		VALUES ($1, $2, 100, 8500000, $3)
		ON CONFLICT (warehouse_id, product_id) 
		DO NOTHING`,
		warehouseID, productID, now)
	if err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// =============================================================================
// LISTING FIXTURES
// =============================================================================

// seedListingFixtures gives every listing page at least one row.
//
// Without these, ten entities had no records at all: their listings rendered
// the empty-state branch, so the row templates were never executed and their
// detail pages could not be reached at all. Both gaps hid real template bugs.
//
// Each insert is individually tolerant of missing prerequisites - a fixture is
// skipped rather than failing the seed - because the tables it depends on are
// themselves conditional on earlier phases.
func seedListingFixtures(ctx context.Context, pool *pgxpool.Pool) error {
	var companyID, adminID, warehouseID, customerID, glAccountID int64
	// The active-company middleware defaults to the first company, so fixtures
	// must be created there for the authenticated E2E account to see them.
	_ = pool.QueryRow(ctx, "SELECT id FROM companies ORDER BY id LIMIT 1").Scan(&companyID)
	_ = pool.QueryRow(ctx, "SELECT id FROM users WHERE email = 'admin@odyssey.local'").Scan(&adminID)
	_ = pool.QueryRow(ctx, "SELECT id FROM warehouses ORDER BY id LIMIT 1").Scan(&warehouseID)
	_ = pool.QueryRow(ctx, "SELECT id FROM customers ORDER BY id LIMIT 1").Scan(&customerID)
	_ = pool.QueryRow(ctx, "SELECT id FROM accounts WHERE code = '1120' OR code LIKE '1%' OR type = 'ASSET' ORDER BY code LIMIT 1").Scan(&glAccountID)

	var accountingPeriodID int64
	_ = pool.QueryRow(ctx, "SELECT id FROM accounting_periods ORDER BY id LIMIT 1").Scan(&accountingPeriodID)

	if adminID == 0 {
		fmt.Println("  ! admin user missing, skipping listing fixtures")
		return nil
	}

	// Banking: give every seeded company an account and statement. The active
	// company can change between E2E sessions, so seeding only the first company
	// makes the statements route nondeterministic. bank_accounts carries no
	// unique constraint; the company/account-number predicate makes reruns safe.
	const seedBankAccountNumber = "1234567890"
	if glAccountID != 0 {
		rows, err := pool.Query(ctx, "SELECT id FROM companies ORDER BY id")
		if err != nil {
			return fmt.Errorf("list companies for bank fixtures: %w", err)
		}
		companyIDs := make([]int64, 0)
		for rows.Next() {
			var fixtureCompanyID int64
			if err := rows.Scan(&fixtureCompanyID); err != nil {
				rows.Close()
				return fmt.Errorf("scan company for bank fixtures: %w", err)
			}
			companyIDs = append(companyIDs, fixtureCompanyID)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("list companies for bank fixtures: %w", err)
		}
		rows.Close()

		for _, fixtureCompanyID := range companyIDs {
			if _, err := pool.Exec(ctx, `
				INSERT INTO bank_accounts (company_id, name, account_number, currency, gl_account_id, initial_balance)
				SELECT $1, 'BCA Operasional', $3, 'IDR', $2, 50000000
				WHERE NOT EXISTS (
					SELECT 1 FROM bank_accounts WHERE company_id = $1 AND account_number = $3
				)`, fixtureCompanyID, glAccountID, seedBankAccountNumber); err != nil {
				return fmt.Errorf("bank account for company %d: %w", fixtureCompanyID, err)
			}
			var bankAccountID int64
			if err := pool.QueryRow(ctx, `
				SELECT id FROM bank_accounts
				WHERE company_id = $1 AND account_number = $2
				ORDER BY id LIMIT 1`, fixtureCompanyID, seedBankAccountNumber).Scan(&bankAccountID); err != nil {
				return fmt.Errorf("find bank account for company %d: %w", fixtureCompanyID, err)
			}
			if _, err := pool.Exec(ctx, `
				INSERT INTO bank_statements (bank_account_id, statement_date, starting_balance, ending_balance, status)
				SELECT $1, CURRENT_DATE, 50000000, 62000000, 'DRAFT'
				WHERE NOT EXISTS (SELECT 1 FROM bank_statements WHERE bank_account_id = $1)`, bankAccountID); err != nil {
				return fmt.Errorf("bank statement for company %d: %w", fixtureCompanyID, err)
			}
		}
	}

	// Inventory: a stock take and an adjustment, both left in DRAFT so they
	// stay editable and do not disturb valuation.
	if warehouseID != 0 {
		if _, err := pool.Exec(ctx, `
			INSERT INTO inventory_stock_takes (number, warehouse_id, status, note, created_by)
			VALUES ('ST-SEED-0001', $1, 'DRAFT', 'Opname awal (seed)', $2)
			ON CONFLICT (number) DO NOTHING`, warehouseID, adminID); err != nil {
			return fmt.Errorf("stock take: %w", err)
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO inventory_adjustments (number, warehouse_id, status, note, created_by)
			VALUES ('ADJ-SEED-0001', $1, 'DRAFT', 'Penyesuaian awal (seed)', $2)
			ON CONFLICT (number) DO NOTHING`, warehouseID, adminID); err != nil {
			return fmt.Errorf("inventory adjustment: %w", err)
		}
	}

	// Accounts receivable: an invoice and a payment against it.
	if customerID != 0 {
		var invoiceID int64
		err := pool.QueryRow(ctx, `
			INSERT INTO ar_invoices (number, customer_id, currency, subtotal, total, status, due_at)
			VALUES ('INV-SEED-0001', $1, 'IDR', 12500000, 12500000, 'POSTED', NOW() + INTERVAL '30 days')
			ON CONFLICT (number, company_id) DO UPDATE SET subtotal = EXCLUDED.subtotal WHERE ar_invoices.subtotal = 0 AND ar_invoices.tax_amount = 0
			RETURNING id`, customerID).Scan(&invoiceID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("ar invoice: %w", err)
		}
		if invoiceID == 0 {
			_ = pool.QueryRow(ctx, "SELECT id FROM ar_invoices WHERE number = 'INV-SEED-0001'").Scan(&invoiceID)
		}
		if invoiceID != 0 {
			if _, err := pool.Exec(ctx, `
				INSERT INTO ar_payments (number, ar_invoice_id, amount, method, note)
				VALUES ('ARP-SEED-0001', $1, 5000000, 'TRANSFER', 'Pembayaran sebagian (seed)')
				ON CONFLICT (number, company_id) DO NOTHING`, invoiceID); err != nil {
				return fmt.Errorf("ar payment: %w", err)
			}
		}
	}

	if accountingPeriodID == 0 {
		fmt.Println("  ! no accounting period, skipping close/elimination/variance fixtures")
		return nil
	}

	// Period close run.
	if companyID != 0 {
		if _, err := pool.Exec(ctx, `
			INSERT INTO period_close_runs (company_id, period_id, status, created_by, notes)
			SELECT $1, $2, 'DRAFT', $3, 'Tutup buku percobaan (seed)'
			WHERE NOT EXISTS (
				SELECT 1 FROM period_close_runs WHERE company_id = $1 AND period_id = $2
			)`, companyID, accountingPeriodID, adminID); err != nil {
			return fmt.Errorf("period close run: %w", err)
		}
	}

	// Elimination run against the rule seeded earlier.
	var eliminationRuleID int64
	_ = pool.QueryRow(ctx, "SELECT id FROM elimination_rules ORDER BY id LIMIT 1").Scan(&eliminationRuleID)
	if eliminationRuleID != 0 {
		if _, err := pool.Exec(ctx, `
			INSERT INTO elimination_runs (period_id, rule_id, status, created_by)
			SELECT $1, $2, 'DRAFT', $3
			WHERE NOT EXISTS (
				SELECT 1 FROM elimination_runs WHERE period_id = $1 AND rule_id = $2
			)`, accountingPeriodID, eliminationRuleID, adminID); err != nil {
			return fmt.Errorf("elimination run: %w", err)
		}
	}

	// Variance snapshot against the rule seeded earlier.
	var varianceRuleID, varianceSnapshotID int64
	_ = pool.QueryRow(ctx, "SELECT id FROM variance_rules ORDER BY id LIMIT 1").Scan(&varianceRuleID)
	if varianceRuleID != 0 {
		if _, err := pool.Exec(ctx, `
			-- payload is decoded straight into []VarianceRow, so it must be a
			-- JSON array; an object here makes the detail page fail to load.
			INSERT INTO variance_snapshots (rule_id, period_id, status, generated_at, generated_by, payload)
			SELECT $1, $2, 'READY', NOW(), $3, '[]'::JSONB
			WHERE NOT EXISTS (
				SELECT 1 FROM variance_snapshots WHERE rule_id = $1 AND period_id = $2
			)`, varianceRuleID, accountingPeriodID, adminID); err != nil {
			return fmt.Errorf("variance snapshot: %w", err)
		}
		_ = pool.QueryRow(ctx, "SELECT id FROM variance_snapshots ORDER BY id LIMIT 1").Scan(&varianceSnapshotID)
	}

	// Board pack against the template seeded earlier.
	var templateID int64
	_ = pool.QueryRow(ctx, "SELECT id FROM board_pack_templates ORDER BY id LIMIT 1").Scan(&templateID)
	if templateID != 0 && companyID != 0 {
		var id int64
		err := pool.QueryRow(ctx, `
			INSERT INTO board_packs (company_id, period_id, template_id, variance_snapshot_id, status, generated_at, generated_by, page_count)
			SELECT $1, $2, $3, NULLIF($4, 0), 'READY', NOW(), $5, 1
			WHERE NOT EXISTS (
				SELECT 1 FROM board_packs WHERE company_id = $1 AND period_id = $2 AND template_id = $3
			) RETURNING id`, companyID, accountingPeriodID, templateID, varianceSnapshotID, adminID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		content := sample.PDF("Paket laporan dewan / Board pack", "Buat paket dengan angka sebenarnya di /board-packs. / Make one with real figures at /board-packs.")
		var path string
		if err == nil {
			path, err = sample.BoardPack(id, content)
		}
		if err == nil {
			_, err = pool.Exec(ctx, `UPDATE board_packs SET file_path = $2, file_size = $3 WHERE id = $1`, id, path, len(content))
		}
		if err != nil {
			return fmt.Errorf("board pack: %w", err)
		}
	}

	return nil
}
