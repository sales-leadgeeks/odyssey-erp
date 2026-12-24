#!/usr/bin/env bash
# Runs every integration-tagged suite, sharded over private database clones.
# Within one database the suites stay serial (-p 1); shards share nothing.
# Usage: integration.sh [-s shards] [-r go-test-regex] [log-dir]
set -uo pipefail
shards=6 regex='.*'
while getopts s:r: o; do case $o in s) shards=$OPTARG;; r) regex=$OPTARG;; *) exit 2;; esac; done; shift $((OPTIND-1))
out="${1:-${TMPDIR:-/tmp}/odyssey-integration}"
cd "$(cd "$(dirname "$0")/.." && pwd)"; mkdir -p "$out"; rm -f "$out"/*.log "$out"/list.*
pg() { docker exec odyssey-auto-pg "$@"; }
base="${PG_DSN%/*}"; tmpl=ody_tmpl
mig="$(ls migrations/*.sql scripts/seed/*.go scripts/seed/phase4/*.go | xargs cat | sha256sum | cut -c1-16)"
if [ "$(cat "$HOME/.odyssey-auto/tmpl" 2>/dev/null)" != "$mig" ] || ! pg psql -U odyssey -lqt | grep -qw "$tmpl"; then
  pg dropdb -U odyssey --if-exists --force "$tmpl"; pg createdb -U odyssey "$tmpl"
  PG_DSN="$base/$tmpl?sslmode=disable" make migrate-up seed seed-phase4 >"$out/template.log" 2>&1 || { tail -20 "$out/template.log"; exit 1; }
  echo "$mig" >"$HOME/.odyssey-auto/tmpl"
fi
clone() { pg dropdb -U odyssey --if-exists --force "$1"; pg createdb -U odyssey -T "$tmpl" "$1"; }
bin="$out/bin"; rm -rf "$bin"; mkdir -p "$bin"
pkgs=$(grep -rl --include=*_test.go '^//go:build integration' . | xargs -n1 dirname | sort -u | grep -v '^./tests/e2e$')
( go test -c -tags integration -o "$bin/e2e.test" ./tests/e2e ) &
for p in $pkgs; do ( go test -c -tags integration -o "$bin/$(echo "$p" | tr / _ | tr -d .).test" "$p" ) & done
wait
export ODYSSEY_TEST_MODE=1 GOTENBERG_URL=http://127.0.0.1:0
i=0; for n in $(seq 0 $((shards-1))); do : >"$out/list.$n"; done
# TestRegressionFlow and TestVisual* need a live server; gates run them apart.
for t in $("$bin/e2e.test" -test.list "$regex" | grep '^Test' | grep -v 'TestRegressionFlow\|^TestVisual'); do echo "$t" >>"$out/list.$((i%shards))"; i=$((i+1)); done
for n in $(seq 0 $((shards-1))); do
  [ -s "$out/list.$n" ] || continue
  clone "ody_s$n"
  ( cd tests/e2e; PG_DSN="$base/ody_s$n?sslmode=disable" "$bin/e2e.test" -test.v -test.count=1 -test.timeout 9m -test.run "^($(paste -sd'|' "$out/list.$n"))\$" >"$out/e2e-$n.log" 2>&1; echo "exit $?" >>"$out/e2e-$n.log" ) &
done
for p in $pkgs; do
  name="$(echo "$p" | tr / _ | tr -d .)"; db="ody_p$(echo "$name" | tr '[:upper:]' '[:lower:]')"; clone "$db"
  ( cd "$p"; PG_DSN="$base/$db?sslmode=disable" "$bin/$name.test" -test.v -test.count=1 -test.timeout 9m -test.run "$regex" >"$out/pkg$name.log" 2>&1; echo "exit $?" >>"$out/pkg$name.log" ) &
done
wait
echo "pass=$(cat "$out"/{e2e,pkg}*.log | grep -c '^--- PASS') fail=$(cat "$out"/{e2e,pkg}*.log | grep -c '^--- FAIL') skip=$(cat "$out"/{e2e,pkg}*.log | grep -c -- '--- SKIP')"
grep -hE '^--- (FAIL|SKIP)|^panic:' "$out"/{e2e,pkg}*.log
! grep -qhE '^exit [1-9]|--- SKIP' "$out"/{e2e,pkg}*.log
