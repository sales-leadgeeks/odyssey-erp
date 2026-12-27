# Odyssey ERP: Developer Setup & Contribution Guide

Welcome to the developer documentation for Odyssey ERP! This guide is designed to help you set up your local development environment, understand the project structure, and contribute to the codebase.

For current capability and release status, see the [Authoritative Feature Matrix](reference/feature-matrix.md).

## Prerequisites & Installation

Before you begin, ensure you have the following installed on your machine:
- **Go 1.24+**: The primary programming language.
- **Docker and Docker Compose**: For running backing services and the app in isolated environments.
- **PostgreSQL 17**: The primary database (can be run via Docker).
- **Valkey/Redis 8**: For session storage, caching, and background job queues (can be run via Docker).
- **Air**: For hot reload during development.
- **golangci-lint**: For code linting.
- **sqlc**: For generating Go code from SQL queries.

| Document | Description |
|----------|-------------|
| [Overview](architecture/arsitektur.md) | Arsitektur modular monolith |

1. **Clone the repository:**
   ```bash
   git clone https://github.com/noah-isme/odyssey-erp.git
   cd odyssey-erp
   ```

### Development
| Document | Description |
|----------|-------------|
| [Handler Guidelines](guides/handlers.md) | Pola handler HTTP |
| [Testing Guide](guides/testing-runbook.md) | Menjalankan tests |
| [Test Coverage Hardening Audit (2026-08-09)](archive/audits/test-coverage-hardening-2026-08-09.md) | Coverage baseline dan tindak lanjut modul berisiko tinggi |

3. **Start the backing services:**
   ```bash
   docker compose up -d
   ```

4. **Run database migrations and seed data:**
   ```bash
   make migrate-up
   make seed
   ```

5. **Start the application with hot reload:**
   ```bash
   ~/go/bin/air  # Or alternatively, run `make dev`
   ```

Access the application at [http://localhost:4005](http://localhost:4005).

## Configuration Reference

The application is configured using environment variables, typically loaded from a `.env` file in the project root.

| Version | Notes |
|---------|-------|
| [v0.10.0-rc.11](releases/VERSION_HISTORY.md#v0100-rc11--certification-defect-fixes) | **Current release candidate** — fixes for the defects the invalidated rc.10 certification run hid (documents, CMMS routes, AR/AP posting and audit, workspace company scoping, shared document storage, reproducible bundle, delivery actor, stock-movement audit, staging seeder, schema checksum gate) on top of the superseded rc.10 tag; staging is rebuilt from an empty database before certification; tag pending; migration ceiling `000124`; not production-certified |
| [rc.11 Staging Rebuild](releases/v0.10-rc11-staging-rebuild.md) | Destructive, approval-gated runbook that rebuilds staging from an empty database before rc.11 certification (forensic dump, migrate, role grants, schema checksum, seeding) |
| [Tenancy Scope Rollout](releases/v0.10-tenancy-scope-rollout.md) | Upgrade, backfill and `RBAC_GLOBAL_ROLES` steps for the rc.11 workspace company scoping |
| [v0.10.0-rc.10](releases/VERSION_HISTORY.md#v0100-rc10--approval-finalization-fix-superseded) | Approval finalization fix on top of the superseded rc.9 tag (2026-10-07); tagged and deployed to staging; its certification run was invalidated; superseded by rc.11; never certified |
| [Approval Finalization Remediation](releases/v0.10-approval-finalization-remediation.md) | Find and repair LEAVE, PO, RFQ award, and payroll records finalized wrongly by the approval engine defect in v0.10.0-rc.1 through rc.9 |
| [v0.10.0-rc.9](releases/VERSION_HISTORY.md#v0100-rc9--worker-idempotency-and-attribution-fixes-superseded) | Worker idempotency, attribution, and release-profile gating fixes (2026-10-04); tagged and deployed to staging, superseded by rc.10 before staging certification ran; never certified |
| [v0.10.0-rc.3](releases/v0.10.0-rc.3.md) | VPS deployment target and hosted-blueprint removal on top of Coretax/PPh 21 release-test completion (2026-08-10); superseded by the rc.8 line; not production-certified |
| [v0.9.1](releases/v0.9.1.md) | **Latest named release** — Enterprise UI/UX overhaul (2026-05-28) |
| [Version and Progress Report](releases/VERSION_HISTORY.md) | Differences between releases and post-v0.9.1 implementation progress |
| [v0.11-finance Preparation Handoff](releases/v0.11-finance-prep-handoff.md) | Treasury + P2P preparation candidate, evidence gates, and explicit non-certification status |
| [Production Release Checklist](releases/production-release-checklist.md) | Code, certification, operations, deployment, and rollback gates |
| [VPS Production Deployment](DEPLOYMENT.md) | Self-managed VPS runbook for systemd, Nginx, backups, health checks, and rollback |
| [Backup and restore](guides/backup-and-restore.md) | Encrypted backups every hour, day and month, how to bring one back, and how to practise |
| [v0.9.0](releases/v0.9.0.md) | Phase 9 — Sales & AR complete |
| [v0.8.0](releases/v0.8.0.md) | Phase 8 — Board Pack |
| [v0.7.0](releases/v0.7.0.md) | Phase 7 |

## Make Targets Reference

The `Makefile` provides convenient shortcuts for common tasks:

- `make dev` — Run the full Docker Compose stack in the foreground.
- `make build` — Compile application binaries.
- `make test` — Run Go tests.
- `make lint` — Run `golangci-lint`.
- `make migrate-up` — Apply all database schema migrations.
- `make migrate-status` — Print the applied migration version from the configured database.
- `make test-migrate` — Run repository migration safety tests.
- `MIGRATION_STEPS=N make migrate-down` — Roll back exactly `N` migrations; the default is one.
- `make seed` — Load development seed data into the database.
- `make sqlc-gen` — Regenerate Go bindings from SQL queries using `sqlc`.
- `make vuln-check` — Compare what the programs call with the Go vulnerability database.
- `make docs-check` — Verify documentation links.
- `RELEASE_PROFILE=v0.11-finance make finance-sandbox-check` — Validate the
  structured finance-sandbox evidence handoff without treating open external
  evidence as complete.
- `RELEASE_PROFILE=v0.10-core make production-release-check` — Run the final tagged release gate.

## Docker Compose Architecture

The project's docker-compose defines the following services:

- **app**: Go HTTP server, port 4005
- **worker**: Asynq background worker
- **db**: PostgreSQL 17, port 5432
- **redis**: Valkey 8, port 6379
- **gotenberg**: PDF generation, port 3000

## Project Structure Walkthrough

*(Full directory tree is documented in the project's architecture documentation)*
Typical Go layout is used with modules for domain boundaries.

## Development Workflow

1. Create a feature branch
2. Make your changes
3. Run `make lint && make test`
4. Commit your changes with conventional commits
5. Push and create a Pull Request

## Module Development Guide (Step-by-Step)

When adding a new domain module, follow these steps:

1. **Database Schema:** Create a new migration for the tables needed.
2. **SQL Queries:** Add the required CRUD queries in the module-specific file under `sql/queries/`.
3. **Generate Models:** Run `make sqlc-gen` to generate the Go structs and interface.
4. **Service Layer:** Create the service incorporating business logic.
5. **HTTP Handlers:** Create the HTTP handlers to handle web requests. Register the routes.
6. **Templates:** Create the necessary HTML views.

## Database Development

1. Create the next numbered migration files under `migrations/`.
2. Write SQL queries in the module-specific file under `sql/queries/`.
3. Run `make sqlc-gen`
4. Run `make migrate-up`

## Template Development

- **Layout Hierarchy:** `base.html` → `authenticated.html` → page template
- Use partials for reusable elements
- CSS goes in `web/static/css/`
- JS goes in `web/static/js/`

## Testing Guide

- **Unit tests:** `go test ./...`
- **E2E tests:** Playwright (`npx playwright test`)
- **Test env:** `ODYSSEY_TEST_MODE=1 GOTENBERG_URL=http://127.0.0.1:0`

## Debugging Tips

Ensure your backend worker and services in docker-compose are running correctly. Use logs for Postgres and Valkey to inspect persistence and queue issues.

## Deployment Guide

- Docker Compose is intended for production.
- Use the Multi-stage Dockerfile provided.
- Two binaries are required to run: `odyssey` (web app) + `worker` (background jobs).
- Set Environment variables for configuration correctly.
- For v0.11 finance certification, use the isolated [finance sandbox deployment guide](FINANCE_SANDBOX_DEPLOYMENT.md).

## CI/CD Pipeline

- GitHub Actions run on push and PR.
- The pipeline executes: Lint → Test → Build.

## Contributing Guidelines

Follow conventional commits, standard Go formatting, and ensure the CI passes for all PRs.
