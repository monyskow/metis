# Shared by scripts/build.sh and scripts/update-checksums.sh: the
# corresponding source of mysql_scanner, which links MariaDB Connector/C
# (LGPL-2.1-or-later) statically. duckdb-mysql publishes the mysql_scanner
# binary under the LGPL v2.1 (the License section of its README), so every
# release that ships it carries this source:
#   - LICENSES/sources/ in the tool folder: the connector source tarball and
#     the vcpkg port with its patches (sources_write_folder);
#   - the release asset metis-<version>-mysql_scanner-sources.tar.gz: the
#     same, plus the duckdb-mysql and database-connector sources
#     (sources_write_archive).
# Source it after versions.env and scripts/lib/duckdb.sh.
#
# Where the inputs come from, for DuckDB v2.0.1 (check again when the
# DuckDB pin, MYSQL_SCANNER_REF or MARIADB_CONNECTOR_C_VERSION changes):
#   - DuckDB builds mysql_scanner from .github/config/extensions/
#     mysql_scanner.cmake at its tag: duckdb-mysql at MYSQL_SCANNER_REF with
#     only the database-connector submodule, no patches of its own.
#   - DuckDB's scripts/merge_vcpkg_deps.py merges the extensions' vcpkg.json
#     files. duckdb-mysql's vcpkg.json names its overlay port
#     vcpkg_ports/libmariadb, which takes precedence over vcpkg's own port.
#   - That port downloads the GitHub archive of mariadb-connector-c at
#     v<version> and pins it by SHA-512; sources_check_port compares that
#     value with the tarball shipped here.
# The three downloads are pinned under "sources/" in the checksum file.
# shellcheck shell=bash

# Prints "<file> <url>" per source tarball. The file names are the ones
# GitHub gives the archives.
sources_downloads() {
  local gh=https://github.com
  echo "mariadb-connector-c-$MARIADB_CONNECTOR_C_VERSION.tar.gz $gh/mariadb-corporation/mariadb-connector-c/archive/v$MARIADB_CONNECTOR_C_VERSION.tar.gz"
  echo "duckdb-mysql-$MYSQL_SCANNER_REF.tar.gz $gh/duckdb/duckdb-mysql/archive/$MYSQL_SCANNER_REF.tar.gz"
  echo "database-connector-$DATABASE_CONNECTOR_REF.tar.gz $gh/duckdb/database-connector/archive/$DATABASE_CONNECTOR_REF.tar.gz"
}

_sources_sha512() {
  if command -v sha512sum >/dev/null 2>&1; then
    sha512sum "$1" | cut -d' ' -f1
  else
    shasum -a 512 "$1" | cut -d' ' -f1
  fi
}

# Extracts vcpkg_ports/libmariadb from the duckdb-mysql tarball in <dir>
# into <dest> (the files of the port, no parent folders).
_sources_extract_port() { # dir dest
  local tmp
  tmp="$(mktemp -d)"
  if ! tar -xzf "$1/duckdb-mysql-$MYSQL_SCANNER_REF.tar.gz" -C "$tmp" \
    "duckdb-mysql-$MYSQL_SCANNER_REF/vcpkg_ports/libmariadb"; then
    rm -rf "$tmp"
    echo "no vcpkg_ports/libmariadb in duckdb-mysql $MYSQL_SCANNER_REF" >&2
    return 1
  fi
  mkdir -p "$2"
  cp -R "$tmp/duckdb-mysql-$MYSQL_SCANNER_REF/vcpkg_ports/libmariadb/." "$2/"
  rm -rf "$tmp"
}

# Fails unless the duckdb-mysql port in <dir> builds the connector tarball
# in <dir>: duckdb-mysql's vcpkg.json uses the overlay port, the port is
# MARIADB_CONNECTOR_C_VERSION from mariadb-corporation/mariadb-connector-c
# at v<version>, and its SHA-512 is that of the tarball.
sources_check_port() { # dir
  local tmp port want got
  tmp="$(mktemp -d)"
  port="$tmp/libmariadb"
  if ! _sources_extract_port "$1" "$port" ||
    ! tar -xzf "$1/duckdb-mysql-$MYSQL_SCANNER_REF.tar.gz" -C "$tmp" \
      "duckdb-mysql-$MYSQL_SCANNER_REF/vcpkg.json"; then
    rm -rf "$tmp"
    return 1
  fi
  local msg=""
  # shellcheck disable=SC2016 # CMake's ${VERSION}, matched literally
  local cmake_ref='REF "v${VERSION}"'
  if ! grep -q '"\./vcpkg_ports"' "$tmp/duckdb-mysql-$MYSQL_SCANNER_REF/vcpkg.json"; then
    msg="duckdb-mysql's vcpkg.json does not name the overlay port ./vcpkg_ports"
  elif ! grep -q "\"version-semver\": \"$MARIADB_CONNECTOR_C_VERSION\"" "$port/vcpkg.json"; then
    msg="the port is not version $MARIADB_CONNECTOR_C_VERSION ($(grep -o '"version[^,]*' "$port/vcpkg.json" || true))"
  elif ! grep -q 'REPO mariadb-corporation/mariadb-connector-c' "$port/portfile.cmake" ||
    ! grep -qF "$cmake_ref" "$port/portfile.cmake"; then
    msg="the port no longer downloads mariadb-corporation/mariadb-connector-c at v\${VERSION}"
  else
    want="$(awk '$1 == "SHA512" { print $2; exit }' "$port/portfile.cmake")"
    got="$(_sources_sha512 "$1/mariadb-connector-c-$MARIADB_CONNECTOR_C_VERSION.tar.gz")"
    [ "$want" = "$got" ] ||
      msg="the port pins SHA512 $want, the connector tarball has $got"
  fi
  rm -rf "$tmp"
  if [ -n "$msg" ]; then
    echo "duckdb-mysql $MYSQL_SCANNER_REF vcpkg_ports/libmariadb: $msg; review scripts/lib/sources.sh and versions.env" >&2
    return 1
  fi
}

# The README of both the folder and the archive. <kind> is folder or archive.
_sources_readme() { # kind duckdb-version archive-name
  local mcc="mariadb-connector-c-$MARIADB_CONNECTOR_C_VERSION.tar.gz"
  local short="${MYSQL_SCANNER_REF:0:10}"
  cat <<EOF
# mysql_scanner corresponding source

The DuckDB extension \`mysql_scanner\` shipped with metis
(\`extensions/$2/<platform>/mysql_scanner.duckdb_extension\`) links MariaDB
Connector/C $MARIADB_CONNECTOR_C_VERSION statically. MariaDB Connector/C is under the GNU
Lesser General Public License 2.1 or later (\`COPYING.LIB\` in its source).
duckdb-mysql, the source of the extension, is MIT, and its README
(section License) says the \`mysql_scanner\` binary is published under the
LGPL v2.1. This is the source that binary was built from, as far as it is
not DuckDB itself.

## Contents

| File | What |
|---|---|
| README.md | this file |
| $mcc | MariaDB Connector/C $MARIADB_CONNECTOR_C_VERSION, the GitHub archive of the tag v$MARIADB_CONNECTOR_C_VERSION of https://github.com/mariadb-corporation/mariadb-connector-c, unchanged |
EOF
  if [ "$1" = folder ]; then
    cat <<EOF
| vcpkg_ports/libmariadb/ | the vcpkg port that built it: \`portfile.cmake\` (download, build options), \`vcpkg.json\` and the patches (\`*.diff\`), from duckdb-mysql $short |

The release on https://github.com/monyskow/metis/releases that this zip
comes from also has the asset \`$3\`: the same files plus the
duckdb-mysql and database-connector sources.
EOF
  else
    cat <<EOF
| duckdb-mysql-$MYSQL_SCANNER_REF.tar.gz | duckdb-mysql at $MYSQL_SCANNER_REF, the GitHub archive of https://github.com/duckdb/duckdb-mysql at that commit, unchanged. The port with its patches is in \`vcpkg_ports/libmariadb/\`. The submodule folders are empty in a GitHub archive. |
| database-connector-$DATABASE_CONNECTOR_REF.tar.gz | the \`database-connector\` submodule of duckdb-mysql at that commit, the GitHub archive of https://github.com/duckdb/database-connector, unchanged |
| SHA256SUMS | SHA-256 of the three tarballs |

The zips of the same release carry the connector tarball and the port in
\`LICENSES/sources/\`.
EOF
  fi
  cat <<EOF

## How this maps to the shipped binary

- The binary is the build DuckDB publishes at
  \`https://extensions.duckdb.org/$2/<platform>/mysql_scanner.duckdb_extension.gz\`.
  metis pins its SHA-256 per platform in \`checksums/duckdb-$2.sha256\`
  of https://github.com/monyskow/metis, and its build checks that the
  extension's metadata version is \`$short\`, the first 10 characters of
  the duckdb-mysql commit $MYSQL_SCANNER_REF.
- DuckDB builds it from \`.github/config/extensions/mysql_scanner.cmake\`
  of https://github.com/duckdb/duckdb at the tag $2: duckdb-mysql at that
  commit with the \`database-connector\` submodule ($DATABASE_CONNECTOR_REF).
  The rest of the extension is compiled from DuckDB $2 itself (MIT,
  https://github.com/duckdb/duckdb/tree/$2), which is not included here.
- vcpkg builds the connector. DuckDB's \`scripts/merge_vcpkg_deps.py\` at
  the same tag merges the extensions' \`vcpkg.json\` files and sets the vcpkg
  baseline. duckdb-mysql's \`vcpkg.json\` names \`vcpkg_ports\` as an
  overlay port, so \`vcpkg_ports/libmariadb\` is used instead of vcpkg's
  own port. It downloads
  https://github.com/mariadb-corporation/mariadb-connector-c/archive/v$MARIADB_CONNECTOR_C_VERSION.tar.gz,
  pins it by SHA-512 in \`portfile.cmake\` and applies the patches listed
  there. The metis build checks that this SHA-512 is the one of
  \`$mcc\`.
- The Linux and macOS binaries contain the vcpkg build path
  \`libmariadb/src/v$MARIADB_CONNECTOR_C_VERSION\`; metis' \`scripts/update-checksums.sh\` checks it.
- The connector's other dependencies (zlib, and OpenSSL except on Windows,
  where it uses Schannel) come from vcpkg; their licences are in
  \`LICENSES/THIRD_PARTY_NOTICES.md\`.

## Rebuilding

To build \`mysql_scanner\` with a changed connector, change the source or
the port and build duckdb-mysql at $short as its README (sections
Development and Building & Loading the Extension) and DuckDB's build
documentation (https://duckdb.org/docs/stable/dev/building/overview)
describe. Its Makefile also needs the \`duckdb\` and \`extension-ci-tools\`
submodules, which a git clone of duckdb-mysql fetches with
\`git submodule update --init\`; to match the shipped binary, check out the
\`duckdb\` submodule at the tag $2. A build of your own is not signed by
DuckDB, so DuckDB loads it only with unsigned extensions allowed. metis
has not tested such a rebuild.
EOF
}

# Writes the connector tarball, the port and the README into <dest>
# (LICENSES/sources of a tool folder).
sources_write_folder() { # dir dest duckdb-version archive-name
  mkdir -p "$2"
  cp "$1/mariadb-connector-c-$MARIADB_CONNECTOR_C_VERSION.tar.gz" "$2/"
  _sources_extract_port "$1" "$2/vcpkg_ports/libmariadb"
  _sources_readme folder "$3" "$4" >"$2/README.md"
}

# Writes the release asset <out>, a .tar.gz with one folder named like it:
# the three tarballs, SHA256SUMS and the README.
sources_write_archive() { # dir out duckdb-version
  local name tmp file
  name="$(basename "$2" .tar.gz)"
  tmp="$(mktemp -d)"
  mkdir -p "$tmp/$name"
  : >"$tmp/$name/SHA256SUMS"
  while read -r file _; do
    cp "$1/$file" "$tmp/$name/"
    echo "$(sha256 "$1/$file")  $file" >>"$tmp/$name/SHA256SUMS"
  done <<<"$(sources_downloads)"
  _sources_readme archive "$3" "$(basename "$2")" >"$tmp/$name/README.md"
  mkdir -p "$(dirname "$2")"
  # Plain ustar without owners or extended attributes (macOS adds some to
  # downloads), so any tar reads it without warnings. COPYFILE_DISABLE
  # keeps macOS tar from adding ._ files.
  local flags=(--format=ustar --owner=0 --group=0 --numeric-owner)
  if tar --version 2>/dev/null | grep -q bsdtar; then
    flags=(--format=ustar --uid=0 --gid=0 --no-xattrs --no-acls --no-fflags)
  fi
  COPYFILE_DISABLE=1 tar "${flags[@]}" -czf "$2.part" -C "$tmp" "$name"
  mv "$2.part" "$2"
  rm -rf "$tmp"
}
