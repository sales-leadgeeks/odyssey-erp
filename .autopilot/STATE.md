STATUS: RUNNING

- **Iteration:** 1
- **Branch:** `claude/gracious-wozniak-rbdyg5` (see decision 1). CI does not run for it: `ci.yml` triggers on `main`, `staging`, release branches and pull requests.
- **Phase:** 0, with `[S]` items from phase 1 taken early.
- **In progress:** P0-8 (finance inventory).
- **Environment:** `bash .autopilot/setup.sh && source ~/.odyssey-auto/env.sh`. Docker works after `dockerd` is started. The host exports AWS credentials; `env.sh` unsets them, never use them.
- **Gates at `bc3d6be`:** build, vet, docs-check, tenancy-check, release-check, sqlc diff: pass. Lint: failed (v1 config). gofmt: 44 files. Unit: pass once `AWS_CA_BUNDLE` is unset. `seed` twice: pass; `seed-realistic` after `seed`: fails (P0-4). Integration: 1 failure, 6 skips.
- **Last green:** `a0d318c`: lint, gofmt, docs-check, integration (252 passed, no skips).
- **Not run yet:** pdf-release-check, production-build-check, race, route sweep, three-profile start, down to 000146, real PDF and email checks.
