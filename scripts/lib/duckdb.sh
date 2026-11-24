# Shared by scripts/build.sh and scripts/update-checksums.sh: what to
# download for one DuckDB version and platform, and how to hash it.
# Source it after versions.env (it reads CORE_EXTENSIONS and
# COMMUNITY_EXTENSIONS).
# shellcheck shell=bash

# Shipped platforms, in the order of the checksum files.
# shellcheck disable=SC2034 # used by the scripts that source this file
PLATFORMS="linux_amd64 linux_arm64 osx_arm64 windows_amd64"

sha256() { # file
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

# The CLI asset was renamed in DuckDB 2: duckdb_cli-<target>.zip up to 1.x,
# duckdb-cli-<target>.tar.gz from 2.0. The .tar.gz is used on Windows too,
# as v2.0.0 has no Windows .zip.
duckdb_cli_archive() { # version platform
  local major="${1#v}" os="${2%_*}" arch="${2#*_}" target
  major="${major%%.*}"
  case "$os" in
    osx) target=osx-universal ;;
    *) target="$os-$arch" ;;
  esac
  if [ "$major" -le 1 ]; then
    echo "duckdb_cli-$target.zip"
  else
    echo "duckdb-cli-$target.tar.gz"
  fi
}

# Prints "<file> <url>" for the CLI archive and then every extension.
duckdb_downloads() { # version platform
  local cli e
  cli="$(duckdb_cli_archive "$1" "$2")"
  echo "$cli https://github.com/duckdb/duckdb/releases/download/$1/$cli"
  for e in $CORE_EXTENSIONS; do
    echo "$e.duckdb_extension.gz https://extensions.duckdb.org/$1/$2/$e.duckdb_extension.gz"
  done
  for e in $COMMUNITY_EXTENSIONS; do
    echo "$e.duckdb_extension.gz https://community-extensions.duckdb.org/$1/$2/$e.duckdb_extension.gz"
  done
}

# The pinned SHA-256 values for one DuckDB version, in sha256sum format:
# "<sha256>  <platform>/<file>".
duckdb_checksum_file() { # version
  echo "checksums/duckdb-$1.sha256"
}

# Prints the value for <platform>/<file> from a checksum file, or nothing.
# Fails when the file lists it more than once.
# A CR is dropped in case a Windows checkout converted the line endings.
duckdb_checksum() { # checksum-file platform file
  awk -v f="$2/$3" -v sums="$1" '
    { sub(/\r$/, "") }
    $2 == f { n++; v = $1 }
    END {
      if (n > 1) { print sums ": " f " is listed " n " times" > "/dev/stderr"; exit 1 }
      if (n == 1) print v
    }' "$1"
}
