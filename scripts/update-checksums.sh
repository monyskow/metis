#!/usr/bin/env bash
# Download the DuckDB CLI archive and every extension for all shipped
# platforms and write their SHA-256 values to checksums/duckdb-<version>.sha256,
# which scripts/build.sh checks the downloads against. The .info files
# build.sh generates for the community and Query.Farm extensions, and the
# licence texts, are listed there too.
# It also checks that trust/query_farm.duckdb_extension.repo.json holds the
# keys the Query.Farm repository publishes, that the extensions are the
# builds versions.env names, and that they link the library versions
# scripts/lib/notices.sh lists (notices_linked). Through gh it also checks
# DATABASE_CONNECTOR_REF (the submodule at each scanner ref) and MSSQL_REF
# (the commit of the MSSQL_VERSION tag).
# The texts for LICENSES/THIRD_PARTY_NOTICES.md (notices_downloads) are
# pinned under "notices/". When the DuckDB pin, an extension, a vcpkg
# dependency of an extension or a Go module changes, review that list and
# the versions in versions.env by hand: these checks only catch the
# version strings the binaries show, not a new library.
# The mysql_scanner sources (scripts/lib/sources.sh) are pinned under
# "sources/", after checking that the duckdb-mysql vcpkg port pins the same
# connector tarball, and that VCPKG_BASELINE, VCPKG_DUCKDB_PORTS_BASELINE
# and the zlib and OpenSSL versions match DuckDB and vcpkg. Through gh it
# also checks EXTENSION_CI_TOOLS_REF. Review that list too when the DuckDB
# pin, MYSQL_SCANNER_REF or MARIADB_CONNECTOR_C_VERSION changes.
# Usage: scripts/update-checksums.sh [--no-gh] <version>   e.g. v2.0.1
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
# shellcheck source=scripts/lib/notices.sh
source scripts/lib/notices.sh
# shellcheck source=scripts/lib/sources.sh
source scripts/lib/sources.sh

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

# The refs the binaries do not show, from GitHub.
if [ "$USE_GH" = 1 ]; then
  for repo in duckdb-sqlite:$SQLITE_SCANNER_REF duckdb-postgres:$POSTGRES_SCANNER_REF duckdb-mysql:$MYSQL_SCANNER_REF; do
    got="$(gh api "repos/duckdb/${repo%%:*}/contents/database-connector?ref=${repo#*:}" --jq .sha)"
    if [ "$got" != "$DATABASE_CONNECTOR_REF" ]; then
      echo "duckdb/${repo%%:*} at ${repo#*:} uses database-connector $got, versions.env has DATABASE_CONNECTOR_REF=$DATABASE_CONNECTOR_REF" >&2
      exit 1
    fi
  done
  got="$(gh api "repos/duckdb/duckdb-mysql/contents/extension-ci-tools?ref=$MYSQL_SCANNER_REF" --jq .sha)"
  if [ "$got" != "$EXTENSION_CI_TOOLS_REF" ]; then
    echo "duckdb/duckdb-mysql at $MYSQL_SCANNER_REF uses extension-ci-tools $got, versions.env has EXTENSION_CI_TOOLS_REF=$EXTENSION_CI_TOOLS_REF" >&2
    exit 1
  fi
  got="$(gh api "repos/hugr-lab/mssql-extension/commits/$MSSQL_VERSION" --jq .sha)"
  if [ "$got" != "$MSSQL_REF" ]; then
    echo "hugr-lab/mssql-extension $MSSQL_VERSION is $got, versions.env has MSSQL_REF=$MSSQL_REF" >&2
    exit 1
  fi
  echo "DATABASE_CONNECTOR_REF, EXTENSION_CI_TOOLS_REF and MSSQL_REF match GitHub" >&2
else
  echo "--no-gh: DATABASE_CONNECTOR_REF, EXTENSION_CI_TOOLS_REF and MSSQL_REF are not checked" >&2
fi

get() { # url dest
  echo "fetch $1" >&2
  mkdir -p "$(dirname "$2")"
  # A stalled download (under 1 KB/s for 60 s) aborts with exit 28, which --retry retries.
  curl -fsSL --retry 3 --connect-timeout 30 --speed-limit 1024 --speed-time 60 -o "$2" "$1"
}

# The trust file must hold exactly the keys the repository publishes (PEM
# there, the base64 body in the trust file).
get "$QUERY_FARM_URL/.well-known/duckdb-extension-repo.json" "$TMP/repo.json"
published="$(grep -o '"-----BEGIN PUBLIC KEY-----[^"]*"' "$TMP/repo.json" |
  sed -e 's/-----[A-Z ]*-----//g' -e 's/\\n//g' -e 's/"//g' | sort)"
pinned="$(grep -oE '"MII[A-Za-z0-9+/=]+"' trust/query_farm.duckdb_extension.repo.json | tr -d '"' | sort)"
if [ -z "$published" ] || [ "$published" != "$pinned" ]; then
  echo "the keys in trust/query_farm.duckdb_extension.repo.json differ from $QUERY_FARM_URL/.well-known/duckdb-extension-repo.json" >&2
  echo "published:" >&2
  echo "$published" >&2
  exit 1
fi
echo "trust file matches the keys the Query.Farm repository publishes" >&2

: >"$TMP/sums"
for platform in $PLATFORMS; do
  mkdir -p "$TMP/$platform"
  list="$(duckdb_downloads "$VERSION" "$platform")"
  while read -r file url; do
    get "$url" "$TMP/$platform/$file"
    echo "$(sha256 "$TMP/$platform/$file")  $platform/$file" >>"$TMP/sums"
  done <<<"$list"
  # The .info files build.sh writes, from the same extension files.
  for e in $COMMUNITY_EXTENSIONS; do
    gunzip -c "$TMP/$platform/$e.duckdb_extension.gz" >"$TMP/$platform/$e.duckdb_extension"
    duckdb_write_info "$TMP/$platform/$e.duckdb_extension" "$VERSION" "$platform" "$e" community
    echo "$(sha256 "$TMP/$platform/$e.duckdb_extension.info")  $platform/$e.duckdb_extension.info" >>"$TMP/sums"
  done
  for e in $QUERY_FARM_EXTENSIONS; do
    f="$TMP/$platform/query_farm/$e.duckdb_extension"
    gunzip -c "$f.gz" >"$f"
    duckdb_write_info "$f" "$VERSION" "$platform" "$e" query_farm
    echo "$(sha256 "$f.info")  $platform/query_farm/$e.duckdb_extension.info" >>"$TMP/sums"
  done
  f="$TMP/$platform/query_farm/httpserver.duckdb_extension"
  got="$(duckdb_extension_field "$f" 4)"
  if [ "$got" != "$QUERY_FARM_HTTPSERVER_REF" ]; then
    echo "$platform httpserver is build $got, versions.env has QUERY_FARM_HTTPSERVER_REF=$QUERY_FARM_HTTPSERVER_REF" >&2
    exit 1
  fi
  for e in $CORE_EXTENSIONS; do
    gunzip -c "$TMP/$platform/$e.duckdb_extension.gz" >"$TMP/$platform/$e.duckdb_extension"
  done
  notices_check_refs "$TMP/$platform" "$platform"
  for e in $CORE_EXTENSIONS $COMMUNITY_EXTENSIONS query_farm/httpserver; do
    f="$TMP/$platform/$e.duckdb_extension"
    if ! notices_check_linked "$f" "$e" "$platform"; then
      echo "found:" >&2
      LC_ALL=C grep -aoE 'OpenSSL [0-9]+\.[0-9]+\.[0-9]+ |libmariadb/src/v[0-9.]+|inflate [0-9.]+ Copyright|expat_[0-9.]+' "$f" | sort -u >&2 || true
      exit 1
    fi
  done
done

while read -r file url; do
  get "$url" "$TMP/licenses/$file"
  echo "$(sha256 "$TMP/licenses/$file")  licenses/$file" >>"$TMP/sums"
done <<<"$(duckdb_license_downloads "$VERSION")"
while read -r file url _; do
  get "$url" "$TMP/notices/$file"
  echo "$(sha256 "$TMP/notices/$file")  notices/$file" >>"$TMP/sums"
done <<<"$(notices_downloads "$VERSION")"
while read -r file url; do
  get "$url" "$TMP/sources/$file"
  echo "$(sha256 "$TMP/sources/$file")  sources/$file" >>"$TMP/sums"
done <<<"$(sources_downloads "$VERSION")"
sources_check_port "$TMP/sources"
echo "the duckdb-mysql vcpkg port pins the MariaDB Connector/C tarball in sources/" >&2
while read -r file url; do
  get "$url" "$TMP/vcpkg/$file"
done <<<"$(sources_vcpkg_downloads "$VERSION")"
sources_check_vcpkg "$TMP/vcpkg"
echo "VCPKG_BASELINE, VCPKG_DUCKDB_PORTS_BASELINE and the vcpkg zlib and openssl versions match" >&2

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
