# Shared by scripts/build.sh and scripts/update-checksums.sh: what to
# download for one DuckDB version and platform, how to hash it, and the
# .info files DuckDB 2 needs next to some extensions.
# Source it after versions.env (it reads CORE_EXTENSIONS,
# COMMUNITY_EXTENSIONS, QUERY_FARM_EXTENSIONS, QUERY_FARM_URL,
# QUERY_FARM_HTTPSERVER_REF and OPENSSL_VERSION).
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

# Prints the lines a "#L<first>-L<last>" anchor at the end of <url> names
# in <file>. Used for licence texts written as a comment block in the
# middle of a source file, where the leading comment is not the licence.
# The whole file is pinned by SHA-256, so the line numbers cannot drift
# unnoticed for one pinned version; the check that every line is a comment
# catches a range carried over to a version where the block moved.
duckdb_line_range() { # url file
  local first last text
  if [[ ! "$1" =~ \#L([0-9]+)-L([0-9]+)$ ]]; then
    echo "$1 does not end in #L<first>-L<last>" >&2
    return 1
  fi
  first="${BASH_REMATCH[1]}"
  last="${BASH_REMATCH[2]}"
  text="$(sed -n "${first},${last}p" "$2" | tr -d '\r')"
  if [ -z "$text" ] || [ "$(wc -l <<<"$text")" -ne $((last - first + 1)) ]; then
    echo "$2 has no lines $first-$last" >&2
    return 1
  fi
  if grep -qvE '^[[:space:]]*(//|/\*|\*)' <<<"$text"; then
    echo "lines $first-$last of $2 are not all comment lines: the licence block moved, fix the anchor in $1" >&2
    return 1
  fi
  echo "$text"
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
  for e in $QUERY_FARM_EXTENSIONS; do
    echo "query_farm/$e.duckdb_extension.gz $QUERY_FARM_URL/$1/$2/$e.duckdb_extension.gz"
  done
}

# Prints "<file> <url>" for the licence texts of what the Query.Farm
# httpserver build links in, beyond the extension itself: DuckDB (MIT) with
# its copy of Mbed TLS (Apache-2.0 or GPL-2.0-or-later, used under
# Apache-2.0), and OpenSSL (Apache-2.0), linked statically. They go to
# LICENSES/ and are listed under "licenses/" in the checksum file.
duckdb_license_downloads() { # version
  echo "duckdb-LICENSE https://raw.githubusercontent.com/duckdb/duckdb/$1/LICENSE"
  echo "duckdb-mbedtls-LICENSE https://raw.githubusercontent.com/duckdb/duckdb/$1/third_party/mbedtls/LICENSE"
  echo "httpserver-LICENSE https://raw.githubusercontent.com/Query-farm/httpserver/$QUERY_FARM_HTTPSERVER_REF/LICENSE"
  echo "openssl-LICENSE.txt https://raw.githubusercontent.com/openssl/openssl/openssl-$OPENSSL_VERSION/LICENSE.txt"
}

# The metadata DuckDB puts at the end of an extension file: 8 fields of 32
# bytes, NUL padded, before the 256-byte signature. Field 3 is the ABI
# ("CPP"), 4 the extension version, 5 the DuckDB version, 6 the platform.
duckdb_extension_field() { # file index
  tail -c $((512 - 32 * $2)) "$1" | head -c 32 | tr -d '\0'
}

# DuckDB 2 loads a community extension, or one from a user-provided
# repository, only with the <name>.duckdb_extension.info file that INSTALL
# writes next to it: it names the repository whose keys check the
# signature. Without it only the core keys count and LOAD fails. The file
# is DuckDB's binary serialization: per field a little-endian 16-bit id and
# the value (a one-byte number, or a one-byte length and the text), then
# 0xFFFF. This writes the fields INSTALL writes on 2.0.1 except the HTTP
# etag (104) and the signing key's fingerprint (107), which LOAD does not
# check (checked on 2.0.1 with a wrong and a missing fingerprint). The
# version (103) must match the extension's own metadata, so it is read from
# the file. Also fails when the file is for another DuckDB version or
# platform.
duckdb_write_info() { # extension-file version platform name repository
  local f="$1" ver="$2" plat="$3" name="$4" repo="$5" url repo_url kind ext_ver
  case "$repo" in
    community)
      repo_url=http://community-extensions.duckdb.org kind=1 ;;
    query_farm)
      repo_url="$QUERY_FARM_URL" kind=2 ;;
    *) echo "duckdb_write_info: unknown repository $repo" >&2; return 1 ;;
  esac
  url="$repo_url/$ver/$plat/$name.duckdb_extension.gz"
  if [ "$(duckdb_extension_field "$f" 5)" != "$ver" ] || [ "$(duckdb_extension_field "$f" 6)" != "$plat" ]; then
    echo "$f is for DuckDB '$(duckdb_extension_field "$f" 5)' on '$(duckdb_extension_field "$f" 6)', want $ver on $plat" >&2
    return 1
  fi
  ext_ver="$(duckdb_extension_field "$f" 4)"
  if [ -z "$ext_ver" ]; then
    echo "$f has no extension version in its metadata" >&2
    return 1
  fi
  {
    _info_number 100 1 # installed from a repository
    _info_text 101 "$url"
    _info_text 102 "$repo_url"
    _info_text 103 "$ext_ver"
    _info_number 105 "$kind" # as INSTALL writes it: 1 community, 2 user-provided
    _info_text 106 "$repo"
    printf '\377\377'
  } >"$f.info"
}

# shellcheck disable=SC2059 # the format is the octal escape of one byte
_info_byte() { printf "\\$(printf '%03o' "$1")"; }
_info_id() { _info_byte $(($1 & 255)); _info_byte $(($1 >> 8)); }
_info_number() { _info_id "$1"; _info_byte "$2"; }
_info_text() {
  # Longer texts need a multi-byte length, which no field here has.
  if [ "${#2}" -ge 128 ]; then
    echo "duckdb_write_info: '$2' is too long" >&2
    return 1
  fi
  _info_id "$1"
  _info_byte "${#2}"
  printf '%s' "$2"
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
