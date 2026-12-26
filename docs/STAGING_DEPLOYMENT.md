# ODYSSEY ERP: STAGING DEPLOYMENT GUIDE

**Branch:** `staging`
**Target:** Self-managed staging VPS
**Workflow:** `.github/workflows/deploy-native.yml`
**Status:** Staging runbook; production credentials and data are out of scope

The v0.10.0 staging certification profile is `v0.10-core`. Complete the
[v0.10-core staging certification record](releases/v0.10-core-staging-certification.md)
for the exact candidate before changing any feature-matrix row to
`production-certified=yes`.

The current candidate is `v0.10.0-rc.11` (annotated tag and commit
`<short-sha>`, recorded when the tag is cut). Its lineage is the
superseded rc.10 tag `0745957` plus the rc.11 fix commits; it adds no
migration and keeps the `000124` ceiling. Do not move, recreate, or replace that tag while
collecting evidence.

Staging carried rows fabricated by the invalidated rc.10 certification run and
out-of-band schema objects (`FIND-009`, `FIND-010`), so before rc.11 is
deployed staging is rebuilt from an empty database: forensic dump, drop and
recreate, `migrate up` to `000124`, least-privileged certification role,
schema checksum, password rotation and `go run ./scripts/seed/staging`
(never `cmd/bootstrap-admin` for the certification identity). The
[staging preflight checklist](releases/v0.10-staging-preflight-checklist.md)
lists the rebuild as a prerequisite. On an environment that keeps its
database instead, run the read-only **Find** queries in the
[approval finalization remediation runbook](releases/v0.10-approval-finalization-remediation.md)
(any build from rc.1 through rc.9 was affected) and follow the
[tenancy scope rollout runbook](releases/v0.10-tenancy-scope-rollout.md)
before restarting on rc.11.

The final release gate checks that this record names the exact candidate tag and
contains completed evidence. An untouched template, unchecked checklist item,
pending result, or unreplaced evidence placeholder cannot pass the gate.

This runbook defines the staging deployment contract. Staging is isolated from
production by GitHub environment, secrets, filesystem paths, systemd units,
application port, database, and Redis instance.

## Deployment contract

The workflow deploys automatically after a successful `CI` workflow for the
`staging` branch. Pushing the annotated `v0.10.0-rc.11` tag also starts the
release-candidate deployment, so the candidate can run even before this
workflow reaches the repository's default branch. A manual dispatch using the
same tag remains available once the workflow is on the default branch. Every
deployment path verifies that the tag resolves to the checked-out commit and that the same
commit has a successful `CI` run before building.
It builds the Linux release artifacts once, creates `SHA256SUMS` and the
migration and web manifests, and packs them into the content-addressed release
bundle with `scripts/release/bundle.sh` (sorted names, fixed mtime and owner,
`gzip -n`). It then generates the SPDX SBOM *next to* the bundle as
`odyssey-v010-core-<sha>.sbom.spdx.json` with a commit-pinned
`anchore/sbom-action`. The SBOM is not inside the bundle and not in
`SHA256SUMS`: it carries a creation time and a random namespace, so including
it would give every rebuild of the same commit a new bundle digest, and the
VPS refuses a differing digest for a release that already exists. One GitHub
build-provenance attestation names both files as subjects, each with its own
digest. The workflow retains the bundle, the SBOM and both `.sha256` files as
a workflow artifact, then uploads the exact bundle to the VPS.
The VPS verifies the digests and profile/migration boundary before running
migrations, switching the release symlink atomically, restarting the staging
services, and verifying `http://127.0.0.1:8180/healthz`.

The certification lane must run `gh attestation verify` against the downloaded
bundle and the sibling SBOM, constrain the signer to this repository's
`deploy-native.yml` workflow, and retain both JSON verification results beside
the evidence log. A textual
provenance claim without that verification output is not sufficient for
`REL-003`.

An automatic `workflow_run` deployment is refused when the checked-out commit
exceeds migration `000124`; use the annotated candidate tag path for v0.10-core
certification instead of allowing the v0.11-finance line to drift into staging.

Configure a GitHub environment named `staging` with these secrets:

| Secret | Purpose |
| --- | --- |
| `STAGING_HOST` | Staging VPS hostname or IP address |
| `STAGING_USER` | SSH deployment user |
| `STAGING_SSH_KEY` | Private key for `STAGING_USER` |
| `STAGING_KNOWN_HOSTS` | Pre-approved host-key entry for `STAGING_HOST`; verify its fingerprint out of band |

Do not place `PRODUCTION_HOST`, `PRODUCTION_USER`, or
`PRODUCTION_SSH_KEY` in the staging environment. The workflow must never
target the production environment.

The `production` Go build tag in the workflow selects the deployable release
build, including production PDF behavior. It is a compile-time build choice;
the deployment target remains staging and runtime configuration uses
`APP_ENV=staging` and `RELEASE_PROFILE=v0.10-core`.

For the v0.10-core candidate, the uploaded bundle must contain migrations only
through `000124_scoped_rbac_global_compatibility`; migration `000125` and
v0.11-finance-only routes are outside this deployment profile. Keep the workflow
artifact URL, component digests, the sibling SBOM digest, provenance-attestation
URL and verification output for both subjects, and deployment run output in the certification evidence
record.

### Build-only reproducibility check

Before a candidate tag is pushed, dispatch `deploy-native.yml` twice from the
release branch with `build_only=true` and the same fixed `identity_tag` (for
example `v0.10.0-rc.11-repro`):

```bash
gh workflow run deploy-native.yml --ref release/v0.10.0-rc.11 \
  -f candidate_tag=v0.10.0-rc.11 -f build_only=true -f identity_tag=v0.10.0-rc.11-repro
```

A build-only run checks out the dispatch commit, takes the latest successful
push `CI` run for that commit on the branch instead of validating a tag, builds
the bundle and SBOM, and uploads `bundle-digest-<identity_tag>-<sha>` (the
bundle `.sha256` plus `BUILD_ENV` with `go version`). The second run downloads
the first run's digest artifact and fails, printing both digests and both build
environments, if the bundle digest differs; the first run records a baseline.
A build-only run has no `staging` environment, mints no attestation and skips
every host step, so its bundle is never deployed. The new inputs default to the
normal deployment path, so the certification lane's `candidate_tag` dispatch is
unchanged.

## VPS layout

Provision the staging host with an application user, a service user, and an
isolated root. The SSH deployment user must own the release directory and the
root directory so it can upload releases and update `current`; the service
user only needs to read the release files.

```bash
sudo useradd --system --create-home --home-dir /var/lib/odyssey \
  --shell /usr/sbin/nologin odyssey
sudo useradd --create-home --groups odyssey odyssey-deploy

sudo install -d -o odyssey-deploy -g odyssey -m 0755 /opt/odyssey-staging
sudo install -d -o odyssey-deploy -g odyssey -m 0755 \
  /opt/odyssey-staging/releases
sudo install -o odyssey -g odyssey -m 0640 /dev/null \
  /opt/odyssey-staging/.env
sudo install -d -o odyssey -g odyssey -m 0750 /var/lib/odyssey-staging
sudo install -d -o odyssey -g odyssey -m 0750 \
  /var/lib/odyssey-staging/storage
```

The deployment layout is:

```text
/opt/odyssey-staging/
├── .env
├── current -> releases/<short-sha>
└── releases/<short-sha>/
    ├── odyssey
    ├── worker
    ├── bootstrap-admin
    ├── migrate
    ├── migrations/
    └── web/
```

Create `/opt/odyssey-staging/.env` outside release directories:

```bash
APP_ENV=staging
RELEASE_PROFILE=v0.10-core
APP_ADDR=127.0.0.1:8180
LOG_FORMAT=json

PG_DSN=postgres://odyssey_staging:password@db-host:5432/odyssey_staging?sslmode=require
REDIS_ADDR=redis-staging-host:6379

SESSION_SECRET=replace-with-a-staging-only-random-secret
SESSION_TTL=720h
CSRF_SECRET=replace-with-a-different-staging-only-secret

CONNECTORS_DEVELOPMENT_MODE=false
GOTENBERG_URL=http://127.0.0.1:3000

CMMS_SYSTEM_USER_ID=replace-with-the-seeded-admin-user-id

DOCUMENT_STORAGE_DRIVER=local
DOCUMENT_STORAGE_DIR=/var/lib/odyssey-staging/storage
```

`DOCUMENT_STORAGE_DIR` is the single directory in which the web process and the
worker read and write document blobs (uploads, OCR and disposition jobs). It
must be outside `/opt/odyssey-staging/releases/` and `current`, which are
replaced on every deploy, and owned `odyssey:odyssey` with mode `0750`. When it
is empty, staging and production fall back to `/var/lib/odyssey/storage`;
development uses the relative `data/storage`. Both binaries create a missing
directory with mode `0750` and probe that they can write it at start, never
changing its mode; in staging and production a failed check stops the process.
The deployment host script reads the value from `.env` and, before migrating or
restarting anything, fails unless the directory exists and is
`odyssey:odyssey 750` (systemd units) or writable by the deploy account
(supervised-process fallback). It does not create the directory: the operator
does, as root, with the commands above. Board packs keep `BOARD_PACK_STORAGE`.

Releases up to v0.10.0-rc.10 wrote document blobs under the release-relative
`./data/storage`. Those blobs are orphaned by this setting. On an environment
that keeps its database, copy the previous release's `data/storage` into
`DOCUMENT_STORAGE_DIR` (preserving the `company-<id>/` layout, owned
`odyssey:odyssey`) before restarting; a staging database rebuilt from empty
needs no copy.

`CMMS_SYSTEM_USER_ID` is the `users.id` the worker's hourly CMMS PM scan
records as requester and actor of the work orders it generates. With `0` (the
default) that is `WORKER_SYSTEM_USER_ID`; under `v0.10-core` the scan is
disabled instead, and the worker logs a warning at start and on every scheduled
run. Staging uses the seeded admin user. The `POST /cmms/pm-schedules/run-due` route does not use it;
it records the signed-in user.

Use a staging-only database and Redis namespace. Never point staging at the
production `PG_DSN`, `REDIS_ADDR`, session secrets, or connector credentials.

`RELEASE_PROFILE` is required explicitly by the application configuration and
release gates. Accepted values are `v0.10-core`, `v0.11-finance`, and `full`;
staging uses `v0.10-core` so only the five bounded v0.10.0 capabilities are
exposed for certification. `v0.11-finance` selects those five capabilities plus
Finance automation for the isolated finance sandbox, but remains not
production-certified and must not be used to promote the bounded v0.10.0
release. Do not use an unset or ad-hoc profile in a staging evidence run.

### Worker database pool and PostgreSQL settings

Since rc.9 the worker opens its PostgreSQL pool with 16 connections by default.
The worker runs 5 concurrent tasks and logs a startup warning when the
effective pool is below 3 x that concurrency (15): AP invoice processing holds
one connection for its advisory lock while nested transactions borrow more. The
web process ignores the setting below and keeps pgx's default pool size
(`max(4, NumCPU)`).

To change the worker pool size, set `PG_MAX_CONNS` in
`/opt/odyssey-staging/.env` (a positive integer, for example
`PG_MAX_CONNS=24`; omit the variable rather than leaving it empty). The
worker resolves its pool size in this order:

1. `PG_MAX_CONNS`, when set (the supported setting);
2. pgx's `pool_max_conns` parameter in the worker's `PG_DSN`, if present;
3. the built-in default of 16.

Do not put `pool_max_conns` into the shared `/opt/odyssey-staging/.env`
`PG_DSN`: the deployment's `migrate` step connects with the same `PG_DSN`
through `lib/pq`, which forwards unknown parameters to the server as run-time
settings, and PostgreSQL rejects `pool_max_conns`. `PG_MAX_CONNS` is a separate
variable, so it is safe in the shared file and does not reach `migrate`.

Before deploying the candidate, record in the preflight:

- `SHOW max_connections;` and the current connection count
  (`SELECT count(*) FROM pg_stat_activity;`): the worker can now hold up to 16
  connections (up to 12 more than before rc.9) in addition to the web pool,
  `migrate`, and operator sessions; confirm the headroom.
- `SHOW idle_in_transaction_session_timeout;`: record the raw output; no
  minimum is required. Payslip delivery holds the payslip row lock in an open
  transaction while it renders and sends the email (bounded by a 10s SMTP dial
  deadline, a 60s SMTP I/O deadline, and the 3-minute task timeout), and AP
  invoice processing holds an idle transaction for its advisory lock. Both
  set a transaction-local `idle_in_transaction_session_timeout` themselves
  (4 minutes for payslip delivery, 6 minutes for the AP lock; just above their
  task timeouts of 3 and 5 minutes), which overrides the server, database, and
  role setting for those transactions only, so a lower or unset server value
  neither kills a healthy send nor leaves an orphaned lock indefinitely. The
  database role must be allowed to set the parameter (the default for ordinary
  roles).

- Over-reserved delivery orders (delivery over-delivery guard). Existing
  over-reserved draft/confirmed delivery orders must be cancelled before
  deploying; they will fail Confirm. Find them with this read-only query and
  record its output (expected: no rows):

  ```sql
  SELECT sol.sales_order_id, sol.id AS sales_order_line_id, sol.quantity, sol.quantity_delivered,
         SUM(dol.quantity_to_deliver) AS open_quantity,
         array_agg(d.doc_number ORDER BY d.id) AS open_delivery_orders
  FROM sales_order_lines sol
  JOIN delivery_order_lines dol ON dol.sales_order_line_id = sol.id
  JOIN delivery_orders d ON d.id = dol.delivery_order_id
  WHERE d.status IN ('DRAFT','CONFIRMED','IN_TRANSIT')
  GROUP BY sol.sales_order_id, sol.id, sol.quantity, sol.quantity_delivered
  HAVING SUM(dol.quantity_to_deliver) > sol.quantity - sol.quantity_delivered
  ORDER BY sol.sales_order_id, sol.id;
  ```

- Duplicate live AR invoices or credit notes (migrations `000135` and `000136`,
  main/v0.11 line only). Both abort on live duplicates and leave the migration
  version dirty. Run the two read-only finders in
  [Order-to-Cash Audit Data Checks](operations/o2c-audit-data-checks.md#duplicate-live-invoices-and-credit-notes-before-000135--000136)
  before migrating (expected: no rows); remediation is in the migration headers.

Payslip email delivery is at-least-once: `delivered_at` is committed only after
the SMTP server accepts the message, so a crash or lost database connection
between that acceptance and the commit re-sends the payslip on retry (recorded
as `FIND-006` in the certification record). A concurrent duplicate task skips
the locked row instead of sending.

## Systemd services

Create `/etc/systemd/system/odyssey-staging.service`:

```ini
[Unit]
Description=Odyssey ERP Staging Application
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=odyssey
Group=odyssey
WorkingDirectory=/opt/odyssey-staging/current
StateDirectory=odyssey-staging
StateDirectoryMode=0750
EnvironmentFile=/opt/odyssey-staging/.env
ExecStart=/opt/odyssey-staging/current/odyssey
Restart=on-failure
RestartSec=10
StartLimitIntervalSec=60
StartLimitBurst=3
KillMode=process
KillSignal=SIGTERM
TimeoutStopSec=30
StandardOutput=journal
StandardError=journal
SyslogIdentifier=odyssey-staging
PrivateTmp=yes
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
```

Create `/etc/systemd/system/odyssey-staging-worker.service`:

```ini
[Unit]
Description=Odyssey ERP Staging Worker
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=odyssey
Group=odyssey
WorkingDirectory=/opt/odyssey-staging/current
StateDirectory=odyssey-staging
StateDirectoryMode=0750
EnvironmentFile=/opt/odyssey-staging/.env
ExecStart=/opt/odyssey-staging/current/worker
Restart=on-failure
RestartSec=10
StartLimitIntervalSec=60
StartLimitBurst=3
KillMode=process
KillSignal=SIGTERM
TimeoutStopSec=30
StandardOutput=journal
StandardError=journal
SyslogIdentifier=odyssey-staging-worker
PrivateTmp=yes
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
```

Enable the services and grant the deployment user only the required
passwordless systemd operations:

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now odyssey-staging.service odyssey-staging-worker.service
```

For example, create `/etc/sudoers.d/odyssey-staging-deploy` with `visudo`:

```text
odyssey-deploy ALL=(root) NOPASSWD: /usr/bin/systemctl restart odyssey-staging.service, /usr/bin/systemctl restart odyssey-staging-worker.service, /usr/bin/systemctl --no-pager --full status odyssey-staging.service, /usr/bin/systemctl --no-pager --full status odyssey-staging-worker.service
```

Validate the rule before enabling the workflow:

```bash
sudo visudo -cf /etc/sudoers.d/odyssey-staging-deploy
sudo -u odyssey-deploy sudo -n systemctl status odyssey-staging.service
```

The deployment workflow refuses to start a second supervised process if the
systemd restart path is unavailable and port `8180` is already occupied. Keep
`ss` installed on hosts that use this fallback and resolve the owning process
through the staging service account before retrying.

## Verification and rollback

After a deployment, verify the local health endpoint and service logs:

```bash
curl -fsS http://127.0.0.1:8180/healthz
sudo systemctl --no-pager --full status odyssey-staging.service odyssey-staging-worker.service
sudo journalctl -u odyssey-staging.service -u odyssey-staging-worker.service -n 100
```

Record the deployment commit, artifact digest, migration/schema checksum,
backup/restore result, core capability journeys, tenant-isolation tests, and
the 60-minute observation window in the [staging certification record](releases/v0.10-core-staging-certification.md).
The deployment health check is only a transport check; it is not feature or
production certification.

The workflow runs migrations before changing the `current` symlink. To roll
back application code, point the symlink at a previously verified staging
release and restart only the staging services:

```bash
sudo ln -sfn /opt/odyssey-staging/releases/<previous-short-sha> \
  /opt/odyssey-staging/current
sudo systemctl restart odyssey-staging.service odyssey-staging-worker.service
curl -fsS http://127.0.0.1:8180/healthz
```

Database rollback requires a tested staging backup and a migration-specific
recovery procedure. Do not run production rollback commands against staging or
vice versa.
