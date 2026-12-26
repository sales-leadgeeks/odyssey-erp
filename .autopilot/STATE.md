STATUS: RUNNING

- **Iteration:** 5, on 2026-12-26 (the owner asked to fast-forward `main` and to continue).
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). `main` is fast-forwarded only when the owner asks; it is at `8f517c3`, with CI green, and the branch is ahead of it. CI does not run for the branch: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 1. Phase 0 is closed.
- **Done in iteration 5:** F-73 withholding with the invoice and without a tax number (`3e97e4c`), F-78 and S-46 unused money in foreign currencies (`ae44df4`), F-26 revaluation at the end of a month (`b2eaf43`, `405aabb`), L-29 lots and serial numbers of deliveries and sales (`1e3b7ea`, `261094d`), a part of S-50. Decisions 122 to 124. Found on the way and fixed: no page asked for the tax number of a supplier; the list of goods on the page of a delivery was always empty.
- **In progress:** nothing.
- **Next:** what is left of Phase 1 is low: F-55, F-59 (J1), F-72, L-27, L-28, Q-29, Q-30, Q-32, Q-33, Q-35, S-49, S-50, S-52. F-76, F-83, Q-24, Q-25 and S-48 belong to Phase 3, S-51 to Phase 5. F-82 is blocked: it needs files of the tax office. Then Phase 2.
- **Migrations:** the next free number is 000217. Those up to 000213 are on `main` and stay as they are. 000214 to 000216 changed after they were first committed, but not since they were pushed.
- **Last green gates, at `261094d`:**
  - unit tests, 848 integration tests (none skipped) on PostgreSQL 15 and again on 17, migrations up, down to 000146 and up on 17, lint, `tenancy-check`, `docs-check`, `release-check`.
  - At `405aabb`, before the last small fix of the lots: `pdf-release-check`, `production-build-check`, race tests of 40 packages, and `.autopilot/live.sh` with 491, 707 and 799 route checks under the three profiles.
  - Upgrade: at `24207c4`, a database of `5ed11da` (schema 000124, its seed and 4,000 invoices more) went up to 000213. A database of `8f517c3` with the seeds went up to 000216, down and up again.
- **Reviews of this iteration:** one reviewer looked at every step of the finance work, four rounds; each round found something that had to be fixed, and it is fixed with a test (deadlocks, a permission, a hang with few connections, reversals in the wrong month). The finance work is approved. For the lots he asked for one more change, which is in `261094d` as he described it, with a test for both orders; nobody has looked at that commit again.
- **Not run:** CI, until `main` has the commits; the production image (below); Firefox, Safari and a real identity provider for single sign-on; the official template of Coretax.
- **Disk:** the Go build cache grows to 49 GB within an iteration and fills the disk (twice so far). `find ~/.cache/go-build -type f -mmin +120 -delete` is safe while tests run.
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
