# Native Development Setup

Use this path when running the Go application on the host while Docker provides
local infrastructure.

## Prerequisites

- Go 1.27.5 or newer (`go.mod` names the version that production is built with)
- Docker with the Compose plugin
- `migrate`, `sqlc`, and optionally Air (`make migrate-up`, `make sqlc-gen`, and
  `make air` use binaries from `~/go/bin` by default)

## Start infrastructure

```bash
docker compose up -d postgres redis mailpit gotenberg
export PG_DSN='postgres://odyssey:odyssey@localhost:5434/odyssey?sslmode=disable'
export REDIS_ADDR='localhost:6382'
export GOTENBERG_URL='http://localhost:3001'
export SESSION_SECRET='local-development-session-secret'
export CSRF_SECRET='local-development-csrf-secret'
export APP_MASTER_KEY='local-development-master-key'
make migrate-up
make seed
```

## Run the application

```bash
make air
```

Alternatively, run `go run ./cmd/odyssey`. The application is available at
<http://localhost:8080>; Mailpit is at <http://localhost:8025>.

Start `go run ./cmd/worker` in another terminal when exercising background-job
behavior. The worker exits at start unless `WORKER_SYSTEM_USER_ID` is the
`users.id` of an active user. On a new development database the seeded
administrator will do: `export WORKER_SYSTEM_USER_ID=1`, which is also what
Docker Compose uses. Elsewhere create a user for it as described in
[Worker System User](../DEPLOYMENT.md#worker-system-user). Stop the infrastructure with `docker compose down` when finished.

For common failures, see [troubleshooting](troubleshooting.md).
