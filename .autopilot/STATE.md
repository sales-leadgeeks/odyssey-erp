STATUS: RUNNING

- **Iteration:** 2 (the prompt was sent again on 2026-12-25, on the same machine)
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests. `main` is red at the lint step; this branch fixes that.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** nothing.
- **Next:** the rest of Phase 1 in the backlog (Q-11, Q-12, Q-14 to Q-16, Q-19 and Q-21 are the largest). Rest of Q-13 (pages for retention, legal holds and disposal) and S-05 (single sign-on, decision 49) are open as well.
- **Migrations:** the next free number is 000197. None from 000147 on has been released, so they may still change.
- **Last green gates:**
  - At the commit of this file: unit tests, 729 integration tests (none skipped), lint, `tenancy-check`, `docs-check`, `release-check`.
  - `.autopilot/live.sh`: at `acfd8e2` migrations up, down to 000146 and up to 000196, seeds twice, `v0.10-core` 530, `v0.11-finance` 641 and `full` 713 route checks. Decision 95 has lowered the number for `v0.10-core` since.
- **Open reviews:** the tax of the year was rejected three times (last `acfd8e2`); all six findings and most of the smaller ones are fixed with the commit of this file, which the same reviewer has not confirmed yet. Other findings that are not fixed are in the backlog (L-27, L-28, F-76, F-77, Q-29, Q-33, Q-35).
- **Not run on the latest commits:** race tests, `pdf-release-check`, `production-build-check` as one command, PostgreSQL 17, an upgrade from 000124 with data, CI (it does not run for this branch).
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
