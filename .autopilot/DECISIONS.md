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
