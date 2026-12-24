STATUS: RUNNING

- **Iteration:** 1
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests. `main` is red at the lint step; this branch fixes that.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** F-09, consolidated statements: the balance sheet adds up one month, drops signs, leaves out earnings, and takes every member for IDR. Plan: read the ledger directly instead of `mv_consol_balances`, one row per member and group account with its currency; balance sheet cumulative with earnings and translation difference, profit and loss for the month, trial balance with openings; say which accounts are not mapped.
- **Next:** the ledger (F-25, F-32, F-33, F-41, F-42), stock (L-20, L-23), payroll (Q-17), then the rest of Phase 1 in the backlog. Rest of Q-13 (pages for retention, legal holds and disposal) and S-05 (single sign-on, decision 49) are open as well.
- **Migrations:** the next free number is 000174. None from 000147 on has been released, so they may still change.
- **Last green gates:**
  - At `79547bc`: unit tests, 655 integration tests (none skipped), lint, `tenancy-check`, `docs-check`, `release-check`.
  - At `1668da5`: `.autopilot/live.sh`: migrations up, down to 000146 and up to 000171, seeds twice, `v0.10-core` 499, `v0.11-finance` 565, `full` 636 route checks.
- **Reviews:** every change of ledger, tenancy or import has one. Open when this was written: the second round for banking (`775aa81`) and the first for the reports (`2e3fe66`).
- **Not run on the latest commits:** the live profiles after `1668da5`, race tests, `pdf-release-check`, `production-build-check` as one command, PostgreSQL 17, an upgrade from 000124 with data, CI (it does not run for this branch).
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Not possible here:** building the production image. Its `apk` step needs `dl-cdn.alpinelinux.org`, which the network refuses. The Compose wiring was tried with the same binaries in another base image.

## Tools built for this run

| Tool | Use |
|---|---|
| `go run ./scripts/integration -run '<regexp>'` | Every tagged suite on private database clones; fails on a skip. About 90 seconds for all |
| `.autopilot/live.sh [profile...]` | Migrations up, down to 000146 and up; seeds twice; server, worker and `TestRegressionFlow` per profile. About 8 minutes, paced by the rate limiter. Run it in the background |
| `TestTenantSweep` | An administrator of an empty company tries every seeded record, form and list of another |
| `TestScopedProfileSweep`, `TestAccessSweep*` | Every route per profile: anonymous, without permission, with permissions held in another company |
| `TestLinksLeadSomewhere` | Follows every link, form and asset of every page |
| `TestStaticSQLPlansAgainstTheSchema` | Plans every static SQL statement and lists the dynamic ones it cannot |
| `cmd/odyssey/suite_integration_test.go` | HTTP suite with users, companies, sign-in |
| `TestRealistic*` | The realistic demo data against the rules of the ledger |
| `TestAccountMappings*`, `internal/accounting/mappings/postings.go` | Every account that automatic journals look up is on the page and in the docs |
| `internal/app/record_access.go` and its tests | Every id in a path, form or body names the company it belongs to |
| `make live-check` | Real Gotenberg and Mailpit |
