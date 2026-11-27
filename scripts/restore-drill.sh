#!/usr/bin/env bash
# Restore drill: backs up a stewrd installation (Postgres, checkpoint objects, master key), restores
# the backup into a fresh environment, and proves it works: `stewrd check -verify`, `pulumi stack
# export`, a secret decrypted from config and from state, and a preview with no changes.
#
#   PORT=8080 scripts/restore-drill.sh
#
# Runs against the Docker Compose Postgres and GCS stand-in (make dev), with throwaway databases
# and bucket prefixes. The backup steps stand in for production's (CloudNativePG base backup + WAL,
# GCS object versions, a separately stored key); see docs/backup-restore.md. Needs go, pulumi,
# docker, curl and python3.
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PORT=${PORT:-8080}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/stewrd-drill.XXXXXX")
URL=http://127.0.0.1:$PORT
TOKEN=drill-token
STACK=acme/drill/dev
PG_PORT=${STEWRD_PG_PORT:-55432}
GCS="http://127.0.0.1:${STEWRD_GCS_PORT:-54443}"
BUCKET=stewrd-dev
ID="$(date +%s)_$$"
SRC=stewrd_drill_src_$ID
DST=stewrd_drill_dst_$ID

pass() { printf '  \033[32mok\033[0m  %s\n' "$*"; }
fail() { printf '  \033[31mFAIL\033[0m %s\n' "$*"; echo "logs: $WORK"; exit 1; }
step() { printf '\n== %s\n' "$*"; }

cd "$ROOT"
go build -o "$WORK/stewrd" ./cmd/stewrd
export STORAGE_EMULATOR_HOST=$GCS
curl -sf -o /dev/null -X POST "$GCS/storage/v1/b?project=dev" -H 'Content-Type: application/json' \
  -d "{\"name\":\"$BUCKET\"}" || true

psql_admin() { docker compose exec -T postgres psql -q -U stewrd -d stewrd -c "$1" >/dev/null; }
cleanup() {
  kill "${SERVER_PID:-}" 2>/dev/null || true
  wait "${SERVER_PID:-}" 2>/dev/null || true
  (cd "$ROOT" && psql_admin "DROP DATABASE IF EXISTS $SRC WITH (FORCE)" && psql_admin "DROP DATABASE IF EXISTS $DST WITH (FORCE)") || true
}
trap cleanup EXIT

# Runs stewrd against environment $1 (src or dst).
envof() { # db, prefix, data dir
  case $1 in
    src) echo "$SRC" "$SRC/" "$WORK/src-data" ;;
    dst) echo "$DST" "$DST/" "$WORK/dst-data" ;;
  esac
}
stewrd_in() {
  local which=$1; shift
  read -r db prefix data < <(envof "$which")
  STEWRD_DATABASE_URL="postgres://stewrd:stewrd@127.0.0.1:$PG_PORT/$db?sslmode=disable" \
  STEWRD_CHECKPOINT_STORE="gs://$BUCKET/$prefix" STEWRD_DATA_DIR="$data" "$WORK/stewrd" "$@"
}
start_server() {
  STEWRD_BOOTSTRAP_TOKEN=$TOKEN STEWRD_USER=drill STEWRD_ORG=acme STEWRD_LOG_FORMAT=text STEWRD_DRAIN_DELAY=0s \
    stewrd_in "$1" serve -addr "127.0.0.1:$PORT" >>"$WORK/server-$1.log" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 50); do curl -sf "$URL/readyz" >/dev/null && break; sleep 0.1; done
  curl -sf "$URL/readyz" >/dev/null || fail "server ($1) didn't become ready"
}
stop_server() { kill "$SERVER_PID" 2>/dev/null; wait "$SERVER_PID" 2>/dev/null || true; }

# copy_objects FROM_PREFIX TO_PREFIX: copies every object (the GCS JSON API, as the stand-in speaks it).
copy_objects() {
  curl -sf "$GCS/storage/v1/b/$BUCKET/o?prefix=$1" | python3 -I -c '
import json, sys, urllib.parse, urllib.request
gcs, bucket, src, dst = sys.argv[1:5]
n = 0
for o in json.load(sys.stdin).get("items", []):
    name = o["name"]
    q = lambda s: urllib.parse.quote(s, safe="")
    url = f"{gcs}/storage/v1/b/{bucket}/o/{q(name)}/copyTo/b/{bucket}/o/{q(dst + name[len(src):])}"
    urllib.request.urlopen(urllib.request.Request(url, method="POST", data=b""))
    n += 1
print(n)' "$GCS" "$BUCKET" "$1" "$2"
}

step "a stack with secrets in the source environment"
psql_admin "CREATE DATABASE $SRC" || fail "could not create a database; is the compose Postgres running? (make dev)"
mkdir -p "$WORK/src-data" "$WORK/dst-data" "$WORK/backup"
start_server src
export PULUMI_HOME=${PULUMI_DRILL_HOME:-$WORK/pulumi-home} PULUMI_SKIP_UPDATE_CHECK=true PULUMI_ACCESS_TOKEN=$TOKEN
pulumi login "$URL" >/dev/null
mkdir -p "$WORK/proj" && cd "$WORK/proj"
cat >Pulumi.yaml <<'EOF'
name: drill
runtime: yaml
config:
  mySecret:
    type: string
resources:
  pet:
    type: random:RandomPet
  pw:
    type: random:RandomPassword
    properties:
      length: 16
outputs:
  petName: ${pet.id}
  password: ${pw.result}
  mySecret: ${mySecret}
EOF
pulumi stack init "$STACK" >/dev/null
pulumi config set --secret mySecret hunter2
pulumi up --yes --skip-preview >/dev/null && pass "pulumi up" || fail "pulumi up"
pulumi up --yes --skip-preview >/dev/null && pass "a second version" || fail "second up"
PASSWORD=$(pulumi stack output password --show-secrets)
pulumi stack export --file "$WORK/before.json"

step "back up: database, checkpoint objects, master key"
cd "$ROOT"
docker compose exec -T postgres pg_dump -U stewrd -Fc -d "$SRC" >"$WORK/backup/db.dump" && pass "pg_dump" || fail "pg_dump"
n=$(copy_objects "$SRC/" "backup_$ID/") && [ "$n" -gt 0 ] && pass "copied $n checkpoint objects" || fail "object backup"
cp "$WORK/src-data/master.key" "$WORK/backup/master.key" && pass "master key stored separately" || fail "key backup"

step "disaster: the source environment is gone"
stop_server
# The source database and data directory stay untouched but unused: the restore must not need them.

step "restore into a fresh environment"
psql_admin "CREATE DATABASE $DST"
docker compose exec -T postgres pg_restore -U stewrd --no-owner -d "$DST" <"$WORK/backup/db.dump" && pass "pg_restore" || fail "pg_restore"
n=$(copy_objects "backup_$ID/" "$DST/") && [ "$n" -gt 0 ] && pass "restored $n checkpoint objects" || fail "object restore"
install -m 600 "$WORK/backup/master.key" "$WORK/dst-data/master.key" && pass "master key restored" || fail "key restore"

step "verify"
out=$(stewrd_in dst check -verify 2>/dev/null) && pass "stewrd check -verify: $(echo "$out" | head -1)" || fail "stewrd check: $out"
start_server dst
cd "$WORK/proj"
pulumi stack export --file "$WORK/after.json" && pass "pulumi stack export" || fail "export"
python3 -I -c 'import json,sys; a,b=(json.load(open(p))["deployment"]["resources"] for p in sys.argv[1:3]); sys.exit(a!=b)' \
  "$WORK/before.json" "$WORK/after.json" && pass "the restored state matches the backup" || fail "state differs after restore"
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "config secret decrypts" || fail "config secret"
[ "$(pulumi stack output password --show-secrets)" = "$PASSWORD" ] && pass "secret in state decrypts" || fail "state secret"
pulumi preview --expect-no-changes >/dev/null 2>&1 && pass "preview: no changes" || fail "preview shows changes"
[ "$(pulumi stack history --json | python3 -I -c 'import json,sys; print(len(json.load(sys.stdin)))')" = 2 ] \
  && pass "history intact" || fail "history"

step "a missing object is detected"
victim=$(curl -sf "$GCS/storage/v1/b/$BUCKET/o?prefix=$DST/" | python3 -I -c 'import json,sys; print(json.load(sys.stdin)["items"][0]["name"])')
curl -sf -o /dev/null -X DELETE "$GCS/storage/v1/b/$BUCKET/o/$(python3 -I -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1], safe=""))' "$victim")"
if out=$(stewrd_in dst check 2>/dev/null); then fail "check passed with an object missing"; else
  echo "$out" | grep -q '^MISSING' && pass "stewrd check reports the missing object" || fail "check output: $out"; fi

printf '\nrestore drill passed (work dir: %s)\n' "$WORK"
