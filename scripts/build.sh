#!/usr/bin/env bash
# Assemble a metis distribution folder for one platform:
#   dist/metis-<version>-<platform>/{metis, bin/duckdb, extensions/...,
#     extension_repositories/, README.md, LICENSE, LICENSES/}
# and, when mysql_scanner is shipped, its corresponding source as the
# release asset dist/metis-<version>-mysql_scanner-sources.tar.gz
# (scripts/lib/sources.sh).
# The pinned Duck-UI bundle is extracted into internal/ui/dist and embedded.
# Usage: scripts/build.sh [platform]   (default: the host, e.g. osx_arm64)
# Needs network for the downloads; they are cached in build/cache.
# The DuckDB CLI and extensions are checked against checksums/duckdb-<ver>.sha256
# (written by scripts/update-checksums.sh); a missing or wrong value fails.
# DUCKDB_VERSION from the environment overrides the pin in versions.env,
# e.g. DUCKDB_VERSION=v2.0.1 scripts/build.sh. Such a build goes to
# dist/metis-<version>-<platform>-duckdb<duckdb version>, so it does not
# replace the pinned build and the dist/metis-*-<platform> globs skip it.
# Without a checksum file for that version the downloads are not verified.
set -euo pipefail

cd "$(dirname "$0")/.."
DUCKDB_VERSION_ENV="${DUCKDB_VERSION:-}"
# shellcheck source=versions.env
source versions.env
# shellcheck source=scripts/lib/duckdb.sh
source scripts/lib/duckdb.sh
# shellcheck source=scripts/lib/notices.sh
source scripts/lib/notices.sh
# shellcheck source=scripts/lib/sources.sh
source scripts/lib/sources.sh
# shellcheck source=scripts/lib/duckui.sh
source scripts/lib/duckui.sh
DUCKDB_PIN="$DUCKDB_VERSION"
if [ -n "$DUCKDB_VERSION_ENV" ] && [ "$DUCKDB_VERSION_ENV" != "$DUCKDB_PIN" ]; then
  DUCKDB_VERSION="$DUCKDB_VERSION_ENV"
  echo "DUCKDB_VERSION override: $DUCKDB_VERSION (pin is $DUCKDB_PIN)"
fi
if [[ ! "$DUCKDB_VERSION" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
  echo "DUCKDB_VERSION must look like v<major>.<minor>.<patch>, e.g. v2.0.1, got '$DUCKDB_VERSION'" >&2
  exit 1
fi
# metis runs LOAD httpserver FROM query_farm, which DuckDB 1.x cannot parse.
major="${DUCKDB_VERSION#v}"
if [ "${major%%.*}" -lt 2 ]; then
  echo "metis needs DuckDB 2 or later (httpserver comes from the Query.Farm repository), got $DUCKDB_VERSION" >&2
  exit 1
fi

host_platform() {
  local os arch
  case "$(uname -s)" in
    Darwin) os=osx ;;
    Linux) os=linux ;;
    MINGW* | MSYS* | CYGWIN*) os=windows ;;
    *) echo "unsupported OS $(uname -s)" >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) echo "unsupported arch $(uname -m)" >&2; exit 1 ;;
  esac
  echo "${os}_${arch}"
}

PLATFORM="${1:-$(host_platform)}"
case "$PLATFORM" in
  linux_amd64 | linux_arm64 | osx_arm64 | windows_amd64) ;;
  osx_amd64 | windows_arm64)
    echo "$PLATFORM is not supported: no upstream mssql build (#18)" >&2
    exit 1 ;;
  *) echo "unknown platform $PLATFORM" >&2; exit 1 ;;
esac
OS="${PLATFORM%_*}"
ARCH="${PLATFORM#*_}"
case "$OS" in
  osx) GOOS=darwin ;;
  linux) GOOS=linux ;;
  windows) GOOS=windows ;;
  *) echo "unknown platform $PLATFORM" >&2; exit 1 ;;
esac
CLI_ARCHIVE="$(duckdb_cli_archive "$DUCKDB_VERSION" "$PLATFORM")"
EXE=""
[ "$OS" = windows ] && EXE=.exe

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
CACHE="build/cache/$DUCKDB_VERSION/$PLATFORM"
OUT="dist/metis-$VERSION-$PLATFORM"
[ "$DUCKDB_VERSION" = "$DUCKDB_PIN" ] || OUT="$OUT-duckdb$DUCKDB_VERSION"
SOURCES_NAME="metis-$VERSION-mysql_scanner-sources"
[ "$DUCKDB_VERSION" = "$DUCKDB_PIN" ] || SOURCES_NAME="$SOURCES_NAME-duckdb$DUCKDB_VERSION"
SOURCES_ARCHIVE="dist/$SOURCES_NAME.tar.gz"
SHIP_SOURCES=0
case " $CORE_EXTENSIONS " in *" mysql_scanner "*) SHIP_SOURCES=1 ;; esac

# With a sha256, a cached file that does not match is fetched again, and a
# download that does not match never enters the cache.
fetch() { # url dest [sha256]
  if [ -s "$2" ] && [ -n "${3:-}" ] && [ "$(sha256 "$2")" != "$3" ]; then
    echo "stale $2, fetching again"
    rm -f "$2"
  fi
  if [ ! -s "$2" ]; then
    echo "fetch $1"
    mkdir -p "$(dirname "$2")"
    # A stalled download (under 1 KB/s for 60 s) aborts with exit 28, which --retry retries.
    curl -fsSL --retry 3 --connect-timeout 30 --speed-limit 1024 --speed-time 60 \
      -o "$2.part" "$1"
    if [ -n "${3:-}" ]; then
      local got
      got="$(sha256 "$2.part")"
      if [ "$got" != "$3" ]; then
        echo "checksum mismatch for $1: got $got, want $3" >&2
        rm -f "$2.part"
        exit 1
      fi
    fi
    mv "$2.part" "$2"
  fi
}

# Duck-UI: platform independent, embedded into the binary from internal/ui/dist.
UI_CACHE="build/cache/duck-ui/$DUCKUI_VERSION"
UI_TAR="duck-ui-$DUCKUI_VERSION-dist.tar.gz"
UI_DIST=internal/ui/dist
mkdir -p "$UI_CACHE"
fetch "https://github.com/caioricciuti/duck-ui/releases/download/$DUCKUI_VERSION/$UI_TAR" \
  "$UI_CACHE/$UI_TAR" "$DUCKUI_SHA256"
fetch "https://raw.githubusercontent.com/caioricciuti/duck-ui/$DUCKUI_VERSION/LICENSE.md" \
  "$UI_CACHE/LICENSE.md" "$DUCKUI_LICENSE_SHA256"
find "$UI_DIST" -mindepth 1 ! -name .gitkeep -exec rm -rf {} +
tar -xzf "$UI_CACHE/$UI_TAR" -C "$UI_DIST"
if [ ! -f "$UI_DIST/index.html" ]; then
  echo "Duck-UI bundle has no index.html at its root: $UI_CACHE/$UI_TAR" >&2
  exit 1
fi
# The texts of the third-party code in the bundle, always verified. They
# depend on Duck-UI only, not on DUCKDB_VERSION.
DUCKUI_LIST="$(duckui_list_file "$DUCKUI_VERSION")"
DUCKUI_SUMS="$(duckui_checksum_file "$DUCKUI_VERSION")"
if [ ! -f "$DUCKUI_LIST" ] || [ ! -f "$DUCKUI_SUMS" ]; then
  echo "no $DUCKUI_LIST or $DUCKUI_SUMS for Duck-UI $DUCKUI_VERSION: run scripts/update-duckui-notices.sh" >&2
  exit 1
fi
duckui_notices="$(duckui_list "$DUCKUI_LIST")"
duckui_fetch_texts "$duckui_notices" "$UI_CACHE/notices" "$DUCKUI_SUMS"

# duckdb-wasm ships one build, base: duckdb-base-*.wasm and its worker,
# reached through tiny JS stubs (duckdb-base-*.js,
# duckdb-browser-base.worker-*.js) that only export the hashed asset URL.
# The UI blocks on this engine at start, so a bundle without it is broken.
# Earlier duckdb-wasm versions had eh and mvp builds instead, so a layout
# change upstream is caught here rather than in the browser.
duckdb_wasm_base_found() {
  local stub ref wasm=0 worker=0
  for stub in "$UI_DIST"/assets/duckdb-base-*.js "$UI_DIST"/assets/duckdb-browser-base.worker-*.js; do
    # Stubs are tiny. The real worker matches the same glob but is no stub.
    [ -f "$stub" ] && [ "$(wc -c <"$stub")" -lt 1024 ] || continue
    ref="$(grep -oE "/assets/duckdb-(browser-)?base[-.][^\`\"' ]+" "$stub" || true)"
    [ -n "$ref" ] && [ -f "$UI_DIST$ref" ] || continue
    case "$ref" in
      *.wasm) wasm=$((wasm + 1)) ;;
      *.worker-*.js) worker=$((worker + 1)) ;;
    esac
  done
  [ "$wasm" = 1 ] && [ "$worker" = 1 ]
}
if ! duckdb_wasm_base_found; then
  echo "Duck-UI bundle layout changed: want one duckdb-wasm base build (duckdb-base-*.wasm and its worker, each behind a URL stub) in $UI_DIST/assets" >&2
  exit 1
fi
# The in-browser engine would fetch the excel and ducklake extensions at
# start, which the CSP blocks; see duckui_skip_wasm_extension_installs.
duckui_skip_wasm_extension_installs "$UI_DIST"

# The pinned version must have a checksum file with every value. A trial
# version (DUCKDB_VERSION override) may have none, then nothing is verified.
SUMS="$(duckdb_checksum_file "$DUCKDB_VERSION")"
VERIFY=1
if [ ! -f "$SUMS" ]; then
  if [ "$DUCKDB_VERSION" = "$DUCKDB_PIN" ]; then
    echo "no $SUMS for the pinned DuckDB $DUCKDB_PIN: run scripts/update-checksums.sh $DUCKDB_PIN" >&2
    exit 1
  fi
  VERIFY=0
  echo "WARNING: no $SUMS, so the DuckDB $DUCKDB_VERSION CLI and extensions are NOT verified." >&2
  echo "WARNING: run scripts/update-checksums.sh $DUCKDB_VERSION to pin them." >&2
fi
pinned() { # group file -> the pinned sha256, or nothing for an unverified trial build
  [ "$VERIFY" = 1 ] || return 0
  local want
  want="$(duckdb_checksum "$SUMS" "$1" "$2")"
  if [ -z "$want" ]; then
    echo "no checksum for $1/$2 in $SUMS: run scripts/update-checksums.sh $DUCKDB_VERSION" >&2
    exit 1
  fi
  echo "$want"
}
check() { # group file path: a generated file must match its pinned sha256
  local want
  want="$(pinned "$1" "$2")"
  if [ -n "$want" ] && [ "$(sha256 "$3")" != "$want" ]; then
    echo "$3 does not match $1/$2 in $SUMS: got $(sha256 "$3"), want $want" >&2
    exit 1
  fi
}
mkdir -p "$CACHE"
downloads="$(duckdb_downloads "$DUCKDB_VERSION" "$PLATFORM")"
# The assignments fail the build when pinned fails; inside an argument the
# failure would be lost.
while read -r file url; do
  want="$(pinned "$PLATFORM" "$file")"
  fetch "$url" "$CACHE/$file" "$want"
done <<<"$downloads"
LICENSE_CACHE="build/cache/$DUCKDB_VERSION/licenses"
licenses="$(duckdb_license_downloads "$DUCKDB_VERSION")"
while read -r file url; do
  want="$(pinned licenses "$file")"
  fetch "$url" "$LICENSE_CACHE/$file" "$want"
done <<<"$licenses"
# The notices texts are always verified. A trial build (VERIFY=0) has no
# reviewed list of its own, so it takes the pinned DuckDB's list and values.
NOTICES_VERSION="$DUCKDB_VERSION"
[ "$VERIFY" = 1 ] || NOTICES_VERSION="$DUCKDB_PIN"
NOTICES_SUMS="$(duckdb_checksum_file "$NOTICES_VERSION")"
NOTICES_CACHE="build/cache/$NOTICES_VERSION/notices"
notices="$(notices_downloads "$NOTICES_VERSION")"
while read -r file url _; do
  want="$(duckdb_checksum "$NOTICES_SUMS" notices "$file")"
  if [ -z "$want" ]; then
    echo "no checksum for notices/$file in $NOTICES_SUMS: run scripts/update-checksums.sh $NOTICES_VERSION" >&2
    exit 1
  fi
  fetch "$url" "$NOTICES_CACHE/$file" "$want"
done <<<"$notices"
# The mysql_scanner sources, like the notices texts: always verified, and
# a trial build takes the pinned DuckDB's list and values.
SOURCES_CACHE="build/cache/$NOTICES_VERSION/sources"
if [ "$SHIP_SOURCES" = 1 ]; then
  sources="$(sources_downloads "$NOTICES_VERSION")"
  while read -r file url; do
    want="$(duckdb_checksum "$NOTICES_SUMS" sources "$file")"
    if [ -z "$want" ]; then
      echo "no checksum for sources/$file in $NOTICES_SUMS: run scripts/update-checksums.sh $NOTICES_VERSION" >&2
      exit 1
    fi
    fetch "$url" "$SOURCES_CACHE/$file" "$want"
  done <<<"$sources"
  sources_check_port "$SOURCES_CACHE"
fi
GO_LICENSE="build/cache/go/$GO_LICENSE_TAG/LICENSE"
fetch "$(notices_go_license_url)" "$GO_LICENSE" "$GO_LICENSE_SHA256"
if [ "$(sha256 trust/query_farm.duckdb_extension.repo.json)" != "$QUERY_FARM_TRUST_SHA256" ]; then
  echo "trust/query_farm.duckdb_extension.repo.json does not match QUERY_FARM_TRUST_SHA256 in versions.env" >&2
  exit 1
fi

# The short user guide for the package; the repo README.md is for developers.
PACKAGE_README=package/README.md
if [ ! -f "$PACKAGE_README" ]; then
  echo "$PACKAGE_README is missing: it is the README.md of every package" >&2
  exit 1
fi

rm -rf "$OUT"
EXT="$OUT/extensions/$DUCKDB_VERSION/$PLATFORM"
mkdir -p "$OUT/bin" "$EXT" "$OUT/extension_repositories"
case "$CLI_ARCHIVE" in
  *.zip) unzip -q -o "$CACHE/$CLI_ARCHIVE" -d "$OUT/bin" ;;
  # Only the binary; tar's own error is shown, then the check below fails.
  *.tar.gz) tar -xzf "$CACHE/$CLI_ARCHIVE" -C "$OUT/bin" "duckdb$EXE" || true ;;
esac
if [ ! -f "$OUT/bin/duckdb$EXE" ]; then
  echo "no duckdb$EXE at the top level of $CACHE/$CLI_ARCHIVE" >&2
  exit 1
fi
chmod +x "$OUT/bin/duckdb$EXE"
for e in $CORE_EXTENSIONS $COMMUNITY_EXTENSIONS; do
  gunzip -c "$CACHE/$e.duckdb_extension.gz" > "$EXT/$e.duckdb_extension"
done
# DuckDB 2 needs the .info file INSTALL would write (see duckdb_write_info).
for e in $COMMUNITY_EXTENSIONS; do
  duckdb_write_info "$EXT/$e.duckdb_extension" "$DUCKDB_VERSION" "$PLATFORM" "$e" community
  check "$PLATFORM" "$e.duckdb_extension.info" "$EXT/$e.duckdb_extension.info"
done
# Where INSTALL ... FROM query_farm puts them; LOAD ... FROM query_farm
# looks there. The trust file is what CREATE EXTENSION REPOSITORY writes;
# the engine reads it from extension_repositories/ (engine.Repositories).
mkdir -p "$EXT/repositories/query_farm"
for e in $QUERY_FARM_EXTENSIONS; do
  f="$EXT/repositories/query_farm/$e.duckdb_extension"
  gunzip -c "$CACHE/query_farm/$e.duckdb_extension.gz" > "$f"
  duckdb_write_info "$f" "$DUCKDB_VERSION" "$PLATFORM" "$e" query_farm
  check "$PLATFORM" "query_farm/$e.duckdb_extension.info" "$f.info"
done
got="$(duckdb_extension_field "$EXT/repositories/query_farm/httpserver.duckdb_extension" 4)"
if [ "$VERIFY" = 1 ] && [ "$got" != "$QUERY_FARM_HTTPSERVER_REF" ]; then
  echo "httpserver is build $got, versions.env has QUERY_FARM_HTTPSERVER_REF=$QUERY_FARM_HTTPSERVER_REF" >&2
  exit 1
fi
# The notices list is for these builds; another build must fail until it
# was reviewed.
if [ "$VERIFY" = 1 ]; then
  notices_check_refs "$EXT" "$PLATFORM"
else
  echo "WARNING: LICENSES/THIRD_PARTY_NOTICES.md lists the builds of DuckDB $DUCKDB_PIN, not reviewed for $DUCKDB_VERSION" >&2
  got="$(duckdb_extension_field "$EXT/mysql_scanner.duckdb_extension" 4 2>/dev/null || true)"
  if [ "$SHIP_SOURCES" = 1 ] && [ "$got" != "${MYSQL_SCANNER_REF:0:10}" ]; then
    echo "WARNING: LICENSES/sources holds the sources of mysql_scanner ${MYSQL_SCANNER_REF:0:10} (DuckDB $DUCKDB_PIN), this mysql_scanner is build '$got'" >&2
  fi
fi
cp trust/query_farm.duckdb_extension.repo.json "$OUT/extension_repositories/"
# metis's own licence sits at the top of the folder; LICENSES/ is third-party.
cp "$PACKAGE_README" "$OUT/README.md"
cp LICENSE "$OUT/LICENSE"
mkdir -p "$OUT/LICENSES"
while read -r file _; do
  cp "$LICENSE_CACHE/$file" "$OUT/LICENSES/$file"
done <<<"$licenses"
cp "$UI_CACHE/LICENSE.md" "$OUT/LICENSES/duck-ui-LICENSE.md"
# Fonts bundled by Duck-UI.
cp "$UI_DIST/fonts/LICENSE-Inter.txt" "$UI_DIST/fonts/LICENSE-JetBrainsMono.txt" "$OUT/LICENSES/"
# Everything else linked into metis, bin/duckdb and the extensions.
# Without mysql_scanner no sources ship, and the notices do not name them.
sources_asset=""
[ "$SHIP_SOURCES" = 0 ] || sources_asset="$SOURCES_NAME.tar.gz"
notices_write "$OUT/LICENSES/THIRD_PARTY_NOTICES.md" "$NOTICES_CACHE" "$GOOS" "$ARCH" "$notices" "$GO_LICENSE" \
  "$sources_asset"
duckui_notices_write "$UI_CACHE/notices" "$duckui_notices" >>"$OUT/LICENSES/THIRD_PARTY_NOTICES.md"
# The corresponding source of mysql_scanner (LGPL-2.1, see the notices).
if [ "$SHIP_SOURCES" = 1 ]; then
  sources_write_folder "$SOURCES_CACHE" "$OUT/LICENSES/sources" "$NOTICES_VERSION" "$DUCKDB_VERSION" "$SOURCES_NAME.tar.gz"
  sources_write_archive "$SOURCES_CACHE" "$SOURCES_ARCHIVE" "$NOTICES_VERSION" "$DUCKDB_VERSION"
fi

LDFLAGS="-s -w -X main.version=$VERSION"
LDFLAGS="$LDFLAGS -X github.com/monyskow/metis/internal/ui.Version=$DUCKUI_VERSION"
# metis doctor compares the shipped trust file with this.
LDFLAGS="$LDFLAGS -X main.trustSHA256=$QUERY_FARM_TRUST_SHA256"
# metis.exe shows the metis mark: tools/winres renders it from the embedded
# SVG into a COFF object with the icon resources, which the linker takes
# from cmd/metis for this GOARCH only. The object is removed again, so a
# plain go build gets no stale icon.
if [ "$OS" = windows ]; then
  ICON_OBJECT="cmd/metis/rsrc_windows_$ARCH.syso"
  trap 'rm -f "$ICON_OBJECT"' EXIT
  go run ./tools/winres syso "$ARCH" "$ICON_OBJECT"
fi
CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$ARCH" \
  go build -trimpath -ldflags "$LDFLAGS" -o "$OUT/metis$EXE" ./cmd/metis
if [ "$OS" = windows ]; then
  go run ./tools/winres check "$OUT/metis$EXE"
fi

echo "built $OUT"
if [ "$SHIP_SOURCES" = 1 ]; then echo "built $SOURCES_ARCHIVE"; fi
