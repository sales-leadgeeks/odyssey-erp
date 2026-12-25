STATUS: RUNNING

- **Iteration:** 1
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests. `main` is red at the lint step; this branch fixes that.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** nothing. Next: stock lots (L-20), then the remaining rows of phase 1 in the backlog.
- **Next:** stock lots (L-20) and reorder requests (L-23), tax in foreign currencies and in the ledger (F-56, F-57), payroll (Q-17), then the rest of Phase 1 in the backlog. Rest of Q-13 (pages for retention, legal holds and disposal) and S-05 (single sign-on, decision 49) are open as well.
- **Migrations:** the next free number is 000190. None from 000147 on has been released, so they may still change.
- **Last green gates:**
  - At the commit of this file: unit tests, 692 integration tests (none skipped), lint, `tenancy-check`, `docs-check`, `release-check`.
  - At `9dc3b7a`: `.autopilot/live.sh`: migrations up, down to 000146 and up to 000189, seeds twice, `v0.10-core` 501 and `v0.11-finance` 583 route checks; `full` failed on one check, because the test did not know the public page `/pay/done`; corrected since, to be repeated.
- **Open reviews:** none on withholding (`9dc3b7a`): its findings are fixed in the commit of this file. The tax settings page (`3cc587f`) has not been reviewed.
- **Not run on the latest commits:** the live profile `full`, race tests, `pdf-release-check`, `production-build-check` as one command, PostgreSQL 17, an upgrade from 000124 with data, CI (it does not run for this branch).
- **Disk:** the Go build cache grew to 47 GB and filled the disk. `find ~/.cache/go-build -type f -mmin +120 -delete` is safe while tests run.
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
