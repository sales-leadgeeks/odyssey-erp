STATUS: RUNNING

- **Iteration:** 6, on 2026-12-26 (the owner asked to fast-forward `main`, to finish the low items of Phase 1 and to start Phase 2).
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). `main` is fast-forwarded only when the owner asks; it is at `b45cca4`, with CI green, and the branch is ahead of it. CI does not run for the branch: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 2. Phase 0 is closed. Of Phase 1 the low items that remain are listed in the backlog as `todo`; none blocks.
- **Done in iteration 6:** the low items F-49, F-52, L-27, Q-29, Q-30, Q-32, Q-33, Q-35, S-32, S-34, S-36, S-38, S-49, S-50 and S-52, and of Phase 2 everything but D-14. Decisions 125 to 135.
- **In progress:** nothing.
- **Next:** D-14 (SQL in Go names its company, first in `internal/distribution`), then the exit check of Phase 2, then Phase 3 (F-76, F-83, Q-24, Q-25 and S-48 belong to it). F-82 is blocked: it needs files of the tax office.
- **Migrations:** the next free number is 000226. Those up to 000216 are on `main` and stay as they are. 000217 to 000225 are on the branch only; 000218, 000220 and 000225 changed after they were first pushed.
- **Last green gates:**
  - At `32eeea6`: 922 integration tests (none skipped) on PostgreSQL 15, unit tests, lint, `tenancy-check` (its allowlist is empty now), `sqlc diff`, `docs-check`, `release-check`.
  - At `9d93e8a`, one small commit before: `.autopilot/live.sh` with 491, 711 and 803 route checks under the three profiles, migrations up, down to 000146 and up, seeds twice; race tests of what changed last.
  - At `e62a3f6`: all 919 integration tests on PostgreSQL 17, race tests of 26 packages, `pdf-release-check`, `production-build-check`, and the upgrade: a database of `b45cca4` with all seeds went up to 000225, down to 000216 and up again, and the new seeds ran on it.
- **Reviews of this iteration:** three reviewers, eight rounds. Each round but the first found something that had to be fixed, and it is fixed with a test: a role that outlived its withdrawal, a payment batch that stopped after its first supplier, partial credit notes above the invoice, a movement read as goods, seeders that ran only once. The last round asked for one expression in `leftToCredit`, which `32eeea6` changes as described; nobody has looked at that commit again.
- **Who proves that nothing happens twice (D-10):** `TestNothingHappensTwice` for purchase to payment and quotation to money; and for the rest `TestTwoAtTheSameTill`, `TestGoodsComeBackOneByOne`, `TestAPayrollIsPaidAndReversed`, `TestPaymentsAndReversalsAtOnce`, `TestABatchOnItsWayStaysAsItIs`, `TestOneOrderIsCompletedByTwoAtOnce`, `TestCompaniesRevalueAtOnce`, `TestSimultaneousStartsMakeOneCloseRun`, `TestMoneyMovesBetweenBankAccounts`, `TestAWaveIsPickedOnThePage`, `TestMoneyThatSettlesNoInvoice`, `TestDisposeWaitsForACloseAndNeedsOneConnection`.
- **Not run:** CI, until `main` has the commits; the production image (below); Firefox, Safari and a real identity provider for single sign-on; the official template of Coretax.
- **Disk:** the Go build cache grows to 49 GB within an iteration and fills the disk (twice so far). `find ~/.cache/go-build -type f -mmin +120 -delete` is safe while tests run.
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Not possible here:** building the production image. Its `apk` step needs `dl-cdn.alpinelinux.org`, which the network refuses. The Compose wiring was tried with the same binaries in another base image.

## Tools built for this run

| Tool | Use |
|---|---|
| `go run ./scripts/integration -run '<regexp>'` | Every tagged suite on private database clones; fails on a skip. About 4 minutes for all |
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
| `TestRealisticEditPagesNoticeOthers`, `TestAViewerChangesNothing` | Every page that changes a record notices what others have changed; nobody who may only look changes anything |
| `TestNothingHappensTwice` | A whole trade, every action twice at once, reconciled at the end |
| `make live-check` | Real Gotenberg and Mailpit |
