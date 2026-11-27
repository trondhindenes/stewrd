#!/usr/bin/env bash
# End-to-end test: starts a fresh server and drives it with the real pulumi CLI.
# Uses an isolated PULUMI_HOME, so your normal `pulumi login` is untouched, and a throwaway
# database in the Docker Compose Postgres (start it with `make dev`).
#
#   PORT=8080 scripts/e2e.sh
#
# Needs: go, pulumi, docker (YAML runtime is built in; the random provider is downloaded on first run).
set -euo pipefail

ROOT=$(cd "$(dirname "$0")/.." && pwd)
PORT=${PORT:-8080}
WORK=$(mktemp -d "${TMPDIR:-/tmp}/stewrd-e2e.XXXXXX")
TOKEN=e2e-token
URL=http://127.0.0.1:$PORT
STACK=acme/demo/dev

pass() { printf '  \033[32mok\033[0m  %s\n' "$*"; }
fail() { printf '  \033[31mFAIL\033[0m %s\n' "$*"; echo "server log: $WORK/server.log"; exit 1; }
step() { printf '\n== %s\n' "$*"; }

cd "$ROOT"
echo "pulumi CLI: $(command -v pulumi) $(pulumi version)"
go build -o "$WORK/stewrd" ./cmd/stewrd

# A throwaway database in the compose Postgres, removed again on exit.
PG_PORT=${STEWRD_PG_PORT:-55432}
DB="stewrd_e2e_$(date +%s)_$$"
psql_admin() { docker compose exec -T postgres psql -q -U stewrd -d stewrd -c "$1" >/dev/null; }
psql_admin "CREATE DATABASE $DB" || fail "could not create a database; is the compose Postgres running? (make dev)"
cleanup() {
  kill "${SERVER_PID:-}" 2>/dev/null || true
  wait "${SERVER_PID:-}" 2>/dev/null || true
  (cd "$ROOT" && psql_admin "DROP DATABASE IF EXISTS $DB WITH (FORCE)") || true
}
trap cleanup EXIT

# Checkpoints go to the compose GCS stand-in, under a prefix of their own.
export STORAGE_EMULATOR_HOST="http://127.0.0.1:${STEWRD_GCS_PORT:-54443}"
curl -sf -o /dev/null -X POST "$STORAGE_EMULATOR_HOST/storage/v1/b?project=dev" \
  -H 'Content-Type: application/json' -d '{"name":"stewrd-dev"}' || true

# The server's (and the CLI tools') environment.
export STEWRD_DATABASE_URL="postgres://stewrd:stewrd@127.0.0.1:$PG_PORT/$DB?sslmode=disable"
export STEWRD_CHECKPOINT_STORE="gs://stewrd-dev/$DB/" STEWRD_DATA_DIR=$WORK/data

start_server() {
  # A tiny delta cutoff so even these small stacks exercise delta checkpoints.
  STEWRD_BOOTSTRAP_TOKEN=$TOKEN STEWRD_USER=tester STEWRD_ORG=acme STEWRD_DRAIN_DELAY=0s STEWRD_DELTA_CUTOFF_BYTES=1 STEWRD_LOG_FORMAT=text \
    "$WORK/stewrd" serve -addr "127.0.0.1:$PORT" >>"$WORK/server.log" 2>&1 &
  SERVER_PID=$!
  for _ in $(seq 50); do curl -sf "$URL/api/capabilities" >/dev/null && break; sleep 0.1; done
}
stop_server() { kill "$SERVER_PID" 2>/dev/null; wait "$SERVER_PID" 2>/dev/null || true; }
start_server

export PULUMI_HOME=${PULUMI_E2E_HOME:-$WORK/pulumi-home}
export PULUMI_ACCESS_TOKEN=$TOKEN PULUMI_SKIP_UPDATE_CHECK=true
mkdir -p "$PULUMI_HOME"

step login
pulumi login "$URL" >/dev/null
pulumi whoami | grep -qx tester && pass "whoami = tester" || fail whoami

mkdir -p "$WORK/proj" && cd "$WORK/proj"
cat >Pulumi.yaml <<'EOF'
name: demo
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

step "stack init + secret config"
pulumi stack init "$STACK" >/dev/null
pulumi config set --secret mySecret hunter2
grep -q 'secure:' Pulumi.dev.yaml && pass "config stored as ciphertext" || fail "no secure: in Pulumi.dev.yaml"
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "config decrypts" || fail "config get"

step "up"
pulumi up --yes >/dev/null
[ "$(pulumi stack output mySecret --show-secrets)" = hunter2 ] && pass "secret output round-trips" || fail "secret output"
PET=$(pulumi stack output petName)
[ -n "$PET" ] && pass "petName = $PET" || fail petName

step "lock: concurrent update is rejected"
# Hold the lock with a raw API call, then check that the CLI is refused.
UID_=$(curl -sf -H "Authorization: token $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"demo","runtime":"yaml"}' "$URL/api/stacks/$STACK/update" | sed -E 's/.*"updateID":"([^"]+)".*/\1/')
LEASE=$(curl -sf -H "Authorization: token $TOKEN" -d '{}' "$URL/api/stacks/$STACK/update/$UID_" |
  sed -E 's/.*"token":"([^"]+)".*/\1/')
if pulumi up --yes >"$WORK/locked.out" 2>&1; then fail "update ran while locked"; fi
grep -q 'Another update is currently in progress' "$WORK/locked.out" && pass "409 while locked" || fail "unexpected: $(cat "$WORK/locked.out")"
pulumi cancel --yes >/dev/null && pass "pulumi cancel released the lock" || fail cancel
# The cancelled update's lease is now dead.
code=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: update-token $LEASE" -d '{"status":"succeeded"}' \
  "$URL/api/stacks/$STACK/update/$UID_/complete")
[[ "$code" = 401 || "$code" = 409 ]] && pass "cancelled lease cannot complete ($code)" || fail "complete after cancel returned $code"

step "export / import"
pulumi stack export --file s.json
grep -q '"type": "service"' s.json && pass "state uses service secrets provider" || fail "secrets provider"
pulumi stack import --file s.json >/dev/null && pass import || fail import

step "refresh / preview"
pulumi refresh --yes >/dev/null && pass refresh || fail refresh
pulumi preview --expect-no-changes >/dev/null && pass "preview: no changes" || fail preview

step "tags / ls / history"
pulumi stack tag set owner tester
pulumi stack tag get owner | grep -qx tester && pass "tag set/get" || fail tags
pulumi stack ls | grep -qE '^(acme\/)?dev' && pass "stack ls" || fail "stack ls"
pulumi stack ls --tag owner=tester | grep -qE '^(acme\/)?dev' && pass "stack ls --tag" || fail "stack ls --tag"
HIST=$(pulumi stack history --json)
n=$(echo "$HIST" | grep -c '"kind"' || true)
[ "$n" = 4 ] && pass "history has 4 entries (update, cancelled, import, refresh)" || fail "history entries: $n"
pulumi stack export --version 1 | grep -q "$PET" && pass "export --version 1" || fail "export by version"

step "rename (secrets survive)"
pulumi stack rename acme/demo/prod >/dev/null
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "secret readable after rename" || fail "rename secret"

step "web console"
JAR=$WORK/cookies.txt
code=$(curl -s -o /dev/null -w '%{http_code}' "$URL/acme/demo/prod")
[ "$code" = 303 ] && pass "console requires sign-in" || fail "console unauthenticated got $code"
curl -s -c "$JAR" -o /dev/null --data-urlencode "token=$TOKEN" "$URL/login"
for p in / /acme/demo/prod /acme/demo/prod/resources /acme/demo/prod/updates /acme/demo/prod/updates/1; do
  code=$(curl -s -b "$JAR" -o "$WORK/page.html" -w '%{http_code}' "$URL$p")
  [ "$code" = 200 ] || fail "console $p -> $code"
done
pass "console pages render"
curl -s -b "$JAR" "$URL/acme/demo/prod/resources" | grep -q "$PET" && pass "console lists resources" || fail "console resources"
if curl -s -b "$JAR" "$URL/acme/demo/prod" | grep -q hunter2; then fail "console leaked a secret"; else pass "console masks secrets"; fi

step "access levels"
VIEWER_TOKEN=$("$WORK/stewrd" token create -user viewer 2>/dev/null)
[ -n "$VIEWER_TOKEN" ] || fail "token create for viewer"
PULUMI_ACCESS_TOKEN=$VIEWER_TOKEN pulumi stack output petName >/dev/null 2>&1 && pass "a reader can read outputs" || fail "reader stack output"
if PULUMI_ACCESS_TOKEN=$VIEWER_TOKEN pulumi up --yes >"$WORK/viewer-up.out" 2>&1; then fail "a reader ran pulumi up"; fi
grep -q 'need write access' "$WORK/viewer-up.out" && pass "a reader can't run pulumi up (403)" || fail "unexpected: $(tail -3 "$WORK/viewer-up.out")"

step "keys rewrap"
out=$("$WORK/stewrd" keys rewrap 2>/dev/null)
echo "$out" | grep -q '^moved 0 data keys to local:' && pass "keys rewrap: nothing to move" || fail "keys rewrap: $out"
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "secrets still readable after rewrap" || fail "secret after rewrap"

# first byte and key version of a base64 ciphertext: "1 0" (v1 format) or "2 <version>"
ct_version() { echo "$1" | base64 -d 2>/dev/null | head -c 5 | od -An -tu1 | awk 'NR == 1 { if ($1 == 2) print 2, $2*16777216+$3*65536+$4*256+$5; else print $1, 0 }'; }

step "rotate the stack's data key, then re-encrypt"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: token $TOKEN" "$URL/api/stacks/acme/demo/prod/keys/rotate")
[ "$code" = 200 ] && pass "stack key rotated" || fail "rotate: $code"
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "old secrets readable after rotation" || fail "secret after rotation"
pulumi stack change-secrets-provider default >/dev/null 2>&1 || fail "pulumi stack change-secrets-provider default"
SECURE=$(sed -n 's/.*secure: *//p' Pulumi.prod.yaml | head -1)
[ "$(ct_version "$SECURE")" = "2 1" ] && pass "config re-encrypted with key version 1" || fail "config secret version: $(ct_version "$SECURE")"
pulumi stack export --file rotated.json
STATE_CTS=$(grep -o '"ciphertext": *"[^"]*"' rotated.json | sed 's/.*: *"//; s/"$//')
OLD=0; for c in $STATE_CTS; do [ "$(ct_version "$c")" = "2 1" ] || OLD=$((OLD+1)); done
[ -n "$STATE_CTS" ] && [ "$OLD" = 0 ] && pass "state secrets re-encrypted with key version 1" || fail "$OLD state secrets still on an old key"
[ "$(pulumi stack output mySecret --show-secrets)" = hunter2 ] && pass "outputs readable after re-encryption" || fail "outputs after re-encryption"

step "rotate the local master key"
"$WORK/stewrd" keys new-local-key >/dev/null || fail "keys new-local-key"
stop_server; start_server
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "secrets readable with the new master key active" || fail "secret after new master key"
"$WORK/stewrd" keys rewrap 2>/dev/null | grep -q '^moved 2 data keys' && pass "rewrap moved both key versions" || fail "rewrap after new master key"
status=$("$WORK/stewrd" keys status 2>/dev/null)
[ "$(echo "$status" | grep -c 'data key versions')" = 1 ] && pass "keys status: everything on the new key" || fail "keys status: $status"
stop_server; rm "$WORK"/data/master.key.retired-*; start_server
[ "$(pulumi config get mySecret)" = hunter2 ] && pass "secrets readable after deleting the old master key" || fail "secret without old key"

step "destroy / rm"
if pulumi stack rm --yes >/dev/null 2>&1; then fail "rm with resources succeeded"; else pass "rm refused while resources exist"; fi
pulumi destroy --yes >/dev/null && pass destroy || fail destroy
pulumi stack rm --yes >/dev/null && pass "stack rm" || fail "stack rm"

step "auth"
code=$(curl -s -o /dev/null -w '%{http_code}' -H 'Authorization: token wrong' "$URL/api/user")
[ "$code" = 401 ] && pass "bad token -> 401" || fail "bad token got $code"

step "checkpoint protocol"
grep -q 'path=/api/stacks/acme/demo/[a-z]*/update/[^ ]*/checkpointdelta .*status=204' "$WORK/server.log" \
  && pass "the CLI sent delta checkpoints" || fail "no delta checkpoints were used"
if grep -q 'checkpointdelta.*status=4' "$WORK/server.log"; then fail "deltas were rejected"; else pass "no delta was rejected"; fi
grep -q 'path=/api/stacks/acme/demo/[a-z]*/batch-encrypt' "$WORK/server.log" \
  && pass "the CLI used batch encryption" || pass "batch encryption not needed by this run"

step "unhandled routes the CLI called"
UNHANDLED=$(grep 'unhandled route' "$WORK/server.log" | sed -E 's/.*method=([A-Z]+) path=([^ ]+).*/  \1 \2/' | sort -u || true)
[ -z "$UNHANDLED" ] && pass "none" || fail "the CLI called routes stewrd doesn't handle:
$UNHANDLED"

printf '\nall checks passed (work dir: %s)\n' "$WORK"
