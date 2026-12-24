# Odyssey ERP - Quick Reference

Command cheatsheet untuk development dan operations.

## 🐳 Docker

```bash
docker compose --profile full up --build         # Start app, dependencies, migrations, and seed data
docker compose up -d postgres redis mailpit gotenberg  # Start infra only (run app separately)
docker compose up -d --build app                # Rebuild/start app after setup has completed
docker compose down                             # Stop all services
docker compose logs -f app                      # View app logs
docker compose ps                               # Check status
docker compose restart app                      # Restart app only
```

## 🗄️ Database

```bash
make migrate-up                   # Run migrations
make migrate-down                 # Rollback migration
make seed                         # Create test account
make seed-phase4                  # Seed finance data
make seed-realistic               # Realistic demo data; HR phase also writes one hr_employee_job_history row per employee (idempotent)
make refresh-mv                   # Refresh materialized views
```

## 🔥 Hot Reload

```bash
# Install Air
go install github.com/air-verse/air@latest

# Start hot reload
make air
```

The `air` target loads `.env` automatically when it exists and uses
`~/go/bin/air` by default. Override the binary path when needed, for example:
`make air AIR_BIN=/usr/local/bin/air`.

## 🧪 Testing

```bash
make test                         # Run all tests
make lint                         # Run linter
make build                        # Build binaries
make docs-check                   # Validate current docs links and Make targets
make production-build-check       # Run production-tagged builds plus tests and vet
make production-release-check     # Final tagged/certified release gate
go test -v ./internal/auth/...    # Test specific package
go test -cover ./...              # With coverage
```

## 📊 Environment

```bash
export PG_DSN='postgres://odyssey:odyssey@localhost:5434/odyssey?sslmode=disable'
export REDIS_ADDR=localhost:6382
export GOTENBERG_URL=http://localhost:3001
export SESSION_SECRET='local-development-session-secret'
export CSRF_SECRET='local-development-csrf-secret'
export APP_MASTER_KEY='local-development-master-key'
```

## 🔐 Default Credentials

| Type | Email | Password |
|------|-------|----------|
| Admin | admin@odyssey.local | admin123 |

## 🌐 Endpoints

| Endpoint | Description |
|----------|-------------|
| http://localhost:8080 | Main application |
| http://localhost:8080/healthz | Health check |
| http://localhost:8025 | Mailpit UI |

## 📚 Documentation

See [`docs/README.md`](docs/README.md) for full documentation.
