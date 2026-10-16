#!/usr/bin/env bash
# Assemble a metis distribution folder for one platform:
#   dist/metis-<version>-<platform>/{metis, bin/duckdb, extensions/...}
# Usage: scripts/build.sh [platform]   (default: the host, e.g. osx_arm64)
# Needs network for the downloads; they are cached in build/cache.
set -euo pipefail

cd "$(dirname "$0")/.."
# shellcheck source=versions.env
source versions.env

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
OS="${PLATFORM%_*}"
ARCH="${PLATFORM#*_}"
case "$OS" in
  osx) GOOS=darwin; CLI_ZIP=duckdb_cli-osx-universal.zip ;;
  linux) GOOS=linux; CLI_ZIP=duckdb_cli-linux-$ARCH.zip ;;
  windows) GOOS=windows; CLI_ZIP=duckdb_cli-windows-$ARCH.zip ;;
  *) echo "unknown platform $PLATFORM" >&2; exit 1 ;;
esac
EXE=""
[ "$OS" = windows ] && EXE=.exe

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
CACHE="build/cache/$DUCKDB_VERSION/$PLATFORM"
OUT="dist/metis-$VERSION-$PLATFORM"

fetch() { # url dest
  if [ ! -s "$2" ]; then
    echo "fetch $1"
    curl -fsSL --retry 3 -o "$2.part" "$1"
    mv "$2.part" "$2"
  fi
}

mkdir -p "$CACHE"
fetch "https://github.com/duckdb/duckdb/releases/download/$DUCKDB_VERSION/$CLI_ZIP" "$CACHE/$CLI_ZIP"
for e in $CORE_EXTENSIONS; do
  fetch "https://extensions.duckdb.org/$DUCKDB_VERSION/$PLATFORM/$e.duckdb_extension.gz" "$CACHE/$e.duckdb_extension.gz"
done
for e in $COMMUNITY_EXTENSIONS; do
  fetch "https://community-extensions.duckdb.org/$DUCKDB_VERSION/$PLATFORM/$e.duckdb_extension.gz" "$CACHE/$e.duckdb_extension.gz"
done

rm -rf "$OUT"
mkdir -p "$OUT/bin" "$OUT/extensions/$DUCKDB_VERSION/$PLATFORM"
unzip -q -o "$CACHE/$CLI_ZIP" -d "$OUT/bin"
chmod +x "$OUT/bin/duckdb$EXE"
for e in $CORE_EXTENSIONS $COMMUNITY_EXTENSIONS; do
  gunzip -c "$CACHE/$e.duckdb_extension.gz" > "$OUT/extensions/$DUCKDB_VERSION/$PLATFORM/$e.duckdb_extension"
done

CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$ARCH" \
  go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$OUT/metis$EXE" ./cmd/metis

echo "built $OUT"
