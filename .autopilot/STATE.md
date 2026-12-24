STATUS: RUNNING

- **Iteration:** 1
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests. `main` is red at the lint step; this branch fixes that.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** sign-in: sessions, throttling and the second step (S-17, S-24), then single sign-on (S-05) as an item of its own. Nothing of it is committed yet; its details stay out of this public file until it is.
- **Next:** S-16, S-25, S-23, S-21, S-04, S-19, S-31, S-08; then the ledger (F-29, F-30, F-32, F-33, F-41, F-42), stock (L-20, L-22, L-23) and payroll (Q-17).
- **Migrations:** the next free number is 000166. None from 000147 on has been released, so they may still change.
- **Last green gates:**
  - At `7f8ed44`: unit tests, 604 integration tests (none skipped), lint, `tenancy-check`, `docs-check`, `release-check`.
  - At `a3590d1`: `.autopilot/live.sh`: migrations up, down to 000146 and up to 000164, seeds twice, `v0.10-core` 499, `v0.11-finance` 531, `full` 602 route checks.
- **Not run on the latest commits:** the live profiles after `a3590d1`, race tests, `pdf-release-check`, `production-build-check` as one command, PostgreSQL 17, an upgrade from 000124 with data, CI (it does not run for this branch).
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Not possible here:** building the production image. Its `apk` step needs `dl-cdn.alpinelinux.org`, which the network refuses. The Compose wiring was tried with the same binaries in another base image.

## Tools built for this run

| Tool | Use |
|---|---|
| `go run ./scripts/integration -run '<regexp>'` | Every tagged suite on private database clones; fails on a skip. About 90 seconds for all |
| `.autopilot/live.sh [profile...]` | Migrations up, down to 000146 and up; seeds twice; server, worker and `TestRegressionFlow` per profile. About 14 minutes, paced by the rate limiter. Run it in the background |
| `TestTenantSweep` | An administrator of an empty company tries every seeded record, form and list of another |
| `TestScopedProfileSweep`, `TestAccessSweep*` | Every route per profile: anonymous, without permission, with permissions held in another company |
| `TestLinksLeadSomewhere` | Follows every link, form and asset of every page |
| `TestStaticSQLPlansAgainstTheSchema` | Plans every static SQL statement and lists the dynamic ones it cannot |
| `cmd/odyssey/suite_integration_test.go` | HTTP suite with users, companies, sign-in |
| `TestRealistic*` | The realistic demo data against the rules of the ledger |
| `TestAccountMappings*`, `internal/accounting/mappings/postings.go` | Every account that automatic journals look up is on the page and in the docs |
| `internal/app/record_access.go` and its tests | Every id in a path, form or body names the company it belongs to |
| `make live-check` | Real Gotenberg and Mailpit |
