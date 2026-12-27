# People, roles and access reviews

Code: `internal/access` (rules and pages), `internal/users` (new accounts),
`jobs/role_sync.go`. The pages under `/access` belong to `v0.11-finance` and `full`;
`v0.10-core` has the list of users, new users and new roles as before.

## Two rules

A database may hold companies whose administrators do not trust each other.

1. **Nobody passes on, takes or takes over more than they hold.** A role is given or
   ended, and an account changed, only by somebody who holds all the rights in question
   in the same company.
2. **An account belongs to its owner in every company they belong to.** That is where
   they have, or ever had, a role, a portal or an employment. Name, email, password and
   closing are changed only by somebody who holds `users.edit` in all of these
   companies. When there is no such person, the operator of the server helps.

Nobody changes their own access, and roles named in `RBAC_GLOBAL_ROLES` are only
managed by the operator. All changes of access wait for each other and check the rights
again afterwards, so two administrators cannot take their roles from each other.

## Who sees whom

`/users` lists the people who have a role in the active company, and those who belong
to no other, such as somebody whose last role here has ended. Users with `org.edit`,
and those of an installation with one company, also see people who belong to no company
yet, and those who belong only to companies where they work too. That is how somebody
gets a role in a second company. Anybody else is not found; ask an administrator who
works in both companies, or the operator.

An email address can have one account in the installation. Whoever creates or renames
an account learns when an address is taken, but not where.

The menu shows the pages that somebody may open, and nothing else. Which permission opens which page stands in
`internal/view/menu.go`; a page that is new in the menu gets its permission there.

## Pages

| Page | Permission | What it does |
| --- | --- | --- |
| `/users` | `users.view` | The list, with roles here, second step, last sign-in |
| `/users/new` | `users.edit` | A new account with a role in this company |
| `/access/users/{id}` | `users.view`, `users.edit` or `permissions.assign` | Roles here, and what the permissions below allow |
| … give and end roles | `permissions.assign` | For good or until a day, which still counts |
| … name, email, password, close, open | `users.edit` | |
| `/access/reviews` | `permissions.review` | Open a review of somebody or of everybody, keep their roles, or end all of them in this company; what was decided, and a CSV file of it |
| `/access/duties` | `permissions.review` or `permissions.assign` | Who holds duties that should check each other, and why |
| … give a reason, or take it back | `permissions.review` | Not for oneself |
| `/access/compare` | `roles.view`, `roles.edit` or `permissions.assign` | What one role allows and another does not; also with a template |
| `/access/templates` | the same | Suggestions for roles |
| … a new role from one | `roles.edit`, `permissions.assign` and `org.edit` | With rights that its maker holds; nobody holds the role yet |
| `/access/roles/{id}` | `roles.view`, `roles.edit` or `permissions.assign` | What a role allows |
| … change it | `permissions.assign` and `org.edit` | For every company, because roles are shared. Takes `permissions.assign` in each company where somebody holds the role, and each right that is given or taken there as well |

The JSON addresses under `/permissions/scoped-assignments` and
`/permissions/access-reviews` follow the same rules.

- **A new password** is shown once, to the administrator who asked for it. It ends all
  sessions of the account, and its owner has to choose another before anything else,
  also before accepting an invitation to a portal.
  That also holds for accounts created on `/users/new`. The second step stays; losing
  it is a matter for the operator (see [sign-in](sign-in.md)).
- **Closing an account** ends its sessions with the next request.
- **Offboarding** an employee ends their roles and portal in that company. It closes the
  account unless its owner has a role, an active portal or an active employment in
  another, now or later. Whoever completes it needs `hr.checklist.admin` in the company,
  but not the rights that the leaver has, because the employment is over. A role held
  there ends even if the operator of the server had given it as well. Roles that they
  gave without the company remain with an account that stays open. The page names both.
- **A review** never decides about its own subject. Ending the roles takes the rights
  to end each of them, and leaves those in other companies alone.
- **The page of a role** writes only what was changed on it, and refuses a permission
  that somebody else has changed since.

## Separation of duties

`internal/access/duties.go` names pairs of duties that check each other, such as proposing and
approving payments; the [reference](../reference/rbac.md#separation-of-duties-and-role-templates)
lists them with their rights. Somebody who holds both in one company, through one role or
several, now or from a day on, is on the page `/access/duties`.

- **Whoever gives a role** that brings such a pair about, also with a new account or through the JSON
  address (`reason`), has to say why. A small company may have good reasons. Who gave which
  reason is kept, and is in the audit trail (`duties.accepted`, `duties.reopened`).
- A role whose rights change later can bring such a pair about without anybody being asked. The page
  shows it without a reason, and somebody with `permissions.review` gives one, or takes a
  role away. The same is true for people who had a pair before this was there.
- A reason is about the roles that brought the pair then. When another role brings it, or brings it for longer, or
  the pair ends and comes back, it needs a new one.
- A reason does not open anything else. Whoever proposed a payment still cannot approve that
  one, and the same goes for transfers, contracts, NCRs and the other documents.
- The list is the same for every company and is changed in the program. It is a suggestion, not legal advice:
  have the auditor of the company look at it.

## Reviews

Name a review after its quarter and open it for everybody with a role here. Each line shows the
roles, the last sign-in, and duties that check each other. The decision keeps the roles and pairs
as the page showed them; if they changed since it was opened, it asks to look again. The CSV file has a line for each
person of a review, open or decided: that is what an auditor asks for. What was decided keeps the name, email and last
sign-in of that day, as people may work elsewhere since. Reviews from before this was kept say no more than the decision.

## Where a role counts

| Profile | Rights come from | A role given in a company counts |
| --- | --- | --- |
| `v0.11-finance`, `full` | the roles held in the active company | there |
| `v0.10-core` | all roles together (`user_roles`) | in every company the person works in. It takes an administrator of all of them, and somebody new to a company brings all their rights along, so these must not exceed the administrator's |

`rbac_user_role_assignments` is the record of who holds what, where and until when.
`user_roles` follows it: at once when a role is given or ended, and every 15 minutes in
the worker (`access:sync_roles`) for roles whose time has begun or is over.
`user_roles.from_company` tells apart what was given in a company, which goes when it
is held in none any more, from what the operator gave, which stays and is named on the
page of the person. A role that somebody took out of `user_roles` by hand does not come
back. The queries at the top of migration `000167` list the exceptions in existing data.

A role that begins later counts at once when it is decided who may change an account.
The permissions `roles.*` and `system.*` are about the installation, so every profile
reads them from `user_roles`.

A role named in `RBAC_GLOBAL_ROLES` is the operator's: it is given in `user_roles`, and the server and the
worker write it down for every company (`from_global`), so that its holders can work there. They are on the
list of people of each company then. Taken out of `user_roles` or off that list, it goes everywhere.

Roles for one branch are not given: no profile limits rights to a branch yet. Existing
ones count as before on `v0.10-core`, for the whole company, and nowhere else.

What administrators do is in the audit log (what the operator does on the server, such as roles for every
company, is not): `users.role_given`, `users.role_ended`,
`users.renamed`, `users.closed`, `users.reopened`, `users.password_reset`,
`access_review.*`, `duties.*`, `roles.created` (from a template), `roles.permissions_changed`.

## Modules of a company

At `/settings/modules` somebody with `org.edit` switches off what the active company does not use. For everybody in that
company its entries leave the menu, and its pages answer that the company does not use it. The worker leaves the company out
of reminders, regular maintenance, planning by timetable, disposal of documents and old decisions, and notices about these
pages. What somebody had begun is finished: approvals, mails with payslips, changes of jobs on their day. The data stays, and
is there again when the module is switched on. It is no right: use roles to decide who may do what.

- Payroll needs personnel, so personnel cannot be switched off before it.
- A module stays on while something would be left where nobody reaches it: an open shift of the till, expense claims that are
  not decided or paid, payroll that waits for approval or payment, production orders that are not closed, goods on hold and
  inspections that wait, goods on their way and freight that is not settled.
- Without quality, receipts and production ask for no inspection, whatever the plans say.
- Portals, the API and web shops are not switched here: end the invitations, keys and connections instead. Employees with a
  portal can still send claims and requests, which nobody handles without personnel.
