#!/usr/bin/env bash
# Download the DuckDB CLI archive and every extension for all shipped
# platforms and write their SHA-256 values to checksums/duckdb-<version>.sha256,
# which scripts/build.sh checks the downloads against.
# Usage: scripts/update-checksums.sh [--no-gh] <version>   e.g. v1.5.6
# The CLI archives are also compared with the SHA-256 digests GitHub lists
# for the release assets, through gh. --no-gh skips that comparison.
# Downloads go to a fresh temporary folder, not build/cache, so the values
# are of what the servers send today. The checksum file is only replaced
# when everything passed. Review the diff before committing: a changed value
# for a version that did not change means upstream replaced the file under
# the same URL.
set -euo pipefail

cd "$(dirname "$0")/.."
USE_GH=1
if [ "${1:-}" = --no-gh ]; then
  USE_GH=0
  shift
fi
VERSION="${1:-}"
if [ $# -ne 1 ] || [[ ! "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "usage: scripts/update-checksums.sh [--no-gh] v<major>.<minor>.<patch>, e.g. v1.5.6" >&2
  exit 1
fi
# shellcheck source=versions.env
source versions.env
# shellcheck source=scripts/lib/duckdb.sh
source scripts/lib/duckdb.sh

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
OUT="$(duckdb_checksum_file "$VERSION")"

# GitHub digests first, so a gh problem fails before the downloads.
# Lines are "<asset name> <sha256>"; the sha256 is empty for assets without
# a digest (older releases).
digests=""
if [ "$USE_GH" = 1 ]; then
  if ! command -v gh >/dev/null 2>&1; then
    echo "WARNING: gh not found, CLI archives are not compared with the GitHub release digests" >&2
    USE_GH=0
  elif ! digests="$(gh api "repos/duckdb/duckdb/releases/tags/$VERSION" \
    --jq '.assets[] | "\(.name) \(.digest // "" | ltrimstr("sha256:"))"' 2>"$TMP/gh.err")"; then
    cat "$TMP/gh.err" >&2
    echo "gh api failed for the DuckDB $VERSION release; fix gh, or pass --no-gh to skip the comparison" >&2
    exit 1
  fi
else
  echo "--no-gh: CLI archives are not compared with the GitHub release digests" >&2
fi

: >"$TMP/sums"
for platform in $PLATFORMS; do
  mkdir -p "$TMP/$platform"
  list="$(duckdb_downloads "$VERSION" "$platform")"
  while read -r file url; do
    echo "fetch $url" >&2
    # A stalled download (under 1 KB/s for 60 s) aborts with exit 28, which --retry retries.
    curl -fsSL --retry 3 --connect-timeout 30 --speed-limit 1024 --speed-time 60 \
      -o "$TMP/$platform/$file" "$url"
    echo "$(sha256 "$TMP/$platform/$file")  $platform/$file" >>"$TMP/sums"
  done <<<"$list"
done

if [ "$USE_GH" = 1 ]; then
  failed=0
  for platform in $PLATFORMS; do
    cli="$(duckdb_cli_archive "$VERSION" "$platform")"
    want="$(awk -v f="$cli" '$1 == f { print $2 }' <<<"$digests")"
    got="$(duckdb_checksum "$TMP/sums" "$platform" "$cli")"
    if [ -z "$want" ]; then
      echo "note: GitHub lists no digest for $cli, not cross-checked" >&2
    elif [ "$want" != "$got" ]; then
      echo "$cli differs from the GitHub release digest: got $got, GitHub has $want" >&2
      failed=1
    else
      echo "$cli matches the GitHub release digest" >&2
    fi
  done
  if [ "$failed" = 1 ]; then
    echo "$OUT not changed" >&2
    exit 1
  fi
fi

mkdir -p "$(dirname "$OUT")"
mv "$TMP/sums" "$OUT"
cat "$OUT"
echo "wrote $OUT" >&2
