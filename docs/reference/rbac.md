# Odyssey ERP: Role-Based Access Control (RBAC)

## Overview

This document describes the Role-Based Access Control (RBAC) system in Odyssey ERP. The system provides granular access control for all modules, ensuring proper segregation of duties and security compliance.

**Permissions are catalogued module-by-module:**

Who gives roles, changes accounts and reviews access is described in
[People, roles and access reviews](../guides/access-administration.md).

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
| `/getting-started` | one of `finance.gl.edit`, `finance.period.close`, `master.edit`, `tax.config.manage`, `users.edit` | the right of the step |
| `/accounting/opening` | `finance.gl.view`; the part for leave `hr.leave.admin` | `finance.gl.edit`; posting by somebody else than who changed the draft last; letting one person do both also `org.edit` |
| `/masterdata/import` | `master.import`, and the rights of the forms of what is imported ([guide](../guides/starting-a-company.md#who-may)) | the same |
| `/report` | `report.view` | `report.view` |
| `/reports` | `report.run`, and the permission of the data ([guide](../guides/reports.md)) | sharing `report.share`; timetables `report.schedule.manage`; the settings `report.settings.manage` |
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
| `sales.price.manage` | Write price lists and choose whose they are (`000301`; administrators only at first; not in `v0.10-core`) | Give to whoever decides about prices |
| `sales.price.override` | Type another price or a discount into a quotation or an order (`000301` gives it to roles that may write them; not in `v0.10-core`) | Take away where the price lists decide |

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
| `finance.ar.view`, `finance.ar.edit` | [Advances](../guides/advances.md) of customers under `/finance/ar/advances`: seeing them, and recording, using and paying them back |
| `finance.ar.credit_note.view` | Credit-note list, detail and PDF |
| `finance.ar.credit_note.create` | `POST /credit-notes/from-return/{returnID}`, `POST /invoices/{id}/credit-note` for invoices from the opening balances |
| `finance.ar.credit_note.post` | `POST /credit-notes/{id}/post` |
| `finance.ar.credit_note.void` | `POST /credit-notes/{id}/void` |

Advances to suppliers are under `/finance/ap/advances`: `finance.ap.view` sees them, `finance.ap.payment` uses them, takes a
use back and records money that came back, and `finance.ap.advance` (migration `000305`, administrators only) records new
ones, as no invoice backs that money. `/accounting/advances` takes `finance.gl.view`, and `finance.gl.edit` to change.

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
| `finance.forecast.view` / `finance.forecast.manage` | View or manage cash forecasts and adjustments; both show the total of each payroll run, and managing with `finance.gl.view` links payments to rows of bank statements |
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

## Separation of duties and role templates

Not under `v0.10-core`. Which duties should not meet in one person, and what roles could look
like, stands in `internal/access/duties.go` and `templates.go`; how both are used is in
[People, roles and access reviews](../guides/access-administration.md#separation-of-duties).

<!-- templates: written by TestTemplatesAreDocumented -->
| Duties that check each other | Rights of one side | of the other |
| --- | --- | --- |
| Proposes and approves payments | `finance.payment.propose` | `finance.payment.approve` |
| Approves and executes payments | `finance.payment.approve` | `finance.payment.execute` |
| Executes payments and reconciles the bank | `finance.payment.execute`, `finance.ap.payment`, `finance.ap.advance` | `finance.bank_feed.manage` |
| Changes suppliers and pays them | `master.edit` | `finance.payment.approve`, `finance.payment.execute`, `finance.ap.payment`, `finance.ap.advance` |
| Changes suppliers and enters their invoices | `master.edit` | `finance.ap.create`, `finance.ap.post` |
| Enters supplier invoices and releases their payment | `finance.ap.create`, `finance.ap.edit`, `finance.ap.post` | `finance.payment.approve`, `finance.payment.execute`, `finance.ap.payment`, `finance.ap.advance` |
| Orders goods and records their receipt | `procurement.edit` | `procurement.receive` |
| Orders goods and posts their invoices | `procurement.edit` | `finance.ap.post` |
| Records receipts of goods and posts their invoices | `procurement.receive` | `finance.ap.post` |
| Orders goods and accepts differences of price | `procurement.edit` | `procurement.variance.approve` |
| Writes and approves supplier contracts | `procurement.contract.create`, `procurement.contract.manage` | `procurement.contract.approve` |
| Enters offers and awards them | `procurement.rfq.manage` | `procurement.rfq.award` |
| Writes journals and overrides the lock of a period | `finance.gl.edit` | `finance.override.lock` |
| Sells and decides about credit limits | `sales.order.create`, `sales.order.edit` | `sales.order.credit`, `sales.customer.edit` |
| Writes and approves quotations | `sales.quotation.create`, `sales.quotation.edit` | `sales.quotation.approve` |
| Sells and changes receivables | `sales.order.create`, `sales.order.edit` | `finance.ar.credit_note.post`, `finance.ar.edit` |
| Records payments of customers and posts credit notes | `finance.ar.edit` | `finance.ar.credit_note.post` |
| Prepares payroll and pays it | `payroll.process`, `hr.compensation.admin` | `payroll.post` |
| Administers expense claims and pays them | `hr.expense.admin` | `hr.expense.pay` |
| Creates and approves transfers of goods | `distribution.transfers.create` | `distribution.transfers.approve`, `distribution.transfers.close` |
| Runs production and releases goods on hold | `mrp.manage` | `mrp.quality.approve`, `qms.hold.manage`, `qms.goods.decide` |
| Inspects goods and decides about those that fail | `qms.inspection.execute` | `qms.goods.decide` |
| Carries out and verifies corrective actions | `qms.capa.manage` | `qms.capa.verify` |
| Does maintenance and approves its cost | `cmms.work_order.execute` | `cmms.cost.approve` |
| Gives roles and releases money | `permissions.assign` | `finance.payment.approve`, `finance.payment.execute`, `finance.ap.payment`, `finance.ap.advance`, `payroll.post` |

| Role template | Left out on purpose | Rights |
| --- | --- | --- |
| Company administrator | Money, payroll and business records | `org.view`, `org.edit`, `users.view`, `users.edit`, `roles.view`, `roles.edit`, `permissions.view`, `permissions.assign`, `permissions.review`, `master.view`, `approvals.policy.admin`, `approvals.delegate`, `finance.view_audit` |
| Auditor, read only | Any change, payroll and personal data | `org.view`, `users.view`, `roles.view`, `permissions.view`, `master.view`, `report.view`, `finance.gl.view`, `finance.ar.view`, `finance.ar.credit_note.view`, `finance.ap.view`, `finance.ap.debit_note.view`, `finance.payment.view`, `finance.forecast.view`, `finance.fx.view`, `finance.view_analytics`, `finance.view_audit`, `finance.view_consolidation`, `finance.view_insights`, `tax.view`, `procurement.view`, `procurement.contract.view`, `procurement.rfq.view`, `procurement.supplier_rating.view`, `procurement.return.view`, `procurement.p2p_exception.view`, `procurement.variance.view`, `sales.customer.view`, `sales.quotation.view`, `sales.order.view`, `delivery.order.view`, `delivery.return.view`, `inventory.view`, `documents.view`, `qms.audit.view` |
| Finance controller | Payments, and overriding the lock of a period | `master.view`, `report.view`, `finance.gl.view`, `finance.gl.edit`, `finance.period.close`, `finance.fx.view`, `finance.fx.override`, `finance.fx.revalue`, `finance.ar.view`, `finance.ar.credit_note.view`, `finance.ar.credit_note.post`, `finance.ar.credit_note.void`, `finance.ap.view`, `finance.ap.debit_note.view`, `finance.payment.view`, `finance.forecast.view`, `finance.automation.manage`, `finance.boardpack`, `finance.view_analytics`, `finance.export_analytics`, `finance.view_audit`, `finance.view_consolidation`, `finance.export_consolidation`, `finance.manage_consolidation`, `finance.post_elimination`, `finance.view_insights`, `finance.export_insights`, `tax.view`, `tax.config.manage`, `tax.period.lock`, `tax.report.export`, `procurement.view`, `procurement.p2p_exception.view`, `approvals.inbox` |
| Accounts payable clerk | Releasing payments, locking periods | `master.view`, `finance.ap.view`, `finance.ap.create`, `finance.ap.edit`, `finance.ap.post`, `finance.ap.void`, `finance.ap.debit_note.view`, `finance.ap.debit_note.create`, `finance.ap.debit_note.post`, `finance.ap.debit_note.void`, `finance.payment.view`, `finance.payment.propose`, `procurement.view`, `procurement.return.view`, `procurement.p2p_exception.view`, `procurement.p2p_exception.resolve`, `tax.view`, `approvals.inbox` |
| Accounts receivable clerk | Selling, posting credit notes, and locking periods | `master.view`, `finance.ar.view`, `finance.ar.edit`, `finance.ar.credit_note.view`, `finance.ar.credit_note.create`, `sales.customer.view`, `sales.order.view`, `delivery.order.view`, `delivery.return.view`, `tax.view`, `approvals.inbox` |
| Treasurer | Proposing and approving payments, reconciling the bank | `finance.payment.view`, `finance.payment.export`, `finance.payment.execute`, `finance.forecast.view`, `finance.forecast.manage`, `finance.fx.view`, `finance.gl.view` |
| Payment approver | Proposing and executing payments | `finance.payment.view`, `finance.payment.approve`, `finance.ap.view`, `procurement.view`, `finance.forecast.view`, `approvals.inbox` |
| Tax officer | Ledger and payments | `tax.view`, `tax.document.correct`, `tax.report.export`, `finance.ar.view`, `finance.ap.view`, `finance.gl.view` |
| Buyer | Receipts, awards, approval of contracts and differences | `master.view`, `inventory.view`, `procurement.view`, `procurement.edit`, `procurement.contract.view`, `procurement.contract.create`, `procurement.contract.submit`, `procurement.rfq.view`, `procurement.rfq.manage`, `procurement.supplier_rating.view`, `procurement.supplier_rating.create`, `procurement.return.view`, `procurement.return.create`, `procurement.variance.view`, `approvals.inbox` |
| Purchasing approver | Writing orders, contracts and offers | `master.view`, `procurement.view`, `procurement.contract.view`, `procurement.contract.approve`, `procurement.contract.terminate`, `procurement.rfq.view`, `procurement.rfq.award`, `procurement.supplier_rating.view`, `procurement.supplier_rating.publish`, `procurement.variance.view`, `procurement.variance.approve`, `procurement.p2p_exception.view`, `approvals.inbox` |
| Warehouse operator | Corrections of stock, and ordering; the stock card does show what goods cost | `inventory.view`, `procurement.receive`, `wms.view`, `wms.manage`, `delivery.order.view`, `delivery.order.confirm`, `delivery.order.ship`, `delivery.order.complete`, `delivery.order.print`, `delivery.return.view`, `delivery.return.create`, `distribution.transfers.view`, `distribution.transfers.dispatch`, `distribution.transfers.receive` |
| Inventory manager | Creating transfers and changing suppliers | `master.view`, `inventory.view`, `inventory.edit`, `wms.view`, `wms.manage`, `procurement.view`, `delivery.order.view`, `delivery.return.view`, `delivery.return.post`, `distribution.transfers.view`, `distribution.transfers.approve`, `distribution.transfers.close`, `report.view`, `approvals.inbox` |
| Logistics planner | Dispatch, and approving transfers | `master.view`, `inventory.view`, `delivery.order.view`, `logistics.carrier.view`, `logistics.carrier.manage`, `logistics.fleet.view`, `logistics.fleet.manage`, `logistics.freight.view`, `logistics.plan.view`, `logistics.plan.manage`, `distribution.loads.view`, `distribution.loads.create`, `distribution.planning.view`, `distribution.planning.manage`, `distribution.routes.view`, `distribution.routes.create`, `distribution.routes.optimize`, `distribution.transfers.view`, `distribution.transfers.create` |
| Dispatcher | Rates and freight charges | `delivery.order.view`, `delivery.order.ship`, `delivery.order.complete`, `logistics.carrier.view`, `logistics.fleet.view`, `logistics.plan.view`, `logistics.dispatch.manage`, `distribution.loads.view`, `distribution.loads.dispatch`, `distribution.routes.view`, `distribution.transfers.view`, `distribution.transfers.dispatch` |
| Freight clerk | Ordering and paying | `logistics.carrier.view`, `logistics.plan.view`, `logistics.freight.view`, `logistics.freight.manage`, `procurement.view`, `finance.ap.view` |
| Production planner | Releasing goods on hold | `master.view`, `inventory.view`, `procurement.view`, `sales.order.view`, `mrp.view`, `mrp.manage`, `qms.inspection.view`, `qms.hold.view` |
| Quality inspector | Decisions about non-conformities | `inventory.view`, `mrp.view`, `qms.specification.view`, `qms.inspection.view`, `qms.inspection.execute`, `qms.ncr.view`, `qms.ncr.create`, `qms.hold.view`, `qms.complaint.view`, `qms.capa.view` |
| Quality manager | Running production, and verifying their own actions | `inventory.view`, `mrp.view`, `mrp.quality.approve`, `qms.specification.view`, `qms.specification.manage`, `qms.inspection.view`, `qms.ncr.view`, `qms.ncr.manage`, `qms.hold.view`, `qms.hold.manage`, `qms.goods.decide`, `qms.capa.view`, `qms.capa.create`, `qms.capa.manage`, `qms.complaint.view`, `qms.complaint.manage`, `qms.audit.view`, `qms.audit.manage`, `qms.supplier_quality.view`, `qms.supplier_quality.manage`, `documents.view`, `approvals.inbox` |
| Maintenance planner | Carrying out work orders | `inventory.view`, `cmms.asset.view`, `cmms.asset.manage`, `cmms.plan.view`, `cmms.plan.manage`, `cmms.request.create`, `cmms.request.triage`, `cmms.work_order.view`, `cmms.work_order.release`, `cmms.work_order.close`, `cmms.cost.view`, `cmms.cost.approve`, `approvals.inbox` |
| Technician | Closing work orders and approving their cost | `inventory.view`, `cmms.asset.view`, `cmms.plan.view`, `cmms.request.create`, `cmms.work_order.view`, `cmms.work_order.execute` |
| Project manager | Ledger and purchasing | `projects.view`, `projects.manage`, `projects.schedule.view`, `projects.schedule.manage`, `projects.time`, `sales.customer.view`, `approvals.inbox` |
| Project member | Budgets and members | `projects.time` |
| Store manager | Changing stock and the ledger | `master.view`, `inventory.view`, `pos.view`, `pos.sell`, `pos.manage` |
| Cashier | Terminals, and tills of others | `pos.sell` |
| HR administrator | Payroll and performance reviews | `hr.employee.view`, `hr.employee.admin`, `hr.employee.sensitive`, `hr.checklist.admin`, `hr.leave.admin`, `hr.leave.request`, `hr.overtime.admin`, `hr.schedule.admin`, `hr.attendance.import`, `hr.profile_change.admin`, `hr.expense.admin`, `hr.reports.view`, `portal.manage`, `approvals.inbox` |
| Payroll operator | Posting and paying payroll | `hr.employee.view`, `hr.compensation.view`, `payroll.view`, `payroll.process` |
| Payroll approver | Preparing payroll and changing pay | `payroll.view`, `payroll.post`, `hr.expense.pay`, `finance.gl.view`, `approvals.inbox` |
| Performance administrator | Payroll | `hr.employee.view`, `hr.performance.view`, `hr.performance.admin` |
| Employee | Anything about others | `hr.leave.request`, `hr.overtime.request`, `payroll.payslip.own`, `projects.time` |
| Sales representative | Credit limits (a customer who was a lead has none yet), approval of quotations, and receivables | `inventory.view`, `crm.view`, `crm.create`, `crm.edit`, `crm.convert`, `sales.customer.view`, `sales.quotation.view`, `sales.quotation.create`, `sales.quotation.edit`, `sales.quotation.convert`, `sales.order.view`, `sales.order.create`, `sales.order.edit`, `sales.order.confirm`, `sales.price.override`, `delivery.order.view` |
| Sales manager | Writing quotations and orders | `inventory.view`, `crm.view`, `crm.team.view`, `crm.manage`, `sales.customer.view`, `sales.customer.create`, `sales.customer.edit`, `sales.customer.delete`, `sales.quotation.view`, `sales.quotation.approve`, `sales.quotation.reject`, `sales.order.view`, `sales.order.cancel`, `sales.order.credit`, `sales.price.manage`, `delivery.order.view`, `delivery.return.view`, `finance.ar.view`, `finance.view_analytics`, `report.view`, `approvals.inbox` |
| Integration administrator | Business records and people | `org.view`, `org.edit`, `api.manage` |
| Document controller | Approving their own documents | `documents.view`, `documents.upload`, `documents.version`, `documents.review`, `documents.share`, `documents.retention.manage`, `documents.hold.manage`, `documents.admin` |
<!-- end of templates -->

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
