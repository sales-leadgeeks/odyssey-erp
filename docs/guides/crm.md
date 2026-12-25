# CRM

The `/crm` module is a sales front-end to the existing customer, quotation,
and sales-order modules. It does not copy pricing, quotation approval, or order
conversion logic.

## Model and ownership

Migration `000050_crm` creates company-scoped pipeline stages, leads, contacts,
opportunities, activities, and event history. Lead, contact, and
customer are separate records:

- A lead is an unqualified prospect with source and owner.
- Qualification creates one contact and one opportunity. Contact email is unique
  per company. If a contact has the email of a lead already, qualification asks
  whether to use that contact.
- Contacts are on `/crm/contacts` (not under `v0.10-core`), also those that come from
  no lead. Whoever does not see the whole company sees the contacts that they entered
  and those of their own leads and opportunities.
- A customer remains sales master data. Conversion links an existing matching
  customer or creates one through `sales/customers` with deterministic code
  `CRM-Lnnnnnn`.

Sales representatives see and edit their own records. `crm.team.view` allows a
sales manager to see the company pipeline, while `crm.manage` allows company-wide
administration and reassignment. Every repository read and mutation remains
scoped to the active company.

## Workflow

1. Create a lead in the pipeline board/list. While it is new, its owner can correct it
   or give it up with a reason, and take it up again.
2. Qualify it to create a contact and an opportunity in the first open stage.
3. Schedule calls, emails, meetings, tasks, or notes on the lead/opportunity.
4. Move opportunities forward through ordered open stages. Backward movement is
   rejected; won/lost states are terminal, and loss requires a reason. Name, value and
   expected closing date can be corrected while it is open.
5. For a won opportunity, explicitly link/create a customer and optionally
   (a contact who belongs to a customer, or the email of one, brings the deal to that
   customer; choosing another does not move the contact)
   create a draft quotation, with products by code as in [Sales](sales.md). Quotation lines are passed to the existing
   quotation service, so its calculations and later approval/order lifecycle
   remain authoritative.

Repeated qualification and completed conversion return their existing links.
CRM-created quotations carry a unique opportunity reference. Customer and
quotation links are finalized in one CRM transaction, so a retry reuses the
same quotation. A customer that was made for a quotation which is then refused is
used again by the next try.
Expected opportunity values preserve the database's two-decimal precision.
The win/loss dashboard summarizes visible opportunity counts, values, and loss
reasons.

## Planned campaign and segmentation depth

Campaigns, marketing consent, suppression, governed segment definitions, audience
snapshots, campaign delivery, and attribution are not currently supported. Their
ownership, privacy controls, lifecycle, permissions, and staged implementation are
defined in the
[`Product Workflow Depth Execution Plan`](product-workflow-depth-plan.md).

## Activities and reminders

The worker scans every minute. A reminder is sent to the activity owner when
`reminder_at` is reached. When an incomplete activity passes `due_at`, an
escalation is sent to the owner's active HR manager; if no mapped manager exists,
it falls back to the owner. A reminder that cannot be sent waits 15 minutes and does not hold up the others; one that
is late already before the reminder goes out is only escalated. Times are typed and shown in
the time zone of the business. Notification preferences apply independently to:

- `crm_activity_reminder`
- `crm_activity_escalated`
- `crm_owner_reassigned`

## Permissions

- `crm.view`: owned CRM records.
- `crm.create`: leads, qualification, and activities.
- `crm.edit`: forward stage updates, corrections, giving leads up.
- `crm.convert`: won-opportunity conversion.
- `crm.team.view`: all records for the active company.
- `crm.manage`: company-wide administration and owner reassignment. New owners have to
  work in the company.

Run focused verification with:

```bash
ODYSSEY_TEST_MODE=1 GOTENBERG_URL=http://127.0.0.1:0 \
  go test ./internal/crm ./internal/sales/... ./internal/notifications ./jobs
```
