#!/usr/bin/env bash
# CLI compatibility: runs scripts/e2e.sh against several pulumi CLI releases (ADR 0002: releases
# from the last three months are supported). By default: the latest release, plus the newest
# release published at or before 30, 60 and 89 days ago. Older releases are never tested.
#
#   scripts/cli-matrix.sh                  # the default selection
#   scripts/cli-matrix.sh v3.278.0 v3.270.0  # specific versions
#   LATEST_ONLY=1 scripts/cli-matrix.sh    # just the newest release (the weekly scheduled run)
#
# CLI tarballs come from get.pulumi.com and are cached in $PULUMI_CLI_CACHE
# (default ~/.cache/stewrd/pulumi-cli). Needs what e2e.sh needs (make dev), plus curl and python3.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
CACHE=${PULUMI_CLI_CACHE:-${XDG_CACHE_HOME:-$HOME/.cache}/stewrd/pulumi-cli}
WINDOW_DAYS=${WINDOW_DAYS:-90}
mkdir -p "$CACHE"

case "$(uname -s)" in Darwin) os=darwin ;; Linux) os=linux ;; *) echo "unsupported OS" >&2; exit 2 ;; esac
case "$(uname -m)" in arm64|aarch64) arch=arm64 ;; x86_64|amd64) arch=x64 ;; *) echo "unsupported arch" >&2; exit 2 ;; esac

select_versions() {
  local auth=()
  [ -n "${GITHUB_TOKEN:-}" ] && auth=(-H "Authorization: Bearer $GITHUB_TOKEN")
  curl -fsSL "${auth[@]}" "https://api.github.com/repos/pulumi/pulumi/releases?per_page=100" |
    python3 -I -c '
import json, sys, datetime as dt
window, latest_only = int(sys.argv[1]), sys.argv[2] == "1"
now = dt.datetime.now(dt.timezone.utc)
rels = sorted(((dt.datetime.fromisoformat(r["published_at"].replace("Z", "+00:00")), r["tag_name"])
               for r in json.load(sys.stdin) if not r["prerelease"] and not r["draft"]), reverse=True)
rels = [r for r in rels if (now - r[0]).days < window]
picked = [rels[0][1]]
if not latest_only:
    for age in (30, 60, window - 1):
        older = [tag for when, tag in rels if (now - when).days >= age]
        if older and older[0] not in picked:
            picked.append(older[0])
print(" ".join(picked))' "$WINDOW_DAYS" "${LATEST_ONLY:-0}"
}

fetch() { # $1 = version tag, prints the directory holding its binaries
  local dir="$CACHE/$1"
  if [ ! -x "$dir/pulumi/pulumi" ]; then
    local url="https://get.pulumi.com/releases/sdk/pulumi-$1-$os-$arch.tar.gz"
    echo "downloading $url" >&2
    rm -rf "$dir.tmp" && mkdir -p "$dir.tmp"
    curl -fsSL "$url" | tar -xz -C "$dir.tmp"
    rm -rf "$dir" && mv "$dir.tmp" "$dir"
  fi
  echo "$dir/pulumi"
}

if [ $# -gt 0 ]; then versions="$*"; else versions=$(select_versions); fi
echo "pulumi CLI versions to test: $versions"
failed=()
for v in $versions; do
  bin=$(fetch "$v")
  printf '\n######## pulumi %s\n' "$v"
  if PATH="$bin:$PATH" "$ROOT/scripts/e2e.sh"; then :; else failed+=("$v"); fi
done
echo
if [ ${#failed[@]} -gt 0 ]; then echo "FAILED with: ${failed[*]}"; exit 1; fi
echo "all versions passed: $versions"
