# Odyssey ERP: Role-Based Access Control (RBAC)

## Overview

This document describes the Role-Based Access Control (RBAC) system in Odyssey ERP. The system provides granular access control for all modules, ensuring proper segregation of duties and security compliance.

**Permissions are catalogued module-by-module:**

Who gives roles, changes accounts and reviews access is described in
[People, roles and access reviews](../guides/access-administration.md). Newer-module role
templates, complete separation-of-duties coverage, and the target role matrix remain
planned in the [`Reporting and Administration Depth Execution Plan`](../guides/reporting-administration-depth-plan.md).

| Module | Catalog |
|--------|---------|
| Sales & Delivery | See below (default permissions & roles) |
| Finance | [Finance operations](../guides/accounting.md) |
| Procurement | [Procurement SOP](../guides/procurement.md) |
| Inventory | [Inventory Integration](inventory.md) |

## Architecture

### Permission Structure

Permissions follow a hierarchical naming convention:

```
<module>.<entity>.<action>
```

Examples:
- `sales.customer.view` - View customer records
- `delivery.order.create` - Create delivery orders
- `sales.quotation.approve` - Approve quotations

### Modules

1. **Sales Module** - Customer management, quotations, and sales orders
2. **Delivery Module** - Delivery order processing and fulfillment

## Default Deny

Every route needs a signed-in user unless it is on the public list in
`internal/app/access.go`: sign-in, the landing and legal pages, static files,
the health check, portal invitations, and endpoints that authenticate a system
by API key, provider signature or `METRICS_TOKEN`. An anonymous page view is
sent to the sign-in form; anything else gets 401. Company data also needs an
active company.

`cmd/odyssey/access_sweep_integration_test.go` calls every registered route
under every release profile, once anonymously and once as a user whose role
holds nothing. A new route that answers either of them fails the build until it
gets a permission, or an entry in that file saying why it needs none.

An administrator created by `cmd/bootstrap-admin`, and the development seed's
`admin` role, hold every permission in `shared.AllPermissionNames` plus those
defined only by migrations. Run `cmd/bootstrap-admin` again after an upgrade to
pick up new ones; it does not change the password unless told to.

| Routes | View | Change |
|--------|------|--------|
| `/accounting`, `/finance/banking` | `finance.gl.view` | `finance.gl.edit` |
| `/finance/treasury` | `finance.payment.view` | `finance.payment.propose`, `.approve`, `.export`, `.execute` per step |
| `/finance/forecasting` | `finance.forecast.view` | `finance.forecast.manage` |
| `/logistics/carriers` | `logistics.carrier.view` | `logistics.carrier.manage` |
| `/logistics/fleet`, `/logistics/vehicles`, `/logistics/fleets`, `/logistics/drivers` | `logistics.fleet.view` | `logistics.fleet.manage` |
| `/logistics/trips`, `/logistics/shipments` | `logistics.plan.view`, or `logistics.freight.manage` | `logistics.plan.manage`; that a trip left, arrived or is back `logistics.dispatch.manage`; its costs `logistics.freight.manage` or `logistics.dispatch.manage` |
| `/logistics/freight`, `/logistics/rate-cards`, `/api/freight` | `logistics.freight.view` | `logistics.freight.manage`; posting a charge and undoing that `finance.gl.edit`; entering the bill `finance.ap.create` |
| `/procurement/pos/{id}/trace` | `procurement.view` | none |
| `/distribution/loads` | `distribution.loads.view` or `distribution.routes.view` | `distribution.loads.create`, `.dispatch`, and for the order of the stops `distribution.routes.create` or, to have one suggested, `distribution.routes.optimize`; what is on a load also needs the permission of its own page: `delivery.order.ship` and `.complete`, `distribution.transfers.dispatch` and `.receive` |
| `/distribution/planning/rules` | `distribution.planning.view` | `distribution.planning.manage` |
| `/distribution/transfers` | `distribution.transfers.view` | one permission per duty; approving a transfer is `distribution.transfers.approve`, writing off what never arrived `distribution.transfers.close` |
| `/report` | `report.view` | `report.view` |
| `/jobs`, `/metrics` | `system.operations.view` | none |
| `/settings/integrations` | `org.view` | `org.edit` |

## Permission Catalog

### Customer Permissions

| Permission | Description | Use Case |
|------------|-------------|----------|
| `sales.customer.view` | View customer records | Access customer list and details |
| `sales.customer.create` | Create new customers | Register new customers |
| `sales.customer.edit` | Edit customer information | Update customer details, credit limits |
| `sales.customer.delete` | Deactivate and reactivate customers (customers are never deleted) | Guards `POST /sales/customers/{id}/deactivate` and `/reactivate` |

### Quotation Permissions

| Permission | Description | Use Case |
|------------|-------------|----------|
| `sales.quotation.view` | View sales quotations | Access quotation list and details |
| `sales.quotation.create` | Create new quotations | Draft quotations for customers |
| `sales.quotation.edit` | Edit draft quotations | Modify quotation lines and prices |
| `sales.quotation.approve` | Approve submitted quotations | Authorize quotations for conversion |
| `sales.quotation.reject` | Reject quotations (enforced; granted by `000137` to roles holding `sales.quotation.approve`) | Decline quotations with reasons |
| `sales.quotation.convert` | Convert quotations to sales orders (enforced together with `sales.order.create`; granted by `000137` to roles holding `sales.order.create`) | Generate SO from approved quotations |

### Sales Order Permissions

| Permission | Description | Use Case |
|------------|-------------|----------|
| `sales.order.view` | View sales orders | Access sales order list and details |
| `sales.order.create` | Create new sales orders | Create direct sales orders |
| `sales.order.edit` | Edit draft sales orders | Modify order lines and details |
| `sales.order.confirm` | Confirm sales orders (enforced; granted by `000137` to roles holding `sales.order.edit`) | Lock orders for fulfillment |
| `sales.order.cancel` | Cancel sales orders (enforced; granted by `000137` to roles holding `sales.order.edit`) | Cancel orders with reasons |
| `sales.order.credit` | Confirm an order of somebody else that exceeds the credit limit of the customer (`000197`; administrators only at first) | Give to whoever answers for credit |

### Delivery Order Permissions

| Permission | Description | Use Case |
|------------|-------------|----------|
| `delivery.order.view` | View delivery orders | Access delivery order list and details |
| `delivery.order.create` | Create new delivery orders | Create DOs from sales orders |
| `delivery.order.edit` | Edit draft delivery orders | Modify delivery lines and quantities |
| `delivery.order.confirm` | Confirm delivery orders for picking | Authorize picking operations |
| `delivery.order.ship` | Mark delivery orders as shipped | Record shipment with tracking |
| `delivery.order.complete` | Complete delivery orders | Finalize delivery and update inventory |
| `delivery.order.cancel` | Cancel delivery orders | Cancel unfulfilled deliveries |
| `delivery.order.print` | Print packing lists and delivery documents (reserved — declared and granted, not yet enforced by any route) | Generate delivery documentation |

### Delivery Return Permissions

Declared in `internal/shared/authz_sales_delivery.go`; created by migration
`000040` and granted there to `Admin`, `Sales Manager` and `Warehouse Staff`
(`000052` also grants them to administrators).

| Permission | Enforced route (under `/delivery`) |
|------------|-------------------------------------|
| `delivery.return.view` | `GET /returns/{returnID}` |
| `delivery.return.create` | `GET /{id}/returns/new`, `POST /{id}/returns` |
| `delivery.return.post` | `POST /returns/{returnID}/confirm` |
| `delivery.return.void` | `POST /returns/{returnID}/cancel` |

### Accounts Receivable Permissions

Declared in `internal/shared/authz_finance.go` and enforced in
`internal/ar/handler.go`. All AR routes (invoices, payments, aging, customer
statement, credit notes) are company-scoped: they read the session user and
active company, answer 401 without them, and treat another company's records as
not found.

| Permission | Enforced routes (under `/finance/ar`) |
|------------|----------------------------------------|
| `finance.ar.view` | Invoice list, new-invoice form, invoice detail, payment list and form, aging, customer statement |
| `finance.ar.edit` | Create invoice (including from a delivery order), record payment, post, void, email and pay-online on an invoice |
| `finance.ar.credit_note.view` | Credit-note list, detail and PDF |
| `finance.ar.credit_note.create` | `POST /credit-notes/from-return/{returnID}` |
| `finance.ar.credit_note.post` | `POST /credit-notes/{id}/post` |
| `finance.ar.credit_note.void` | `POST /credit-notes/{id}/void` |

`finance.ar.view` and `finance.ar.edit` are not created by a migration; the seed
scripts (`scripts/seed/main.go`, the staging prerequisites and the realistic
seed) create and grant them. The credit-note permissions come from migration
`000040` (`Admin`, `Finance Manager`, `Sales Manager`) and `000052`
(administrators). The `finance.ar.create`, `finance.ar.post`, `finance.ar.void`
and `finance.ar.payment` rows added by `000022` are not checked by any route; see
the [v0.9.0 corrections](../releases/v0.9.0.md).

### Finance Automation Permissions

| Permission | Description |
|------------|-------------|
| `finance.automation.manage` | Manage company automation settings and feature flags |
| `finance.bank_feed.manage` | Manage bank-feed connections and synchronization |
| `finance.forecast.view` / `finance.forecast.manage` | View or manage cash forecasts and adjustments |
| `finance.payment.propose` | Create or revise payment proposals |
| `finance.payment.approve` | Approve or reject payment proposals |
| `finance.payment.export` / `finance.payment.execute` | Export instructions or submit/confirm execution |
| `procurement.p2p_exception.view` / `procurement.p2p_exception.resolve` | View or resolve P2P matching exceptions |
| `fixedassets.location.manage` | Manage asset locations and custody |
| `fixedassets.transfer.manage` | Manage asset transfers |
| `fixedassets.maintenance.manage` | Manage maintenance work |
| `fixedassets.warranty.manage` | Manage warranties and claims |

Payment workflows enforce maker-checker and executor separation at batch action time.
An emergency administrator may hold several permissions, but cannot bypass an enabled
company separation policy by acting as the proposer, approver, and executor of the
same batch.

## Default Roles

The system includes three pre-configured roles for common organizational structures:

### 1. Sales Manager

**Purpose:** Full access to all sales and delivery operations with supervisory capabilities.

**Permissions:**
- All customer permissions (view, create, edit, delete)
- All quotation permissions (view, create, edit, approve, reject, convert)
- All sales order permissions (view, create, edit, confirm, cancel)
- All delivery order permissions (view, create, edit, confirm, ship, complete, cancel, print)
- Delivery return permissions (view, create, post, void) and AR credit-note permissions (view, create, post, void), granted by `000040`

**Typical Users:** Sales Directors, Sales Managers, Operations Managers

### 2. Sales Staff

**Purpose:** Basic sales operations without approval rights. Since `000137` this role also holds the order confirm/cancel and quotation convert permissions, because it already held `sales.order.edit` and `sales.order.create`, the guards those routes used before.

**Permissions:**
- `sales.customer.view`
- `sales.customer.create`
- `sales.quotation.view`
- `sales.quotation.create`
- `sales.quotation.edit`
- `sales.order.view`
- `sales.order.create`
- `sales.order.edit`
- `sales.order.confirm` (via `000137`)
- `sales.order.cancel` (via `000137`)
- `sales.quotation.convert` (via `000137`)

**Typical Users:** Sales Representatives, Account Executives, Sales Coordinators

### 3. Warehouse Staff

**Purpose:** Warehouse and delivery operations focused on fulfillment.

**Permissions:**
- `delivery.order.view`
- `delivery.order.confirm`
- `delivery.order.ship`
- `delivery.order.complete`
- `delivery.order.print`
- `delivery.return.view`, `delivery.return.create`, `delivery.return.post`, `delivery.return.void` (via `000040`)

**Typical Users:** Warehouse Workers, Shipping Clerks, Logistics Coordinators

## Implementation

### Database Schema

Permissions are stored in the `permissions` table:

```sql
CREATE TABLE permissions (
    id BIGSERIAL PRIMARY KEY,
    name TEXT NOT NULL UNIQUE,
    description TEXT
);
```

Role-permission mappings are stored in `role_permissions`:

```sql
CREATE TABLE role_permissions (
    role_id BIGINT NOT NULL REFERENCES roles(id) ON DELETE CASCADE,
    permission_id BIGINT NOT NULL REFERENCES permissions(id) ON DELETE CASCADE,
    PRIMARY KEY (role_id, permission_id)
);
```

### Code Constants

All permissions are defined as constants in `internal/shared/authz_sales_delivery.go`:

```go
const (
    PermCustomerView   = "sales.customer.view"
    PermCustomerCreate = "sales.customer.create"
    // ... etc
)
```

Helper functions are provided:
- `SalesScopes()` - Returns all sales permissions
- `DeliveryScopes()` - Returns all delivery permissions
- `AllSalesDeliveryScopes()` - Returns combined list

### Middleware Usage

Handlers use RBAC middleware for authorization:

```go
// Require ANY of the listed permissions
r.Group(func(r chi.Router) {
    r.Use(h.rbac.RequireAny(shared.PermDeliveryOrderView))
    r.Get("/delivery-orders", h.listDeliveryOrders)
})

// Require ALL of the listed permissions
r.Group(func(r chi.Router) {
    r.Use(h.rbac.RequireAll(shared.PermDeliveryOrderConfirm))
    r.Post("/delivery-orders/{id}/confirm", h.confirmDeliveryOrder)
})
```

## Setup Instructions

### 1. Run Migration

Apply the permissions migration:

```bash
migrate -path ./migrations -database "postgres://..." up
```

This will:
- Create all 23 sales and delivery permissions
- Create 3 default roles (Sales Manager, Sales Staff, Warehouse Staff)
- Assign appropriate permissions to each role
- Create a verification view `v_sales_delivery_permissions`

### 2. Verify Permissions

Check that permissions were created:

```sql
SELECT name, description 
FROM permissions 
WHERE name LIKE 'sales.%' OR name LIKE 'delivery.%'
ORDER BY name;
```

View role-permission assignments:

```sql
SELECT * FROM v_sales_delivery_permissions
ORDER BY role_name, module, permission_name;
```

### 3. Assign Roles to Users

Assign roles to users using the RBAC service:

```sql
-- Assign "Sales Manager" role to user ID 5
INSERT INTO user_roles (user_id, role_id)
SELECT 5, id FROM roles WHERE name = 'Sales Manager';

-- Assign "Warehouse Staff" role to user ID 10
INSERT INTO user_roles (user_id, role_id)
SELECT 10, id FROM roles WHERE name = 'Warehouse Staff';
```

Or through the Go service:

```go
err := rbacService.AssignRoleToUser(ctx, userID, roleID)
```

#### Create users in the web UI

Users with `users.edit` can create accounts at **Users > New** (`/users/new`):

- The administrator sets the initial password. Minimum 12 characters, maximum
  72 bytes. No invite email is sent and the user is not forced to change it.
- The new user gets the chosen role and access to the creator's active company
  only.
- The creator can assign only roles whose permissions they already hold.
- Roles listed in `RBAC_GLOBAL_ROLES` (which see every company) can never be
  assigned from this form and are not offered in it.
- The email is stored exactly as typed. Login matches case-sensitively and the
  address is not lowercased, so enter it with the same spelling the user will
  use to sign in.
- `cmd/bootstrap-admin` remains the way to create the first administrator.

### 4. Test Access Control

Verify that permissions are enforced:

```bash
# User with delivery.order.view can access list
curl -H "Cookie: session=..." http://localhost:8080/delivery-orders

# User without delivery.order.create gets 403
curl -X POST -H "Cookie: session=..." http://localhost:8080/delivery-orders
```

## Permission Matrix

### Read-Only User

Minimal view-only access:

- ✅ `sales.customer.view`
- ✅ `sales.quotation.view`
- ✅ `sales.order.view`
- ✅ `delivery.order.view`

### Standard Sales User

Can create and edit, but not approve or confirm:

- ✅ `sales.customer.view`, `sales.customer.create`, `sales.customer.edit`
- ✅ `sales.quotation.view`, `sales.quotation.create`, `sales.quotation.edit`
- ✅ `sales.order.view`, `sales.order.create`, `sales.order.edit`
- ❌ `sales.quotation.approve`, `sales.order.confirm`

### Fulfillment User

Can process deliveries but not create sales:

- ✅ `sales.order.view` (to see what needs fulfillment)
- ✅ All `delivery.order.*` permissions
- ❌ `sales.order.create`, `sales.order.edit`

### Admin User

Full access to all operations:

- ✅ All permissions in both modules

## Best Practices

### Segregation of Duties

1. **Separate Sales and Approval** - Sales staff should not approve their own quotations
2. **Separate Order Creation and Confirmation** - Different users should create vs. confirm orders
3. **Warehouse Independence** - Warehouse staff should not modify sales order quantities

### Permission Granularity

- Use `RequireAny()` for OR logic (e.g., view from multiple modules)
- Use `RequireAll()` for AND logic (e.g., both read and write needed)
- Prefer specific permissions over wildcard grants

### Role Design

- Create roles based on job functions, not individual users
- Keep roles simple and focused
- Use role hierarchies for complex organizations
- Document role purpose and typical users

### Audit Trail

All permission-protected actions are logged:
- User ID and username
- Action performed
- Timestamp
- Entity affected
- Result (success/failure)

## Troubleshooting

### User Gets 403 Forbidden

**Symptom:** User receives HTTP 403 when accessing a page

**Possible Causes:**
1. User not logged in (session expired)
2. User has no roles assigned
3. User's roles lack required permission
4. Permission name mismatch (check constants)

**Resolution:**
```sql
-- Check user's effective permissions
SELECT p.name 
FROM user_roles ur
JOIN role_permissions rp ON rp.role_id = ur.role_id
JOIN permissions p ON p.id = rp.permission_id
WHERE ur.user_id = <user_id>;
```

### Permission Not Found

**Symptom:** "Permission not found" error in logs

**Resolution:**
1. Verify migration was applied: `SELECT * FROM permissions WHERE name = 'delivery.order.view'`
2. Check constant spelling: `shared.PermDeliveryOrderView`
3. Re-run migration if needed

### Role Assignment Fails

**Symptom:** Cannot assign role to user

**Resolution:**
1. Verify role exists: `SELECT * FROM roles WHERE name = 'Sales Manager'`
2. Check user exists: `SELECT * FROM users WHERE id = <user_id>`
3. Verify no constraint violations in `user_roles`

## Migration

### From String Literals to Constants

If you previously used string literals in handlers:

```go
// Before
r.Use(h.rbac.RequireAny("delivery.order.view"))

// After
r.Use(h.rbac.RequireAny(shared.PermDeliveryOrderView))
```

### Custom Permission Setup

To create custom roles beyond the defaults:

```sql
-- Create custom role
INSERT INTO roles (name, description)
VALUES ('Regional Manager', 'Regional sales oversight');

-- Get role and permission IDs
SELECT id FROM roles WHERE name = 'Regional Manager';
SELECT id FROM permissions WHERE name = 'sales.quotation.approve';

-- Assign permissions
INSERT INTO role_permissions (role_id, permission_id)
VALUES (<role_id>, <permission_id>);
```

## API Reference

### Go Functions

**Check User Permissions:**
```go
perms, err := rbacService.EffectivePermissions(ctx, userID)
```

**Assign Role:**
```go
err := rbacService.AssignRoleToUser(ctx, userID, roleID)
```

**Create Permission:**
```go
perm, err := rbacService.CreatePermission(ctx, name, description)
```

### SQL Queries

**List User Roles:**
```sql
SELECT r.name, r.description
FROM user_roles ur
JOIN roles r ON r.id = ur.role_id
WHERE ur.user_id = ?;
```

**Check Permission:**
```sql
SELECT EXISTS(
    SELECT 1
    FROM user_roles ur
    JOIN role_permissions rp ON rp.role_id = ur.role_id
    JOIN permissions p ON p.id = rp.permission_id
    WHERE ur.user_id = ? AND p.name = ?
);
```

## Workspace company scope

Permissions (above) decide what a user may do; the workspace company scope
decides which companies the user may work in. From `v0.10.0-rc.11`:

- A user may select the companies of their **active**
  `rbac_user_role_assignments` rows (company-wide or branch-scoped;
  `valid_from <= NOW()` and `valid_to` NULL or in the future).
- `RBAC_GLOBAL_ROLES` (environment, comma separated, case-insensitive, default
  empty) lists role names whose holders, through `user_roles`, see every
  company. Set it only for deliberately cross-company roles; the startup log
  line `rbac global roles` shows the effective list.
- `/api/me` returns the scoped `companies`, `activeCompanyID` (`0` when the
  user has no company) and `releaseProfile`. `/company/select` refuses a
  company outside the list.
- Company-scoped route groups answer `403` to a signed-in user without an
  active company.
- `cmd/bootstrap-admin` and the dev seed grant company-wide assignments in
  every existing company. Roles are given and ended on the pages described in
  [People, roles and access reviews](../guides/access-administration.md), which
  keep both tables together. Where only SQL is at hand, a role that is revoked has
  to end in `rbac_user_role_assignments` (`valid_to = NOW()`) and be deleted from
  `user_roles`. The worker only deletes the rows there that the pages wrote
  (`from_company`); those of `bootstrap-admin`, the seeds and the operator stay.

Upgrade steps for existing users (backfill, revoked legacy roles, evidence) are
in the [tenancy scope rollout runbook](../releases/v0.10-tenancy-scope-rollout.md).

## Security Considerations

1. **Session Management** - All RBAC checks require valid session
2. **Permission Caching** - Permissions are not cached; checked on each request
3. **SQL Injection** - All queries use parameterized statements
4. **Audit Logging** - All authorization failures are logged
5. **Least Privilege** - Grant minimum permissions needed for job function

## Future Enhancements

- [ ] Row-level security (company/branch filtering)
- [ ] Time-based permissions (temporary access grants)
- [ ] Permission delegation (acting on behalf of another user)
- [ ] Dynamic permission evaluation (based on document state)
- [ ] Permission request workflow
- [ ] Role templates and quick-start wizards
- [ ] Permission analytics and reporting

## References

- RBAC Middleware: `internal/rbac/middleware.go`
- Permission Constants: `internal/shared/authz_sales_delivery.go`
- Migration: `migrations/000013_phase9_permissions.up.sql`
- Handler Implementation: `internal/delivery/orders/handler.go`
- Database Schema: `migrations/000001_init.up.sql` (RBAC tables)

**Document Owner:** Engineering Team
**Last Verified:** 2026-08-02
**Review Trigger:** Changes to roles, permission constants, or route protection.
