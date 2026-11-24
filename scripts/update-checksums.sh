#!/usr/bin/env bash
# Download the DuckDB CLI archive and every extension for all shipped
# platforms and write their SHA-256 values to checksums/duckdb-<version>.sha256,
# which scripts/build.sh checks the downloads against.
# Usage: scripts/update-checksums.sh <version>   e.g. v1.5.6
# Downloads go to a fresh temporary folder, not build/cache, so the values
# are of what the servers send today. Review the diff before committing:
# a changed value for a version that did not change means upstream replaced
# the file under the same URL.
set -euo pipefail

cd "$(dirname "$0")/.."
VERSION="${1:-}"
if [[ ! "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "usage: scripts/update-checksums.sh v<major>.<minor>.<patch>, e.g. v1.5.6" >&2
  exit 1
fi
# shellcheck source=versions.env
source versions.env
# shellcheck source=scripts/lib/duckdb.sh
source scripts/lib/duckdb.sh

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
OUT="$(duckdb_checksum_file "$VERSION")"
mkdir -p "$(dirname "$OUT")"

for platform in $PLATFORMS; do
  mkdir -p "$TMP/$platform"
  while read -r file url; do
    echo "fetch $url" >&2
    curl -fsSL --retry 3 -o "$TMP/$platform/$file" "$url"
    echo "$(sha256 "$TMP/$platform/$file")  $platform/$file" >>"$TMP/sums"
  done < <(duckdb_downloads "$VERSION" "$platform")
done
mv "$TMP/sums" "$OUT"
cat "$OUT"
echo "wrote $OUT" >&2

# GitHub lists a SHA-256 digest for each release asset; compare the CLI
# archives with it when gh is available.
if command -v gh >/dev/null 2>&1 &&
  digests="$(gh api "repos/duckdb/duckdb/releases/tags/$VERSION" \
    --jq '.assets[] | "\(.digest | ltrimstr("sha256:"))  \(.name)"' 2>/dev/null)"; then
  for platform in $PLATFORMS; do
    cli="$(duckdb_cli_archive "$VERSION" "$platform")"
    want="$(awk -v f="$cli" '$2 == f { print $1 }' <<<"$digests")"
    got="$(duckdb_checksum "$OUT" "$platform" "$cli")"
    if [ -z "$want" ]; then
      echo "no GitHub digest for $cli" >&2
    elif [ "$want" != "$got" ]; then
      echo "$cli differs from the GitHub release digest: got $got, GitHub has $want" >&2
      exit 1
    fi
  done
  echo "CLI archives match the GitHub release digests" >&2
else
  echo "gh not available: CLI archives not compared with the GitHub release digests" >&2
fi
