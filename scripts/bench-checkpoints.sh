#!/usr/bin/env bash
# Benchmark: how much checkpoint data the pulumi CLI uploads for a large stack, with stewrd's
# delta checkpoints and batch encryption offered versus not (TH-482).
#
#   N=2000 PORT=8080 scripts/bench-checkpoints.sh
#
# Creates a stack of N random resources (no cloud needed) with `pulumi up`, then changes every
# 10th resource and runs `pulumi up` again. Reports bytes uploaded (as sent, i.e. gzipped) to the
# checkpoint endpoints, the number of checkpoint requests, and wall-clock time. Needs the compose
# Postgres and GCS stand-in (make dev).
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
N=${N:-2000}
PORT=${PORT:-8080}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/stewrd-bench.XXXXXX")
URL=http://127.0.0.1:$PORT
cd "$ROOT"
go build -o "$WORK/stewrd" ./cmd/stewrd
export STORAGE_EMULATOR_HOST="http://127.0.0.1:${STEWRD_GCS_PORT:-54443}"
curl -sf -o /dev/null -X POST "$STORAGE_EMULATOR_HOST/storage/v1/b?project=dev" \
  -H 'Content-Type: application/json' -d '{"name":"stewrd-dev"}' || true
export PULUMI_HOME=${PULUMI_BENCH_HOME:-$WORK/pulumi-home} PULUMI_SKIP_UPDATE_CHECK=true PULUMI_ACCESS_TOKEN=bench
psql_admin() { docker compose exec -T postgres psql -q -U stewrd -d stewrd -c "$1" >/dev/null; }

program() { # $1 = suffix length for every 10th resource
  echo "name: bench"; echo "runtime: yaml"; echo "resources:"
  for i in $(seq 1 "$N"); do
    len=8; [ $((i % 10)) -eq 0 ] && len=$1
    printf '  r%d:\n    type: random:RandomString\n    properties:\n      length: %d\n      special: false\n' "$i" "$len"
  done
}

run() { # $1 = label, $2 = "true" to disable capabilities
  local db="stewrd_bench_$(date +%s)_$$"
  psql_admin "CREATE DATABASE $db"
  STEWRD_DATABASE_URL="postgres://stewrd:stewrd@127.0.0.1:${STEWRD_PG_PORT:-55432}/$db?sslmode=disable" \
  STEWRD_CHECKPOINT_STORE="gs://stewrd-dev/$db/" STEWRD_DATA_DIR="$WORK/data-$1" STEWRD_ORG=acme \
  STEWRD_BOOTSTRAP_TOKEN=bench STEWRD_USER=bench STEWRD_DISABLE_CAPABILITIES=$2 STEWRD_LOG_FORMAT=text \
    "$WORK/stewrd" serve -addr "127.0.0.1:$PORT" >"$WORK/$1.log" 2>&1 &
  local pid=$!
  for _ in $(seq 50); do curl -sf "$URL/healthz" >/dev/null && break; sleep 0.1; done
  pulumi login "$URL" >/dev/null
  mkdir -p "$WORK/$1" && cd "$WORK/$1"
  program 8 >Pulumi.yaml
  pulumi stack init acme/bench/dev >/dev/null
  local t0=$SECONDS
  pulumi up --yes --skip-preview >/dev/null
  local t1=$SECONDS
  program 12 >Pulumi.yaml # change every 10th resource
  pulumi up --yes --skip-preview >/dev/null
  local t2=$SECONDS
  cd "$ROOT"
  kill $pid; wait $pid 2>/dev/null || true
  psql_admin "DROP DATABASE IF EXISTS $db WITH (FORCE)"
  awk -v label="$1" -v c="$((t1-t0))" -v u="$((t2-t1))" '
    /path=[^ ]*\/checkpoint(verbatim|delta)? / { n++; for (i=1;i<=NF;i++) if ($i ~ /^bytes=/) { split($i,a,"="); b+=a[2] } }
    END { printf "%-14s %6d checkpoint requests  %10.1f MiB uploaded  create %4ds  update %4ds\n", label, n, b/1048576, c, u }' \
    "$WORK/$1.log"
}

echo "stack of $N resources; update changes every 10th"
run full-only true
run with-deltas false
echo "logs: $WORK"
