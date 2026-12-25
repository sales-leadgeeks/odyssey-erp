# Portal

`/portal/app` is the page for customers, suppliers and employees: one entry for each thing they can
look at or do, in the company they belong to. The code is in `internal/portal`.

## Who sees what

| As | Lists | Can do |
|---|---|---|
| Customer | invoices with what is unpaid, orders with their delivery, payments, credit notes | send documents, write to the company |
| Supplier | our orders, goods we received, their invoices, debit notes, requests for quotation | offer a price until a request closes, send documents, write to the company |
| Employee | payslips, attendance, project hours | ask for leave and overtime, claim expenses, ask to change personal details |

- Drafts are never shown, nor the papers of another customer, supplier or company.
- Somebody who belongs to several companies chooses one at the top of the page.
- Somebody who has a portal and no role goes from the start page straight to the portal.
- Documents arrive in document management, in the category "Portal Uploads".
- A price that a supplier offers is input for the negotiation. It is not a bid: bids are entered by
  the buyer and compared in procurement.

Paying an invoice from the portal is not possible yet; staff send the payment link.

## For staff

`/portal/admin` needs the permission `portal.manage` and shows the company in which somebody works:

- **Invite** a customer or supplier. The link holds for 72 hours. With `APP_BASE_URL` set it goes by
  email to the invited person and to nobody else. Without it the page shows the link once; whoever has
  the link can become that person, so give it to them alone.
- **Take back** an invitation that nobody has accepted.
- **Close or open the access** of somebody who is in already.
- **Read and answer messages.** A conversation belongs to a customer or supplier; everybody who
  represents them reads it. "Not answered" marks those where they wrote last.
- **See the prices** that suppliers have offered.

Invitations, invitations taken back and changes of access are in the audit log. `v0.10-core` does not
have this page; there `POST /portal/admin/invitations` makes invitations.

The link opens the sign-in page, which asks for a password. A new address gets an account. An address
that has an account keeps it, and its own password is needed to connect the portal. The token stands
behind the `#` of the link, so it reaches no server log.

## Employee self-service

Employee self-service endpoints live under `/portal/employee`. Authorization is an
active `hr_employees` link for the session user and company; no extra RBAC
permission is required. The page "Leave and claims" of `/portal/app` uses them.

| Endpoint | Purpose |
|---|---|
| `/portal/employee/leave` (+ `/{id}/cancel`) | Request and cancel leave. |
| `/portal/employee/overtime` (+ `/{id}/cancel`) | List, request, and cancel overtime. |
| `/portal/employee/expenses` (+ `/{id}/cancel`) | List, submit, and cancel expense claims. |
| `/portal/employee/profile` | Read own profile, masked: `national_id` and `tax_id` are never returned. |
| `/portal/employee/profile-changes` (+ `/{id}/cancel`) | List, request, and cancel address, bank, or emergency-contact changes. The address form is prefilled from `/portal/employee/profile`; only non-empty fields overwrite on approval. |
| `/portal/employee/holidays?year=` | Company holiday calendar. |

Employees can submit their own requests without HR admin permissions. Decisions
happen in `/approvals`; HR admins monitor and retry in `/hr/overtime`,
`/hr/expenses`, and `/hr/profile-changes`.

### CSRF header

Every POST under `/portal/employee` requires the `X-CSRF-Token` header.
`portal_app.html` emits a `<meta name="csrf-token">` tag and a single `postJSON`
helper that sets the header, same-origin credentials, and JSON headers; all page
writes go through that helper. Custom clients must send the same header or the
request is rejected with 403.

### Scripts and CSP

The app sets `script-src 'self'`, so inline `<script>` blocks and inline `on*=` handlers never run.
The page loads `/static/js/pages/portal.js` as a module and works without it except for its forms. Do
not add inline scripts; pass server data through `data-*` attributes.
`TestPortalAppHasNoInlineExecutableScript` enforces this.

### Policy prerequisites

Requests only succeed when an active approval policy resolves for the module. No
approval policies are seeded for `LEAVE`, `OVERTIME`, `EXPENSE`, or `HR_PROFILE`; create them at `/approvals/policies` before enabling
those forms, or submission fails and the request is rolled back. See
[`approvals-hr-core.md`](approvals-hr-core.md#approval-modules) for amount semantics
and the recommended approver steps (use an HR/finance role step for `HR_PROFILE`,
not "Employee manager"). Approved expense claims stop at `APPROVED`; nothing is
posted to AP or payroll. An approved `BANK` change creates a new compensation
assignment effective on the decision date.
