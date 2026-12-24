STATUS: RUNNING

- **Iteration:** 1
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 1. Open in phase 0: P0-4 and P0-5.
- **In progress:** F-01, real recipients and PDFs for AR invoice and purchase order email. `jobs/sales_order_email_task.go` with `internal/sales/orders/pdf.go` is the pattern to follow.
- **Next:** S-27, S-26, S-13, S-14 with the tenant sweep X-03, then L-03 to L-08.
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Tools built for this run:** `scripts/integration` (all tagged suites on private clones, `RUN=` filters), `scripts/sqlcheck` (plans every static SQL statement), `cmd/odyssey/access_sweep_integration_test.go` (every route, three profiles), `cmd/odyssey/suite_integration_test.go` (HTTP suite with users, companies and sign-in).
- **Gates at `bc3d6be`:** build, vet, docs, tenancy and release checks, sqlc: pass. Lint failed, gofmt 44 files, integration 1 failure and 6 skips.
- **Last run, at `0d65782`:** lint, gofmt, unit, docs, tenancy, release-check: pass. Integration: 384 passed, one failure fixed before the commit and re-run alone.
- **Not run yet:** pdf-release-check, production-build-check, race, `TestRegressionFlow` against a live server, server and worker start per profile, down to 000146 on the full chain, real PDF and email checks.
