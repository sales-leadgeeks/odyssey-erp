# People, roles and access reviews

Code: `internal/access` (rules and pages), `internal/users` (new accounts),
`jobs/role_sync.go`. The pages under `/access` belong to `v0.11-finance` and `full`;
`v0.10-core` has the list of users, new users and new roles as before.

## Two rules

A database may hold companies whose administrators do not trust each other.

1. **Nobody passes on or takes over more than they hold.** A role is given or ended,
   and an account changed, only by somebody who holds all the rights in question in
   the same company. Rights held for one branch do not count for the whole company.
2. **An account belongs to its owner in every company they work in.** Name, email,
   password and closing are changed only by somebody who administers people in all
   of these companies.

Nobody changes their own access, and roles named in `RBAC_GLOBAL_ROLES` are only
managed by the operator of the server.

## Who sees whom

`/users` lists the people who work in the active company. Users with `org.edit`, and
those of an installation with one company, also see people who work nowhere yet and
those who work only in companies where they do too. That is how somebody gets a role
in a second company. A person who works in a company you do not work in is not found;
ask an administrator who works in both, or the operator.

## Pages

| Page | Permission | What it does |
| --- | --- | --- |
| `/users` | `users.view` | The list, with roles here, second step, last sign-in |
| `/users/new` | `users.edit` | A new account with a role in this company |
| `/access/users/{id}` | `users.view`, `users.edit` or `permissions.assign` | Roles here, and what the permissions below allow |
| … give and end roles | `permissions.assign` | For the company or one branch, for good or until a day, which still counts |
| … name, email, password, close, open | `users.edit` | |
| `/access/reviews` | `permissions.review` | Open a review of somebody, keep their roles, or end all of them in this company |
| `/access/roles/{id}` | `roles.view`, `roles.edit` or `permissions.assign` | What a role allows |
| … change it | `permissions.assign` and `org.edit` | For every company, because roles are shared |

The JSON addresses under `/permissions/scoped-assignments` and
`/permissions/access-reviews` follow the same rules.

- **A new password** is shown once, to the administrator who asked for it. It ends all
  sessions of the account, and its owner has to choose another before anything else.
  That also holds for accounts created on `/users/new`. The second step stays; losing
  it is a matter for the operator (see [sign-in](sign-in.md)).
- **Closing an account** ends its sessions with the next request.
- **A review** never decides about its own subject. Ending the roles leaves those in
  other companies alone.
- **The page of a role** writes only what was changed on it, and refuses a permission
  that somebody else has changed since.

## Where a role counts

| Profile | Rights come from | A role given in a company counts |
| --- | --- | --- |
| `v0.11-finance` | the roles held in the active company | there |
| `v0.10-core`, `full` | all roles together (`user_roles`) | in every company the person works in, so it takes an administrator of all of them |

`rbac_user_role_assignments` is the record of who holds what, where and until when.
`user_roles` follows it: at once when a role is given or ended, and every 15 minutes
in the worker (`access:sync_roles`) for roles whose time has begun or is over. Roles
that were never held in a company, such as those the operator gave, are left alone,
and one that somebody took out of `user_roles` by hand does not come back. The queries
at the top of migration `000167` list roles held in no company, and those that the
worker takes away after the upgrade.

Everything is in the audit log: `users.role_given`, `users.role_ended`,
`users.renamed`, `users.closed`, `users.reopened`, `users.password_reset`,
`access_review.*`, `roles.permissions_changed`.
