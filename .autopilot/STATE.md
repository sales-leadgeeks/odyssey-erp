STATUS: RUNNING

- **Iteration:** 8, since 2026-12-28 Jakarta (the owner asked to fast-forward `main` and to go on).
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). `main` is fast-forwarded only when the owner asks; it is at `ff7e778`. **Its CI is red**, before any test: `ubuntu-latest` has become 26.04, and the job names packages of 24.04. The commit "ci: name the runner whose packages the job names" on the branch names `ubuntu-24.04` and gives the suites 40 minutes; the steps were repeated here with the environment of `ci.yml` and pass. So `main` needs the next fast-forward.
- **Phase:** 3, with the parts of 4 and 5 that did not have to wait. Phases 0 and 2 are closed. Of Phase 1 the low items that remain are listed in the backlog as `todo`; none blocks.
- **Done in iteration 8:** S-51, S-53, CN-5, N-1, N-2, N-4, N-5, N-6, N-8, N-9, P4-1. Decisions 207 to 214. (Iteration 7: D-14; RP-1 to RP-4, QM-1 to QM-3, FA-1 to FA-6, CN-1 to CN-4, CN-7, CN-8, CM, DI, PL, MP, DO-1, DO-2, BR, SEC-1, N-0.)
- **Begun and not finished:** CN-6 (carrier, `local/carrier`, second review), N-7 (units per product, `local/units`), N-3 (down payments, `local/advances`): on local branches of one machine, whoever starts on another builds them again from the backlog. QM-3b as a patch in `.autopilot/plans/`.
- **Next:** CN-6, N-7 and N-3 to the end; QM-3b, P4-2 and the other depth streams of Phase 4 (each new module joins `internal/modules`); N-10 needs a policy of the owner. F-82 is blocked: it needs files of the tax office.
- **Pace:** eight agents at once used up the weekly allowance of the owner on 2026-12-26. Two or three at a time are enough: one builds, one reviews. Four runs of the integration suites at once use up the memory (16 GB) and one of them is killed; two are fine.
- **Migrations:** `main` has those up to 000284; the branch adds 000285 to 000288, 000292, 000294 to 000296, 000298, 000301 and 000302. Given out: 000299 CN-6, 000303 and 000304 N-7, 000305 and 000306 N-3. Next free: 000307. **`migrate up` skips a number that is lower than the version of the database**, so all of them go to `main` together, and databases migrated from the branch in between have to be made again.
- **Last green gates**, on 2026-12-28 (Jakarta):
  - `29876af`: all integration suites, 1250 passed and none failed or skipped (22 minutes with two shards beside three builders); unit tests, lint, tenancy, release and docs checks.
  - `a73fbfd` (iteration 7): `.autopilot/live.sh`, `.autopilot/upgrade.sh`, `pdf-release-check`, `production-build-check`, `make vuln-check`. **To be repeated** before the next fast-forward.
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
