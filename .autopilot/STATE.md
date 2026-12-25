STATUS: RUNNING

- **Iteration:** 4 ended on 2026-12-26 (begun on 2026-12-25, when the owner asked twice to fast-forward `main` and to continue with Phase 1).
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). `main` is fast-forwarded only when the owner asks; it is at `367c757`, with CI green, and the branch is ahead of it. CI does not run for the branch: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 1. Phase 0 is closed.
- **Done in iteration 4:** Q-14 to Q-16 manufacturing (`3465a6b` and its reviews), Q-34 menu (`c16b994`), L-16 (`26fa0fd`), F-65 and F-66 online payments (`738672b`, `bf21951`), F-79 calendar (`15def44`), F-48 statements (`63b1c0e`), F-46 till (`2ed55f0`, `6d0fe2d`), F-61, F-77 and F-81 (`c7b85d0`), Q-13 disposal (`00334a6`, `99be118`), F-68 (`be0b498`), F-75 Coretax (`b06fa7e`, `496a9df`), S-05 single sign-on (`d78af55`, `2e4a4a3`, `1df371b`), L-26 (`24207c4`), X-07 (`2d21e0d`), X-10 (`fef1f75`); the last answers to reviews are in `8ba27f5` and `0db11a8`.
- **In progress:** nothing.
- **Next:** the rest of Phase 1 in the backlog, all medium or low: F-73 (withholding with the invoice), F-78 with S-46 (unused money in foreign currencies), L-29 (lots on deliveries and at the till), F-55, F-59, F-72, L-27, L-28, Q-29, Q-30, Q-32, Q-33, Q-35, S-49, S-50. F-76, Q-24, Q-25 and S-48 belong to Phase 3. F-82 is blocked: it needs files of the tax office. Then Phase 2.
- **Migrations:** the next free number is 000214. Those up to 000204 are on `main` and stay as they are. 000209, 000210 and 000212 changed after they were pushed to this branch: a database that has an earlier version of them goes down to 000208 with its own files and up again.
- **Last green gates, at `0db11a8`:**
  - unit tests, 832 integration tests (none skipped) on PostgreSQL 15 and again on 17, lint, `tenancy-check`, `docs-check`, `release-check`, race tests of the packages that changed last. `pdf-release-check`, `production-build-check` and race tests of 31 packages at `8ba27f5`. Migrations up, down to 000146 and up on PostgreSQL 17 at `24207c4`; none came after it.
  - `.autopilot/live.sh`: 491, 703 and 795 route checks under the three profiles.
  - Upgrade, at `24207c4`: a database of `5ed11da`, whose schema ends at 000124, with its seed and 4,000 invoices more, went up to 000213; the server of today opened 256 pages on it without an error.
- **Reviews of this iteration:** every migration, and everything about the ledger, tax, payments, stock, tenancy and sign-in, was reviewed by fresh subagents, sign-in and disposal several times; what had to be fixed is fixed. The last two confirmations (`8ba27f5`, `0db11a8`) are approved; the commit of this line adds the two small points of the second.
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
