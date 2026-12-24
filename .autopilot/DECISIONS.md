# Decisions

Append only. `Owner: confirm` marks what the owner must review.

| # | Question | Choice | Reason | Reverse by | Owner |
|---|---|---|---|---|---|
| 1 | Push to `main` or the platform's branch? | `claude/gracious-wozniak-rbdyg5` | The platform assigned it, and the prompt says to use an assigned branch when there is one | Fast-forward `main` to it | confirm: later iterations that only see `main` will not find `.autopilot/` until it is merged |
| 2 | Which golangci-lint v1 default exclusions to keep in v2? | Only `std-error-handling` | It is what v1 applied to Close/Flush/Fprint; the rest had no findings | Edit `.golangci.yml` | no |
| 3 | May `make integration-test` skip when `PG_DSN` is unset? | No, it fails with a message | A silent skip is how broken suites went unnoticed | `scripts/integration/main.go` | no |
| 4 | Which suppliers and products may a contract use? | The company's own, or those without a company | Matches the rule for shared products | `contracts_repository.go` | no |
