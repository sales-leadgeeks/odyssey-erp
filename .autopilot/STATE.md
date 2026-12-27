STATUS: RUNNING

- **Iteration:** 7, since 2026-12-26 (the owner asked to fast-forward `main` and to go on).
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). `main` is fast-forwarded only when the owner asks; it is at `e6d5d7b`, with CI green, and the branch is ahead of it. CI does not run for the branch: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 3, with the parts of 4 and 5 that did not have to wait. Phases 0 and 2 are closed. Of Phase 1 the low items that remain are listed in the backlog as `todo`; none blocks.
- **Done in iteration 7:** D-14; RP-1 to RP-4, QM-1 to QM-3, FA-1 to FA-6, CN-1 to CN-4, CN-7, CN-8, CM-1 to CM-3, DI-1, DI-2, PL-1 to PL-6, MP-1 to MP-3, DO-1, DO-2, S-41, S-56, Q-05, Q-22, BR-1, BR-2, SEC-1, N-0. Decisions 136 to 206.
- **Begun and not finished:** N-1, CN-5 and QM-3b, as patches in `.autopilot/plans/` without the generated code (`make sqlc-gen` after applying). Nothing else is on any machine only.
- **Next:** N-1, N-9 and N-2, without which no real company can begin; CN-5, CN-6; QM-3b; then the depth streams of Phase 4. F-82 is blocked: it needs files of the tax office.
- **Pace:** eight agents at once used up the weekly allowance of the owner on 2026-12-26. Two or three at a time are enough: one builds, one reviews.
- **Migrations:** those up to 000225 are on `main` and stay as they are; the branch has 000226 to 000284, not every number in between. **`migrate up` skips a number that is lower than the version of the database**, so whatever is new starts at **000285**, the drafts in `.autopilot/plans/` as well. Databases that were migrated from the branch before this iteration ended have to be made again (000257 and 000268 to 000270 changed or came later than higher numbers).
- **Last green gates**, on 2026-12-27:
  - `c35bd12`: all integration suites, 1133 passed and none failed or skipped (19 minutes beside two builders); unit tests, lint, vet, tenancy, docs and release checks; `pdf-release-check`, `production-build-check`; `make vuln-check` with 0 vulnerabilities (14 before).
  - The same on PostgreSQL 17: 1124 passed. Six suites of the backups cannot run there on this machine, whose `pg_dump` is of version 16; three timed out under load and passed alone.
  - `.autopilot/live.sh`: up, down to 000146 and up to 000282, seeded twice; server and worker in all three profiles. One page of a new installation was not found (the days of a forecast that was never calculated), corrected in `f954df3`.
  - `.autopilot/upgrade.sh`: a database with demonstration data from `main` (000225) to 000282: balances and stock the same, every entry balances, the server starts.
- **Who proves that nothing happens twice (D-10):** `TestNothingHappensTwice` for purchase to payment and quotation to money; and for the rest `TestTwoAtTheSameTill`, `TestGoodsComeBackOneByOne`, `TestAPayrollIsPaidAndReversed`, `TestPaymentsAndReversalsAtOnce`, `TestABatchOnItsWayStaysAsItIs`, `TestOneOrderIsCompletedByTwoAtOnce`, `TestCompaniesRevalueAtOnce`, `TestSimultaneousStartsMakeOneCloseRun`, `TestMoneyMovesBetweenBankAccounts`, `TestAWaveIsPickedOnThePage`, `TestMoneyThatSettlesNoInvoice`, `TestDisposeWaitsForACloseAndNeedsOneConnection`.
- **Not run:** CI, until `main` has the commits; the production image (below); timers of systemd, a real bucket, and every real provider; Firefox, Safari and a real identity provider for single sign-on; the official template of Coretax.
- **Disk:** the Go build cache grows to 49 GB within an iteration and fills the disk (twice so far). `find ~/.cache/go-build -type f -mmin +120 -delete` is safe while tests run.
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Not possible here:** building the production image. Its `apk` step needs `dl-cdn.alpinelinux.org`, which the network refuses. Documentation of providers (`docs.midtrans.com`, `developers.bri.co.id`, `developer.bca.co.id`) is refused as well; contracts were read from published clients and modules. The Compose wiring was tried with the same binaries in another base image.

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
