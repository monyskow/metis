#!/usr/bin/env bash
# Write the list of third-party texts in the Duck-UI bundle,
# notices/duck-ui/<version>.list, and their SHA-256 values,
# checksums/duck-ui-<version>.sha256, which scripts/build.sh uses for the
# Duck-UI part of LICENSES/THIRD_PARTY_NOTICES.md (scripts/lib/duckui.sh).
# Usage: scripts/update-duckui-notices.sh [<version>]   default DUCKUI_VERSION
#
# It builds Duck-UI from the source at the tag with its lockfile (bun
# DUCKUI_BUN_VERSION, install scripts off) and a Vite config that records
# which modules end up in which output file
# (scripts/lib/duckui-vite-inventory.ts), and fails unless the output is the
# release tarball, file for file. scripts/lib/duckui-inventory.mjs then checks
# the reviewed notices/duck-ui/manual.list against that build (versions,
# version strings in the output, every dist file and every npm package,
# also the ones inside prebuilt bundles) and lists the texts.
# Needs network (GitHub, the npm registry, crates.io), node, npm, curl and
# tar; bun is taken from PATH when it is DUCKUI_BUN_VERSION, else installed
# into the temporary folder with npm.
# The build runs Duck-UI's own Vite config and build tools. Review the
# diff of both files before committing; a changed value for a text that did
# not change means upstream replaced the file under the same URL.
set -euo pipefail

cd "$(dirname "$0")/.."
# shellcheck source=versions.env
source versions.env
# shellcheck source=scripts/lib/duckdb.sh
source scripts/lib/duckdb.sh
# shellcheck source=scripts/lib/duckui.sh
source scripts/lib/duckui.sh

VERSION="${1:-$DUCKUI_VERSION}"
if [ $# -gt 1 ] || [[ ! "$VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "usage: scripts/update-duckui-notices.sh [v<major>.<minor>.<patch>], e.g. $DUCKUI_VERSION" >&2
  exit 1
fi
for tool in node npm curl tar; do
  command -v "$tool" >/dev/null 2>&1 || { echo "$tool not found" >&2; exit 1; }
done

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
REPO=https://github.com/caioricciuti/duck-ui

# The release tarball metis ships, and the source at the same tag.
_duckui_curl "$REPO/releases/download/$VERSION/duck-ui-$VERSION-dist.tar.gz" "$TMP/release.tar.gz"
got="$(sha256 "$TMP/release.tar.gz")"
if [ "$VERSION" = "$DUCKUI_VERSION" ] && [ "$got" != "$DUCKUI_SHA256" ]; then
  echo "the $VERSION release tarball is $got, versions.env has DUCKUI_SHA256=$DUCKUI_SHA256" >&2
  exit 1
fi
mkdir "$TMP/release" "$TMP/src"
tar -xzf "$TMP/release.tar.gz" -C "$TMP/release"
_duckui_curl "$REPO/archive/refs/tags/$VERSION.tar.gz" "$TMP/source.tar.gz"
tar -xzf "$TMP/source.tar.gz" -C "$TMP/src" --strip-components=1

BUN=bun
if ! command -v bun >/dev/null 2>&1 || [ "$(bun --version)" != "$DUCKUI_BUN_VERSION" ]; then
  echo "installing bun $DUCKUI_BUN_VERSION into the temporary folder" >&2
  npm install --silent --prefix "$TMP/bun" "bun@$DUCKUI_BUN_VERSION" >&2
  BUN="$TMP/bun/node_modules/.bin/bun"
fi
cp scripts/lib/duckui-vite-inventory.ts "$TMP/src/vite.inventory.config.ts"
(
  cd "$TMP/src"
  "$BUN" install --frozen-lockfile --ignore-scripts >&2
  INVENTORY_OUT="$TMP/inventory.json" "$BUN" run build --config vite.inventory.config.ts >&2
)
if ! diff -r "$TMP/src/dist" "$TMP/release" >"$TMP/diff" 2>&1; then
  head -20 "$TMP/diff" >&2
  echo "the build of the $VERSION source differs from the release tarball, so its module inventory does not describe it" >&2
  exit 1
fi
echo "the build of the $VERSION source matches the release tarball" >&2

raw="$(node scripts/lib/duckui-inventory.mjs "$TMP/src" "$TMP/inventory.json" "$TMP/release" notices/duck-ui/manual.list)"
list="$(duckui_expand "$raw" "$TMP/texts")"
duckui_fetch_texts "$list" "$TMP/texts"
: >"$TMP/sums"
while read -r file _; do
  echo "$(sha256 "$TMP/texts/$file")  notices/$file" >>"$TMP/sums"
done <<<"$list"
# The writer must accept every text (no Markdown fence in one).
DUCKUI_VERSION="$VERSION" duckui_notices_write "$TMP/texts" "$list" >/dev/null

LIST="$(duckui_list_file "$VERSION")"
SUMS="$(duckui_checksum_file "$VERSION")"
{
  echo "# Written by scripts/update-duckui-notices.sh $VERSION from a rebuild of Duck-UI"
  echo "# and notices/duck-ui/manual.list; do not edit, edit manual.list and run it again."
  echo "$list"
} >"$TMP/list"
mkdir -p "$(dirname "$LIST")" "$(dirname "$SUMS")"
mv "$TMP/list" "$LIST"
mv "$TMP/sums" "$SUMS"
echo "wrote $LIST ($(wc -l <"$SUMS" | tr -d ' ') texts) and $SUMS" >&2
