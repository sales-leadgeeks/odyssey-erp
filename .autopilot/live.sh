#!/usr/bin/env bash
# Runs the live gates of section 7 on databases of its own:
#   - migrations up on an empty database, down to 000146, up again
#   - make seed twice, then seed-phase4
#   - server and worker for each release profile (or those given as arguments),
#     and TestRegressionFlow over HTTP against each server
# Logs go to $LIVE_LOGS (default: a new temporary directory). Everything this
# script starts or creates is stopped and dropped at the end.
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck disable=SC1090
source "$HOME/.odyssey-auto/env.sh"
profiles=("$@"); [ $# -gt 0 ] || profiles=(v0.10-core v0.11-finance full)
logs=${LIVE_LOGS:-$(mktemp -d)}; mkdir -p "$logs"
id=$$; base=${PG_DSN%/*}
pids=() dbs=()
sql() { docker exec odyssey-auto-pg psql -v ON_ERROR_STOP=1 -U odyssey -d postgres -qAtc "$1"; }
dsn() { echo "$base/$1?sslmode=disable"; }
cleanup() {
  for p in "${pids[@]}"; do kill "$p" 2>/dev/null || true; done
  for p in "${pids[@]}"; do wait "$p" 2>/dev/null || true; done
  for d in "${dbs[@]}"; do sql "DROP DATABASE IF EXISTS $d WITH (FORCE)" >/dev/null || true; done
}
trap cleanup EXIT
failed=0
say() { printf '%-14s %s\n' "$1" "$2"; }

seedbase=odyssey_live_${id}; dbs+=("$seedbase"); sql "CREATE DATABASE $seedbase"
latest=$(find migrations -name '*.up.sql' -printf '%f\n' | sort | tail -1 | cut -c1-6)
steps=$((10#$latest - 146))
(
  export PG_DSN; PG_DSN=$(dsn "$seedbase")
  make migrate-up
  if [ "$steps" -gt 0 ]; then make migrate-down MIGRATION_STEPS="$steps"; make migrate-status; make migrate-up; fi
  make seed; make seed; make seed-phase4
) >"$logs/database.log" 2>&1 && say database "up, down to 000146, up to $latest, seeded twice" || { say database "FAILED, see $logs/database.log"; exit 1; }

go build -o "$logs/odyssey" ./cmd/odyssey
go build -o "$logs/worker" ./cmd/worker
go test -c -o "$logs/e2e.test" ./tests/e2e

run() { # profile index
  local profile=$1 n=$2 db=odyssey_live_${id}_$2 dir=$logs/$1 ok=0
  mkdir -p "$dir"
  export RELEASE_PROFILE=$profile ODYSSEY_TEST_MODE=0 PG_DSN; PG_DSN=$(dsn "$db")
  export REDIS_ADDR=127.0.0.1:$((57400 + n)) APP_ADDR=127.0.0.1:$((57500 + n)) WORKER_METRICS_ADDR=127.0.0.1:$((57600 + n))
  export DOCUMENT_STORAGE_DIR=$dir/storage BOARD_PACK_STORAGE=$dir/boardpacks
  own=() # not local: the trap runs after this function has returned
  stop() { for p in "${own[@]}"; do kill "$p" 2>/dev/null || true; done; for p in "${own[@]}"; do wait "$p" 2>/dev/null || true; done; }
  trap stop EXIT
  for port in $((57400 + n)) $((57500 + n)) $((57600 + n)); do
    if (exec 3<>/dev/tcp/127.0.0.1/$port) 2>/dev/null; then say "$profile" "FAILED: port $port is in use"; return 1; fi
  done
  redis-server --port $((57400 + n)) --bind 127.0.0.1 --save '' --appendonly no >"$dir/redis.log" 2>&1 & own+=($!)
  ODYSSEY_DUMP_ROUTES=1 "$logs/odyssey" >"$dir/routes.json" 2>"$dir/routes.log"
  "$logs/odyssey" >"$dir/server.log" 2>&1 & own+=($!)
  "$logs/worker" >"$dir/worker.log" 2>&1 & local worker=$!; own+=("$worker")
  for _ in $(seq 1 60); do curl -fsS --noproxy '*' "http://$APP_ADDR/healthz" >/dev/null 2>&1 && ok=1 && break; sleep 0.5; done
  [ "$ok" = 1 ] || { say "$profile" "FAILED: server not ready, see $dir/server.log"; return 1; }
  (cd tests/e2e && ODYSSEY_E2E_RATE_PER_MIN=240 NO_PROXY='*' GOTENBERG_URL='' ODYSSEY_E2E_URL="http://$APP_ADDR" ODYSSEY_E2E_ROUTES="$dir/routes.json" \
    "$logs/e2e.test" -test.run TestRegressionFlow -test.v -test.timeout 20m) >"$dir/e2e.log" 2>&1 || { say "$profile" "FAILED: route sweep, see $dir/e2e.log"; return 1; }
  kill -0 "$worker" 2>/dev/null || { say "$profile" "FAILED: worker exited, see $dir/worker.log"; return 1; }
  # v0.10-core has no bank feeds, so their webhook check does not apply there.
  grep -- '--- SKIP' "$dir/e2e.log" | grep -v "$( [ "$profile" = v0.10-core ] && echo bank-feed_webhook || echo '^$' )" | grep -q . && { say "$profile" "FAILED: a check was skipped, see $dir/e2e.log"; return 1; }
  say "$profile" "server and worker up, $(grep -c -- '--- PASS' "$dir/e2e.log") route checks passed"
}
n=0
for profile in "${profiles[@]}"; do
  n=$((n + 1)); db=odyssey_live_${id}_$n; dbs+=("$db"); sql "CREATE DATABASE $db TEMPLATE $seedbase"
done
n=0
for profile in "${profiles[@]}"; do n=$((n + 1)); (run "$profile" "$n") & pids+=($!); done
for p in "${pids[@]}"; do wait "$p" || failed=1; done
pids=()
exit $failed
