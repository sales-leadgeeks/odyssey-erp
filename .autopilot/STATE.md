STATUS: RUNNING

- **Iteration:** 4, begun on 2026-12-25 (the owner asked twice that day to fast-forward `main` and to continue with Phase 1).
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). `main` is fast-forwarded only when the owner asks; it was at the commit of this line. CI does not run for the branch: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** Q-14 to Q-16, manufacturing. Pages, planning, scheduling and signing are rebuilt on the server.
- **Next:** the rest of Phase 1 in the backlog. The largest are F-75 (official templates for Coretax, high for filing), F-46 (till), F-65 and F-66 (payment providers), L-16 (freight postings), L-26 (forms that ask for numbers of rows), Q-34 (menu by permission) and S-05 (single sign-on, decision 49). Rest of Q-13 (pages for retention, legal holds and disposal) is open as well.
- **Migrations:** the next free number is 000205. Those up to 000204 are on `main` and stay as they are. 000200 and 000202 to 000204 changed before they got there: a database that has an earlier version of them (it stood on this branch only) goes down to 000199 with its own files and up again.
- **Last green gates:**
  - At `5b95b2d`: unit tests, 778 integration tests (none skipped), lint, `tenancy-check`, `docs-check`, `release-check`, race tests of the packages that changed last, and `.autopilot/live.sh` (491, 673 and 762 route checks).
  - At `f34bca2`: race tests of 25 packages, `pdf-release-check`, `production-build-check`, and on PostgreSQL 17 every integration suite and the migrations up, down to 000146 and up.
- **Reviews of this iteration:** portal, closing by company, branches on entries, expense claims and settling them are approved. So are the warehouse with its migration (`5b95b2d`), the start pages and the payslips. Quality (`d653f3f`) and maintenance (`fec578c`) were reviewed for tenancy and permissions only.
- **Not run on the latest commits:** an upgrade from 000124 with data; CI, until `main` has them.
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
