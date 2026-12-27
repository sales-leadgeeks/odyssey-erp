#!/usr/bin/env bash
# Upgrades a database that has data: seeds one with the code and the migrations of an earlier revision (default: main), brings it
# to the migrations of this checkout, and compares what must not change: the balance of every account per company, the stock,
# and that no table that is still there has lost rows, except those named below. Then the programs of this checkout start on it.
# upgrade.sh [revision]; logs go to $LIVE_LOGS (default: a new temporary directory).
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck disable=SC1090
source "$HOME/.odyssey-auto/env.sh"
from=${1:-origin/main} logs=${LIVE_LOGS:-$(mktemp -d)}; mkdir -p "$logs"
db=odyssey_upgrade_$$ old=$logs/old-$$
sql() { docker exec -i odyssey-auto-pg psql -v ON_ERROR_STOP=1 -U odyssey -d "${2:-postgres}" -qAt -F ' ' -c "$1"; }
cleanup() {
  [ -z "${server:-}" ] || kill "$server" 2>/dev/null || true
  git worktree remove --force "$old" 2>/dev/null || true
  sql "DROP DATABASE IF EXISTS $db WITH (FORCE)" >/dev/null || true
}
trap cleanup EXIT
git worktree add -q --detach "$old" "$from"
sql "CREATE DATABASE $db"
export PG_DSN=${PG_DSN%/*}/$db?sslmode=disable DOCUMENT_STORAGE_DIR=$logs/storage BOARD_PACK_STORAGE=$logs/boardpacks
(cd "$old" && make migrate-up && make seed && make seed-realistic) >"$logs/before.log" 2>&1 || { tail -5 "$logs/before.log"; exit 1; }
version=$(sql "SELECT version FROM schema_migrations" "$db")
ledger="SELECT COALESCE(l.dim_company_id,0),a.code,SUM(l.debit-l.credit) FROM journal_lines l JOIN accounts a ON a.id=l.account_id GROUP BY 1,2 HAVING SUM(l.debit-l.credit)<>0 ORDER BY 1,2"
stock="SELECT warehouse_id,product_id,qty,avg_cost FROM inventory_balances WHERE qty<>0 ORDER BY 1,2"
rows() { sql "SELECT FORMAT('SELECT %L,COUNT(*) FROM %I;',tablename,tablename) FROM pg_tables WHERE schemaname='public' ORDER BY 1" "$db" | docker exec -i odyssey-auto-pg psql -U odyssey -d "$db" -qAt -F ' ' | sort; }
sql "$ledger" "$db" >"$logs/ledger.before"; sql "$stock" "$db" >"$logs/stock.before"; rows >"$logs/rows.before"
make migrate-up >"$logs/upgrade.log" 2>&1 || { tail -5 "$logs/upgrade.log"; exit 1; }
sql "$ledger" "$db" >"$logs/ledger.after"; sql "$stock" "$db" >"$logs/stock.after"; rows >"$logs/rows.after"
echo "from $version to $(sql "SELECT version FROM schema_migrations" "$db"), $(wc -l <"$logs/ledger.before") balances, $(wc -l <"$logs/stock.before") stocks"
failed=0
diff "$logs/ledger.before" "$logs/ledger.after" >"$logs/ledger.diff" && echo "ledger: the same" || { echo "ledger: DIFFERS"; head -10 "$logs/ledger.diff"; failed=1; }
diff "$logs/stock.before" "$logs/stock.after" >"$logs/stock.diff" && echo "stock: the same" || { echo "stock: DIFFERS"; head -10 "$logs/stock.diff"; failed=1; }
echo "tables with fewer rows, or gone (each needs a reason in its migration):"
join -a1 -e - -o 0,1.2,2.2 "$logs/rows.before" "$logs/rows.after" | awk '$2>0 && ($3=="-" || $3<$2) {print "  "$1": "$2" -> "$3}'
sql "SELECT 'entries that do not balance: '||COUNT(*) FROM (SELECT je_id FROM journal_lines GROUP BY je_id HAVING SUM(debit)<>SUM(credit)) x" "$db"
go build -o "$logs/odyssey" ./cmd/odyssey
RELEASE_PROFILE=full ODYSSEY_TEST_MODE=0 APP_ADDR=127.0.0.1:57801 "$logs/odyssey" >"$logs/server.log" 2>&1 & server=$!
for _ in $(seq 1 60); do curl -fsS --noproxy '*' http://127.0.0.1:57801/healthz >/dev/null 2>&1 && { echo "server: up"; exit $failed; }; sleep 0.5; done
echo "server: NOT READY"; tail -3 "$logs/server.log"; exit 1
