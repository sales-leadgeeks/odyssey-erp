STATUS: RUNNING

- **Iteration:** 2 (the prompt was sent again on 2026-12-25, on the same machine)
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests. `main` is red at the lint step; this branch fixes that.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** nothing.
- **Next:** the rest of Phase 1 in the backlog. The largest are Q-31 (expense claims reach no ledger), Q-19 (mock pages), F-75 (official templates for Coretax), Q-11, Q-12, Q-14 to Q-16 (CMMS, QMS, MRP), F-21 (portal) and L-26 (forms that ask for numbers of rows). Rest of Q-13 (pages for retention, legal holds and disposal) and S-05 (single sign-on, decision 49) are open as well.
- **Migrations:** the next free number is 000197. None from 000147 on has been released, so they may still change.
- **Last green gates:**
  - At the commit of this file: unit tests, race tests of the packages with concurrency, `pdf-release-check`, `production-build-check` (these three at `29ed45e`), 735 integration tests (none skipped), lint, `tenancy-check`, `docs-check`, `release-check`.
  - `.autopilot/live.sh`: at `31b0532` migrations up, down to 000146 and up to 000196, seeds twice, `v0.10-core` 491, `v0.11-finance` 642 and `full` 714 route checks.
  - PostgreSQL 17.12 at `29ed45e`: every integration suite (one test sorted by locale, fixed in 1082b3f), migrations down to 000146 and up, seeds twice.
- **Open reviews:** none. The tax of the year is approved at `31b0532`, after four rejections. The four small points of that review are fixed with the commit of this file and were not reviewed again. Findings that are not fixed are in the backlog (L-27, L-28, F-76, F-77, Q-29, Q-33, Q-35).
- **Not run on the latest commits:** an upgrade from 000124 with data, CI (it does not run for this branch).
- **Disk:** the Go build cache grew to 47 GB and filled the disk. `find ~/.cache/go-build -type f -mmin +120 -delete` is safe while tests run.
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Not possible here:** building the production image. Its `apk` step needs `dl-cdn.alpinelinux.org`, which the network refuses. The Compose wiring was tried with the same binaries in another base image.

## Tools built for this run

| Tool | Use |
|---|---|
| `go run ./scripts/integration -run '<regexp>'` | Every tagged suite on private database clones; fails on a skip. About 90 seconds for all |
| `ODYSSEY_DUMP_ROUTES=1 RELEASE_PROFILE=... odyssey` | Prints the routes of a profile. `v0.10-core` serves only those in `internal/app/core_routes.txt`: in templates ask `pathAllowed "GET /x/{id}"` before linking to anything newer |
| `.autopilot/live.sh [profile...]` | Migrations up, down to 000146 and up; seeds twice; server, worker and `TestRegressionFlow` per profile. About 8 minutes, paced by the rate limiter. Run it in the background |
| `TestTenantSweep` | An administrator of an empty company tries every seeded record, form and list of another |
| `TestScopedProfileSweep`, `TestAccessSweep*` | Every route per profile: anonymous, without permission, with permissions held in another company |
| `TestLinksLeadSomewhere`, `TestRealisticLinksLeadSomewhere` | Follow every link, form and asset of every page, and find values that a template printed raw |
| `TestStaticSQLPlansAgainstTheSchema` | Plans every static SQL statement and lists the dynamic ones it cannot |
| `cmd/odyssey/suite_integration_test.go` | HTTP suite with users, companies, sign-in |
| `TestRealistic*` | The realistic demo data against the rules of the ledger |
| `TestAccountMappings*`, `internal/accounting/mappings/postings.go` | Every account that automatic journals look up is on the page and in the docs |
| `internal/app/record_access.go` and its tests | Every id in a path, form or body names the company it belongs to |
| `make live-check` | Real Gotenberg and Mailpit |
