STATUS: RUNNING

- **Iteration:** 1
- **Branch:** `claude/gracious-wozniak-rbdyg5` (decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests. `main` is red at the lint step; this branch fixes that.
- **Phase:** 1. Phase 0 is closed.
- **In progress:** nothing half-done.
- **Next:** the rest of the access items with the sweeps as the measure: X-09, then S-03, S-04, S-12, S-28, S-29, S-08, S-22, S-25; then L-03 to L-08 (stock correctness) and F-23, F-13, F-28 (ledger correctness).
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Not possible here:** building the production image. Its `apk` step needs `dl-cdn.alpinelinux.org`, which the network refuses. The Compose wiring was tried with the same binaries in another base image.

## Tools built for this run

| Tool | Use |
|---|---|
| `go run ./scripts/integration -run '<regexp>'` | Every tagged suite on private database clones; fails on a skip. About 90 seconds for all |
| `.autopilot/live.sh [profile...]` | Migrations up, down to 000146 and up; seeds twice; server, worker and `TestRegressionFlow` per profile. About 14 minutes, paced by the rate limiter. Run it in the background |
| `TestTenantSweep` | An administrator of an empty company tries every seeded record, form and list of another |
| `TestScopedProfileSweep`, `TestAccessSweep*` | Every route per profile: anonymous, without permission, with permissions held in another company |
| `TestLinksLeadSomewhere` | Follows every link, form and asset of every page |
| `TestStaticSQLPlansAgainstTheSchema` | Plans every static SQL statement and lists the dynamic ones it cannot |
| `cmd/odyssey/suite_integration_test.go` | HTTP suite with users, companies, sign-in |
| `make live-check` | Real Gotenberg and Mailpit |
