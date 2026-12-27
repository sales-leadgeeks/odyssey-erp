#!/usr/bin/env bash
# Idempotent environment bring-up for the autonomous completion run.
# Usage: bash .autopilot/setup.sh && source "${ODYSSEY_AUTO_ENV:-$HOME/.odyssey-auto/env.sh}"
#
# Everything binds to 127.0.0.1. Secrets are random, generated per machine and
# written outside the repository. Nothing here talks to a remote environment.
set -euo pipefail

STATE_DIR="${ODYSSEY_AUTO_HOME:-$HOME/.odyssey-auto}"
ENV_FILE="${ODYSSEY_AUTO_ENV:-$STATE_DIR/env.sh}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SQLC_VERSION=v1.31.1
MIGRATE_VERSION=v4.18.3
GOLANGCI_VERSION=v2.14.0
# The worker reads scans with these. A star stands for the updates of the distribution.
RECOGNITION=('tesseract-ocr=5.3.4-*' 'tesseract-ocr-ind=1:4.1.0-*' 'poppler-utils=24.02.0-*')
PG_PORT=56432 REDIS_PORT=56379 GOTENBERG_PORT=59000 SMTP_PORT=51025 MAILPIT_PORT=58025

# Runs a command with its output in a log file, shown only when it fails.
quiet() { local name=$1; shift; "$@" >"$STATE_DIR/$name.log" 2>&1 || { cat "$STATE_DIR/$name.log" >&2; return 1; }; }
log() { printf '[setup] %s\n' "$*"; }
mkdir -p "$STATE_DIR" "$STATE_DIR/storage" "$STATE_DIR/boardpacks"
chmod 700 "$STATE_DIR"
GOBIN_DIR="$(go env GOPATH)/bin"
mkdir -p "$GOBIN_DIR"

# --- Docker -----------------------------------------------------------------
if ! docker info >/dev/null 2>&1; then
  log "starting dockerd"
  nohup dockerd >"$STATE_DIR/dockerd.log" 2>&1 &
  for _ in $(seq 1 30); do docker info >/dev/null 2>&1 && break; sleep 1; done
fi
docker info >/dev/null 2>&1 || { log "Docker is unavailable; install PostgreSQL 15 and Redis 7 natively"; exit 1; }

ensure_container() { # name image port-mapping... -- env/args
  local name=$1 image=$2; shift 2
  if [ "$(docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)" = true ]; then return; fi
  if docker inspect "$name" >/dev/null 2>&1; then docker start "$name" >/dev/null; return; fi
  docker run -d --name "$name" "$@" "$image" >/dev/null
}

start_services() {
  ensure_container odyssey-auto-pg postgres:15-alpine -p "127.0.0.1:$PG_PORT:5432" \
    -e POSTGRES_USER=odyssey -e POSTGRES_PASSWORD=odyssey -e POSTGRES_DB=odyssey --shm-size=256m &
  ensure_container odyssey-auto-redis redis:7-alpine -p "127.0.0.1:$REDIS_PORT:6379" &
  ensure_container odyssey-auto-gotenberg gotenberg/gotenberg:8 -p "127.0.0.1:$GOTENBERG_PORT:3000" &
  ensure_container odyssey-auto-mailpit axllent/mailpit -p "127.0.0.1:$SMTP_PORT:1025" -p "127.0.0.1:$MAILPIT_PORT:8025" &
  wait
}

# --- Pinned tools -----------------------------------------------------------
install_tools() {
  export GOFLAGS=
  if ! "$GOBIN_DIR/sqlc" version 2>/dev/null | grep -qx "$SQLC_VERSION"; then
    log "installing sqlc $SQLC_VERSION"
    quiet install-sqlc go install "github.com/sqlc-dev/sqlc/cmd/sqlc@$SQLC_VERSION" &
  fi
  # A migrate binary built from source reports "dev", so its version is stamped.
  if [ "$(cat "$STATE_DIR/migrate.version" 2>/dev/null)" != "$MIGRATE_VERSION" ] || [ ! -x "$GOBIN_DIR/migrate" ]; then
    log "installing migrate $MIGRATE_VERSION"
    quiet install-migrate go install -tags postgres "github.com/golang-migrate/migrate/v4/cmd/migrate@$MIGRATE_VERSION" \
      && echo "$MIGRATE_VERSION" >"$STATE_DIR/migrate.version" &
  fi
  if [ "$(cat "$STATE_DIR/golangci.version" 2>/dev/null)" != "$GOLANGCI_VERSION" ] || [ ! -x "$GOBIN_DIR/golangci-lint" ]; then
    log "installing golangci-lint $GOLANGCI_VERSION"
    quiet install-golangci go install "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$GOLANGCI_VERSION" \
      && echo "$GOLANGCI_VERSION" >"$STATE_DIR/golangci.version" &
  fi
  if ! dpkg -s "${RECOGNITION[@]%%=*}" >/dev/null 2>&1; then
    log "installing ${RECOGNITION[*]%%=*}"
    quiet install-recognition install_recognition &
  fi
  wait
}

install_recognition() {
  local root=()
  [ "$(id -u)" = 0 ] || root=(sudo)
  "${root[@]}" apt-get update && "${root[@]}" env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${RECOGNITION[@]}"
}

start_services & services_pid=$!
install_tools & tools_pid=$!
(cd "$REPO" && quiet mod-download go mod download) & modules_pid=$!
for pid in "$services_pid" "$tools_pid" "$modules_pid"; do wait "$pid"; done

for tool in sqlc migrate golangci-lint; do
  [ -x "$GOBIN_DIR/$tool" ] || { log "$tool was not installed"; exit 1; }
done
for tool in tesseract pdftotext; do
  command -v "$tool" >/dev/null || log "WARNING: $tool was not installed; the tests that read scans are skipped, which counts as failed"
done

# --- Environment file -------------------------------------------------------
if [ ! -f "$ENV_FILE" ]; then
  rand() { head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'; }
  umask 077
  cat >"$ENV_FILE" <<ENV
# Never inherit cloud credentials or CA overrides from the host machine.
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_PROFILE AWS_CA_BUNDLE AWS_REGION AWS_DEFAULT_REGION
export PATH="$GOBIN_DIR:\$PATH"
export MIGRATE_BIN="$GOBIN_DIR/migrate" SQLC_BIN="$GOBIN_DIR/sqlc"
export APP_ENV=development RELEASE_PROFILE=full LOG_FORMAT=json
export APP_ADDR=127.0.0.1:58080 WORKER_METRICS_ADDR=127.0.0.1:59091
export PG_DSN='postgres://odyssey:odyssey@127.0.0.1:$PG_PORT/odyssey?sslmode=disable'
export REDIS_ADDR=127.0.0.1:$REDIS_PORT
export GOTENBERG_URL=http://127.0.0.1:$GOTENBERG_PORT
export SMTP_HOST=127.0.0.1 SMTP_PORT=$SMTP_PORT SMTP_FROM=no-reply@odyssey.local
export MAILPIT_URL=http://127.0.0.1:$MAILPIT_PORT
export SESSION_SECRET=$(rand) CSRF_SECRET=$(rand) APP_MASTER_KEY=$(rand)
export DOCUMENT_STORAGE_DRIVER=local DOCUMENT_STORAGE_DIR="$STATE_DIR/storage"
export BOARD_PACK_STORAGE="$STATE_DIR/boardpacks"
# The seeded administrator. The worker refuses to start without a valid actor.
export WORKER_SYSTEM_USER_ID=1 CMMS_SYSTEM_USER_ID=1
ENV
fi

# --- Readiness --------------------------------------------------------------
for _ in $(seq 1 60); do
  docker exec odyssey-auto-pg pg_isready -h 127.0.0.1 -U odyssey -d odyssey >/dev/null 2>&1 \
    && docker exec odyssey-auto-redis redis-cli ping >/dev/null 2>&1 && ready=1 && break
  sleep 1
done
[ "${ready:-0}" = 1 ] || { log "PostgreSQL or Redis did not become ready"; exit 1; }
curl -fsS --noproxy '*' --retry 20 --retry-connrefused --retry-delay 1 --retry-all-errors \
  "http://127.0.0.1:$GOTENBERG_PORT/health" >/dev/null || log "WARNING: Gotenberg is not healthy; PDF render checks are outstanding"
curl -fsS --noproxy '*' --retry 10 --retry-connrefused --retry-delay 1 --retry-all-errors \
  "http://127.0.0.1:$MAILPIT_PORT/readyz" >/dev/null || log "WARNING: Mailpit is not ready"

log "ready; source $ENV_FILE"
