# Decisions

Append only. `Owner: confirm` marks what the owner must review.

| # | Question | Choice | Reason | Reverse by | Owner |
|---|---|---|---|---|---|
| 1 | Push to `main` or the platform's branch? | `claude/gracious-wozniak-rbdyg5` | The platform assigned it, and the prompt says to use an assigned branch when there is one | Fast-forward `main` to it | confirm: later iterations that only see `main` will not find `.autopilot/` until it is merged |
| 2 | Which golangci-lint v1 default exclusions to keep in v2? | Only `std-error-handling` | It is what v1 applied to Close/Flush/Fprint; the rest had no findings | Edit `.golangci.yml` | no |
| 3 | May `make integration-test` skip when `PG_DSN` is unset? | No, it fails with a message | A silent skip is how broken suites went unnoticed | `scripts/integration/main.go` | no |
| 4 | Which suppliers and products may a contract use? | The company's own, or those without a company | Matches the rule for shared products | `contracts_repository.go` | no |
| 5 | What may an anonymous caller reach? | Only the list in `internal/app/access.go`; all else is refused before its module | Forgotten checks must fail closed | Edit the list | no |
| 6 | Which permissions guard groups that had none? | Existing names (`finance.gl.*`, `logistics.*`, `distribution.*`, `finance.payment.*`), read and write apart; two new ones in 000147 | No parallel vocabulary | Role grants | confirm: roles other than administrator lose pages they reached without a grant |
| 7 | Does an administrator hold every permission? | Yes, in the seed, `bootstrap-admin` and 000147. Separation of duties compares people, not roles | "Full access to all modules" | Revoke grants | no |
| 8 | Overdue reminders to customers | Off until a company sets an interval; one per invoice per interval | Customer contact is policy | `companies.ar_reminder_interval_days` | confirm interval and wording |
| 9 | May a hard-closed period be reopened? | No; only a soft-closed one, with a reason | The override with a second factor that the policy describes does not exist | Build the override (F-37) | confirm |
| 10 | Residual value of a new fixed asset | Acquisition cost times the category's residual rate, rounded to cents | The rate was stored and never used | `internal/accounting/assets/repository.go` | confirm; existing assets are unchanged |
| 11 | Analytics for months outside every accounting period | Refused, unless the company keeps no periods at all | The check existed and never ran | `cmd/odyssey/main.go` | no |
| 12 | Portal account and internal access | An accepted invitation assigns a role without permissions, so the person can select the company | Users without an assignment see no company | Delete the assignment | no |
| 13 | Supersedes 12: how does a portal account reach its company? | Through its portal membership only, under a session key of its own. It gets no assignment in the company | An assignment opens internal pages in profiles that read roles globally | `internal/portal/membership.go` | no |
| 14 | Who may change companies and records that every company uses? | Holders of `org.edit`, or anyone with `master.edit` where there is one company. New products, suppliers and categories belong to the active company | A change by one company reaches all | `internal/app/access.go` masterDataScope | confirm |
| 15 | Who may open a company after creating it? | Its creator, with the roles held in the company it was created from | Otherwise nobody could | Delete the assignments | confirm |
| 16 | May master data that is in use be deleted? | No, whatever refers to it. Only the setup a new company creates by itself goes with it | Foreign keys cascade up to the ledger | `internal/masterdata/shared/scope.go` | no |
| 17 | Whose are the accounting periods? | Everyone's: a ledger period is unique by its dates. A close belongs to the company of the close-management row; a row without a company cannot be closed while there are several | Until F-31 gives each company a calendar | `docs/reference/period-policy.md` | confirm |
| 18 | How many close runs may a period have? | One that is not cancelled. Reopening continues it and withdraws its sign-off | One history per period | `sql/queries/close.sql` | no |
| 19 | When is a monthly report sent? | Once per calendar month, at the first scan | A month counted from the 31st skipped February | `jobs/report_schedule.go` | no |
| 20 | Who sees consolidated figures and eliminations? | Users who work in every company concerned, while working in one of them | Permission is read in the active company on v0.11-finance | `internal/app/access.go`, `internal/elimination/domain.go` | confirm |
| 21 | Payables written before the company was recorded | Taken from the receipt, the order, the supplier, or the only company. The rest is listed by the query in 000151 and shown to nobody | Report, do not guess | Set `ap_invoices.company_id` | confirm the rows listed |
| 22 | Permissions that stay global on v0.11-finance | Users, roles, permissions, jobs and metrics | They administer the installation | `installationWide` in the access sweep | confirm |
| 23 | Where is it checked that a record belongs to the active company? | Once, in front of every route, in addition to the filter of the module | More than a hundred by-id routes each had to remember it, and several did not | `internal/app/record_access.go` | no |
| 24 | What does a posting without a user do? | It takes the user of the request; without one it is posted and only the audit row is missing, with a warning in the log | The ledger must not depend on the audit log | `internal/accounting/journals/service.go` | no |
| 25 | How are documents numbered? | `<letters>-<YYMM>-<5 digits>`, per company where the table names one; receivables, payables and stock documents count for the installation until they do (Phase 2) | Two companies could not both have a first order | `internal/shared/document_number.go`, 000152 | confirm the letters, above all `BILL` and `APPAY` |
| 26 | What are goods worth that an adjustment or count adds? | The cost entered; else the average cost there, else in the other warehouses of the company; else refused | Zero understates stock and cost of sales; a guess would hide it | `internal/inventory/service.go` | confirm |
| 27 | May somebody learn that a record number exists in another company? | Yes, from the difference between 404 and 403 | The check runs before permissions are read; changing that touches every route for no content | `internal/app/record_access.go` | no |
| 28 | May held goods be transferred? | Only to where a hold covers them as well, such as a quarantine warehouse | Otherwise a transfer releases them | `internal/inventory/holds.go` | confirm |
