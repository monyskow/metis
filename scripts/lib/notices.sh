# Shared by scripts/build.sh and scripts/update-checksums.sh: the licence
# texts of the third-party code linked into the shipped binaries, which
# build.sh assembles into LICENSES/THIRD_PARTY_NOTICES.md.
# Source it after versions.env and scripts/lib/duckdb.sh.
#
# Review this list, and the versions in versions.env it uses, whenever the
# DuckDB pin, an extension, a vcpkg dependency of an extension or a Go
# module changes. Where each entry comes from:
#   - bin/duckdb: third_party/ of github.com/duckdb/duckdb at the tag, as far
#     as CMakeLists.txt, extension/*/CMakeLists.txt and
#     .github/config/bundled_extensions.cmake build it into the CLI, and
#     tools/shell/linenoise. Each extension also compiles in parts of DuckDB.
#   - an extension: its repository at the ref in versions.env, its submodules
#     and its vcpkg.json (with vcpkg_ports/), cross-checked with the version
#     strings in the binaries (notices_linked).
#   - the Duck-UI bundle: scripts/lib/duckui.sh, which build.sh appends.
#   - metis: the Go standard library (its LICENSE, pinned by GO_LICENSE_TAG
#     and GO_LICENSE_SHA256 in versions.env) and the modules go list reports
#     for ./cmd/metis. A module's texts are its LICENSE* and COPYING* files
#     from the module cache, which go.sum already verifies, or, for a module
#     without one, a text written by hand in notices/go/ (notices_go_texts).
# shellcheck shell=bash

# Prints "<file> <url> <component>|<licence>|<shipped in>" per text. The
# texts are pinned under "notices/" in the checksum file. A .c or .cpp file
# is a source whose leading comment holds the licence (only that is used); a
# README.md contributes only its "## License" section; a URL that ends in
# "#L<first>-L<last>" contributes only those lines (duckdb_line_range).
notices_downloads() { # duckdb-version
  local d="https://raw.githubusercontent.com/duckdb/duckdb/$1"
  local t="$d/third_party" gh=https://raw.githubusercontent.com
  local cli="bin/duckdb, and in part every extension"
  echo "duckdb-alp-LICENSE $d/src/include/duckdb/storage/compression/alp/algorithm/LICENSE ALP compression|MIT|$cli"
  echo "duckdb-alprd-LICENSE $d/src/include/duckdb/storage/compression/alprd/algorithm/LICENSE ALP-RD compression|MIT|$cli"
  echo "duckdb-brotli-LICENSE $t/brotli/LICENSE Brotli|MIT|$cli"
  echo "duckdb-concurrentqueue-LICENSE $t/concurrentqueue/LICENSE moodycamel::ConcurrentQueue|BSD-2-Clause OR BSL-1.0|$cli"
  echo "duckdb-fast_float-LICENSE $t/fast_float/LICENSE fast_float|MIT|$cli"
  echo "duckdb-fastpforlib-LICENSE $t/fastpforlib/LICENSE FastPFor|Apache-2.0|$cli"
  echo "duckdb-fmt-LICENSE $t/fmt/LICENSE {fmt}|MIT|$cli"
  echo "duckdb-fsst-LICENSE $t/fsst/LICENSE FSST|MIT|$cli"
  echo "duckdb-httplib-LICENSE $t/httplib/LICENSE cpp-httplib|MIT|$cli"
  # The LICENSE file DuckDB ships there is MIT (Art.sy), but the code is
  # from Redis under BSD-3-Clause, as the source headers say.
  echo "duckdb-hyperloglog-LICENSE $t/hyperloglog/LICENSE HyperLogLog (LICENSE file)|MIT|$cli"
  echo "duckdb-hyperloglog.cpp $t/hyperloglog/hyperloglog.cpp HyperLogLog (hyperloglog.cpp, from Redis)|BSD-3-Clause|$cli"
  echo "duckdb-sds.cpp $t/hyperloglog/sds.cpp SDS (sds.cpp, from Redis)|BSD-3-Clause|$cli"
  echo "duckdb-jaro_winkler-LICENSE $t/jaro_winkler/LICENSE jaro_winkler|MIT|$cli"
  echo "duckdb-jemalloc-LICENSE $t/jemalloc/LICENSE jemalloc|BSD-2-Clause|bin/duckdb on Linux"
  echo "duckdb-lz4-LICENSE $t/lz4/LICENSE LZ4|BSD-2-Clause|$cli"
  echo "duckdb-miniz-LICENSE $t/miniz/LICENSE miniz|MIT|$cli"
  echo "duckdb-parquet-LICENSE $t/parquet/LICENSE Apache Parquet format (generated code)|Apache-2.0|$cli"
  echo "duckdb-pcg-LICENSE $t/pcg/LICENSE PCG random|MIT|$cli"
  echo "duckdb-pdqsort-LICENSE $t/pdqsort/LICENSE pdqsort|Zlib|$cli"
  echo "duckdb-re2-LICENSE $t/re2/LICENSE RE2|BSD-3-Clause|$cli"
  echo "duckdb-ska_sort-LICENSE $t/ska_sort/LICENSE ska_sort|BSL-1.0|$cli"
  echo "duckdb-skiplist-LICENSE $t/skiplist/LICENSE skiplist|MIT|$cli"
  echo "duckdb-snappy-LICENSE $t/snappy/LICENSE Snappy|BSD-3-Clause|$cli"
  echo "duckdb-tdigest-LICENSE $t/tdigest/LICENSE t-digest|Apache-2.0|$cli"
  echo "duckdb-tdigest-NOTICES $t/tdigest/NOTICES t-digest (NOTICES)|Apache-2.0|$cli"
  echo "duckdb-thrift-LICENSE $t/thrift/thrift/LICENSE Apache Thrift|Apache-2.0|$cli"
  echo "duckdb-utf8proc-LICENSE $t/utf8proc/LICENSE utf8proc|MIT AND Unicode-DFS-2015|$cli"
  echo "duckdb-vergesort-LICENSE $t/vergesort/LICENSE vergesort|MIT|$cli"
  echo "duckdb-yyjson-LICENSE $t/yyjson/LICENSE yyjson|MIT|$cli"
  echo "duckdb-zstd-LICENSE $t/zstd/LICENSE Zstandard|BSD-3-Clause|$cli"
  # Two MIT notices inside DuckDB's own sources. merge_sort_tree.hpp (used
  # by the window functions) carries the full text as a comment block after
  # its includes. checksum.cpp and types/hash.cpp take hash constants from
  # robin-hood-hashing and name only "MIT License Copyright (c) 2018-2021
  # Martin Ankerl" with a link to its LICENSE at 3.11.5, which is the text.
  # The line range is for v2.0.1; duckdb_line_range fails if it moved.
  echo "duckdb-merge_sort_tree.hpp $d/src/include/duckdb/execution/merge_sort_tree.hpp#L27-L49 merge sort tree (src/include/duckdb/execution/merge_sort_tree.hpp, from salesforce.com)|MIT|$cli"
  echo "robin-hood-hashing-LICENSE $gh/martinus/robin-hood-hashing/3.11.5/LICENSE robin-hood-hashing 3.11.5 hash constants (src/common/checksum.cpp, src/common/types/hash.cpp)|MIT|$cli"
  # Apache Arrow code in DuckDB's own sources, built into the core by
  # src/common/adbc: a cut-down nanoarrow (nanoarrow.h and three files in
  # src/common/adbc/nanoarrow) and the ADBC API header, taken from ADBC
  # 0.7.0 ("Updating ADBC to 0.7", 2710e619e2). Each carries only the ASF
  # header, so the upstream NOTICE files and the plain Apache-2.0 text go
  # with it. DuckDB does not record its nanoarrow version; NOTICE.txt is the
  # same in 0.1.0, 0.2.0 and the commit the Duck-UI list pins. The upstream
  # LICENSE.txt files are not used: ADBC's lists Go and Python modules and
  # nanoarrow's adds flatcc, none of which DuckDB compiles in.
  echo "duckdb-nanoarrow.h $d/src/include/duckdb/common/arrow/nanoarrow/nanoarrow.h#L1-L16 Apache Arrow nanoarrow (src/include/duckdb/common/arrow/nanoarrow/nanoarrow.h, src/common/adbc/nanoarrow/allocator.cpp, metadata.cpp, schema.cpp)|Apache-2.0|$cli"
  echo "arrow-nanoarrow-NOTICE.txt $gh/apache/arrow-nanoarrow/665794510011c07d4a6932b248608c2c02113796/NOTICE.txt Apache Arrow nanoarrow (NOTICE, arrow-nanoarrow 6657945100)|Apache-2.0|$cli"
  echo "duckdb-adbc.h $d/src/include/duckdb/common/adbc/adbc.h#L7-L22 Apache Arrow ADBC 0.7.0 API (src/include/duckdb/common/adbc/adbc.h, options.h, adbc-init.hpp)|Apache-2.0|$cli"
  echo "arrow-adbc-NOTICE.txt $gh/apache/arrow-adbc/efb72b4729e0f99c7d1f6723c1a966e011fa478f/NOTICE.txt Apache Arrow ADBC (NOTICE, apache-arrow-adbc-0.7.0)|Apache-2.0|$cli"
  echo "apache-LICENSE-2.0.txt https://www.apache.org/licenses/LICENSE-2.0.txt Apache License 2.0 text (Apache Arrow nanoarrow and ADBC above)|Apache-2.0|$cli"
  echo "duckdb-linenoise-LICENSE $d/tools/shell/linenoise/LICENSE linenoise|BSD-2-Clause|bin/duckdb"
  echo "unicode-cldr-LICENSE $gh/unicode-org/cldr/release-$CLDR_VERSION/LICENSE Unicode CLDR $CLDR_VERSION data (icu extension)|Unicode-3.0|bin/duckdb"

  echo "duckdb-sqlite-LICENSE $gh/duckdb/duckdb-sqlite/$SQLITE_SCANNER_REF/LICENSE sqlite_scanner (duckdb-sqlite ${SQLITE_SCANNER_REF:0:10})|MIT|sqlite_scanner"
  echo "duckdb-postgres-LICENSE $gh/duckdb/duckdb-postgres/$POSTGRES_SCANNER_REF/LICENSE postgres_scanner (duckdb-postgres ${POSTGRES_SCANNER_REF:0:10})|MIT|postgres_scanner"
  echo "duckdb-mysql-LICENSE $gh/duckdb/duckdb-mysql/$MYSQL_SCANNER_REF/LICENSE mysql_scanner source (duckdb-mysql ${MYSQL_SCANNER_REF:0:10})|MIT (source)|mysql_scanner"
  # Upstream publishes the mysql_scanner binary under LGPL-2.1, because it
  # links libmariadb statically.
  echo "duckdb-mysql-README.md $gh/duckdb/duckdb-mysql/$MYSQL_SCANNER_REF/README.md mysql_scanner binary (duckdb-mysql ${MYSQL_SCANNER_REF:0:10} README, License)|LGPL-2.1 (binary)|mysql_scanner"
  echo "database-connector-LICENSE $gh/duckdb/database-connector/$DATABASE_CONNECTOR_REF/LICENSE database-connector ${DATABASE_CONNECTOR_REF:0:10}|MIT|sqlite_scanner, postgres_scanner, mysql_scanner"
  echo "libpq-COPYRIGHT $gh/postgres/postgres/REL_${LIBPQ_VERSION//./_}/COPYRIGHT libpq $LIBPQ_VERSION|PostgreSQL|postgres_scanner"
  echo "mariadb-connector-c-COPYING.LIB $gh/mariadb-corporation/mariadb-connector-c/v$MARIADB_CONNECTOR_C_VERSION/COPYING.LIB MariaDB Connector/C $MARIADB_CONNECTOR_C_VERSION|LGPL-2.1-or-later|mysql_scanner"
  # Parts of libmariadb (ma_charset.c, mariadb_lib.c, ma_stmt_codec.c and
  # others) come from PHP's mysqlnd under the PHP License 3.01, which wants
  # its text and an acknowledgment (in the notices intro) with binaries.
  echo "php-LICENSE $gh/php/php-src/php-8.3.0/LICENSE PHP code in MariaDB Connector/C (PHP License 3.01, text from php-src php-8.3.0)|PHP-3.01|mysql_scanner"
  # Dynamic columns (WITH_DYNCOL, on by default) are BSD-2-Clause. The
  # GPL-2.0 parsec plugin and the BSD gssapi and remote_io plugins are off
  # in the duckdb-mysql port (vcpkg_ports/libmariadb/portfile.cmake); check
  # that when the port changes.
  echo "mariadb_dyncol.c $gh/mariadb-corporation/mariadb-connector-c/v$MARIADB_CONNECTOR_C_VERSION/libmariadb/mariadb_dyncol.c MariaDB Connector/C dynamic columns (libmariadb/mariadb_dyncol.c)|BSD-2-Clause|mysql_scanner"
  echo "zlib-$MYSQL_ZLIB_VERSION-LICENSE $gh/madler/zlib/v$MYSQL_ZLIB_VERSION/LICENSE zlib $MYSQL_ZLIB_VERSION|Zlib|mysql_scanner"
  echo "duckdb-excel-LICENSE $gh/duckdb/duckdb-excel/$EXCEL_REF/LICENSE excel (duckdb-excel ${EXCEL_REF:0:10})|MIT|excel"
  echo "duckdb-excel-numformat-LICENSE $gh/duckdb/duckdb-excel/$EXCEL_REF/src/excel/numformat/LICENSE number formats from Apache OpenOffice (duckdb-excel src/excel/numformat)|Apache-2.0|excel"
  echo "expat-COPYING $gh/libexpat/libexpat/R_${EXPAT_VERSION//./_}/expat/COPYING Expat $EXPAT_VERSION|MIT|excel"
  echo "minizip-ng-LICENSE $gh/zlib-ng/minizip-ng/$MINIZIP_NG_VERSION/LICENSE minizip-ng $MINIZIP_NG_VERSION|Zlib|excel"
  echo "zlib-$EXCEL_ZLIB_VERSION-LICENSE $gh/madler/zlib/v$EXCEL_ZLIB_VERSION/LICENSE zlib $EXCEL_ZLIB_VERSION|Zlib|excel"
  echo "mssql-LICENSE $gh/hugr-lab/mssql-extension/$MSSQL_REF/LICENSE mssql (mssql-extension $MSSQL_VERSION)|MIT|mssql"
  echo "openssl-$MSSQL_OPENSSL_VERSION-LICENSE.txt $gh/openssl/openssl/openssl-$MSSQL_OPENSSL_VERSION/LICENSE.txt OpenSSL $MSSQL_OPENSSL_VERSION|Apache-2.0|mssql"
  echo "simdutf-LICENSE-MIT $gh/simdutf/simdutf/v$SIMDUTF_VERSION/LICENSE-MIT simdutf $SIMDUTF_VERSION, used under MIT|Apache-2.0 OR MIT|mssql"
}

# The Go licence, pinned in versions.env and not per DuckDB version. It is
# not taken from GOROOT, which some Go installs (Homebrew) ship without it.
notices_go_license_url() {
  echo "https://raw.githubusercontent.com/golang/go/$GO_LICENSE_TAG/LICENSE"
}

# Prints "<extension>|<platform globs>|<text>" per version string an
# extension binary must contain on those platforms, so a changed library
# version fails update-checksums.sh. Only strings every build of that
# platform keeps are listed (on Windows mysql_scanner uses Schannel, and
# the macOS builds carry no zlib or Expat version string).
notices_linked() {
  echo "postgres_scanner|*|OpenSSL $OPENSSL_VERSION "
  echo "mysql_scanner|osx_*,linux_*|OpenSSL $OPENSSL_VERSION "
  echo "mysql_scanner|osx_*,linux_*|libmariadb/src/v$MARIADB_CONNECTOR_C_VERSION"
  echo "mysql_scanner|linux_*,windows_*|inflate $MYSQL_ZLIB_VERSION Copyright"
  echo "excel|linux_*,windows_*|inflate $EXCEL_ZLIB_VERSION Copyright"
  echo "excel|linux_*|expat_$EXPAT_VERSION"
  echo "mssql|*|OpenSSL $MSSQL_OPENSSL_VERSION "
  echo "query_farm/httpserver|*|OpenSSL $OPENSSL_VERSION "
  echo "sqlite_scanner|*|$SQLITE_VERSION"
}

# Fails unless the core extensions and mssql are the builds versions.env
# names (their metadata version).
notices_check_refs() { # extension-dir platform-label
  local e want got
  for e in sqlite_scanner postgres_scanner mysql_scanner excel mssql; do
    case "$e" in
      sqlite_scanner) want="${SQLITE_SCANNER_REF:0:10}" ;;
      postgres_scanner) want="${POSTGRES_SCANNER_REF:0:10}" ;;
      mysql_scanner) want="${MYSQL_SCANNER_REF:0:10}" ;;
      excel) want="${EXCEL_REF:0:10}" ;;
      mssql) want="$MSSQL_VERSION" ;;
    esac
    got="$(duckdb_extension_field "$1/$e.duckdb_extension" 4)"
    if [ "$got" != "$want" ]; then
      echo "$2 $e is build '$got', versions.env pins '$want': review scripts/lib/notices.sh and update versions.env" >&2
      return 1
    fi
  done
}

# Fails unless <file> (extension <name> on <platform>) has every version
# string notices_linked lists for it.
notices_check_linked() { # file name platform
  local e globs text g match pats
  # IFS without a space keeps the trailing space of "OpenSSL 3.6.3 ".
  while IFS='|' read -r e globs text; do
    [ "$e" = "$2" ] || continue
    match=0
    IFS=, read -ra pats <<<"$globs"
    for g in "${pats[@]}"; do
      # shellcheck disable=SC2254 # g is a glob on purpose
      case "$3" in $g) match=1 ;; esac
    done
    [ "$match" = 1 ] || continue
    if ! LC_ALL=C grep -aqF "$text" "$1"; then
      echo "$3 $2 has no '$text': a linked library changed, review scripts/lib/notices.sh and versions.env" >&2
      return 1
    fi
  done <<<"$(notices_linked)"
}

# Prints the licence files of one Go module, one per line: the hand-written
# notices/go/<module path, "/" as "_">.txt when it exists, else the
# LICENSE* and COPYING* files at the top of the module. Fails when there is
# none.
notices_go_texts() { # module-path version module-dir
  local own="notices/go/${1//\//_}.txt" f found=0
  if [ -f "$own" ]; then
    echo "$own"
    return 0
  fi
  for f in "$3"/LICENSE* "$3"/COPYING*; do
    [ -f "$f" ] || continue
    echo "$f"
    found=1
  done
  if [ "$found" = 0 ]; then
    echo "Go module $1 $2 has no LICENSE* or COPYING* in $3: write its licence text to $own" >&2
    return 1
  fi
}

# Writes the notices file from the downloaded texts in <dir> (the list
# notices_downloads printed), the Go licence file and the Go module cache.
# GOOS and GOARCH pick the Go packages. <sources-asset> is the release
# asset with the mysql_scanner sources (scripts/lib/sources.sh), empty
# when they do not ship; then the paragraph on them is left out.
notices_write() { # out dir goos goarch list go-license sources-asset
  local out="$1" dir="$2" file url rest comp lic where go_lines path ver mdir texts t
  go_lines="$(CGO_ENABLED=0 GOOS="$3" GOARCH="$4" go list -deps \
    -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/metis | sort -u)"
  {
    sed "s/@SQLITE_VERSION@/$SQLITE_VERSION/" <<'EOF'
# Third-party notices

The metis zip ships `metis`, the DuckDB CLI (`bin/duckdb`), DuckDB
extensions and the Duck-UI web bundle. metis itself is under the MIT
licence (`LICENSE` next to the `LICENSES` folder). This file holds the
licence texts of the third-party code linked into them that has no file
of its own in this folder. The other files here cover:

| File | Component | Licence | Shipped in |
|---|---|---|---|
| duckdb-LICENSE | DuckDB | MIT | bin/duckdb, every extension |
| duckdb-mbedtls-LICENSE | Mbed TLS (DuckDB third_party/mbedtls), used under Apache-2.0 | Apache-2.0 OR GPL-2.0-or-later | bin/duckdb, and in part every extension |
| httpserver-LICENSE | httpserver (Query.Farm) | MIT | httpserver |
| openssl-LICENSE.txt | OpenSSL (the version in versions.env) | Apache-2.0 | httpserver, postgres_scanner, mysql_scanner (not on Windows) |
| duck-ui-LICENSE.md | Duck-UI | MIT | metis (embedded web UI) |
| LICENSE-Inter.txt, LICENSE-JetBrainsMono.txt | Inter, JetBrains Mono fonts | OFL-1.1 | metis (embedded web UI) |

Not covered by a text:

- SQLite @SQLITE_VERSION@, linked into sqlite_scanner, is in the public domain
  (https://sqlite.org/copyright.html).
- The time zone data of the icu extension comes from the IANA time zone
  database, which is in the public domain.
- System libraries the binaries load at run time (for example GSS.framework
  or libgssapi_krb5 for mssql Kerberos logins, the C and C++ runtimes) are
  not shipped.
- The third-party code inside the Duck-UI bundle (npm packages,
  DuckDB-Wasm and WebLLM) is listed in the Duck-UI part at the end of this
  file, with its own notes.

MariaDB Connector/C, linked statically into mysql_scanner, is under the
GNU Lesser General Public License 2.1 or later. Its source is
https://github.com/mariadb-corporation/mariadb-connector-c at the tag
v<version>, built with the vcpkg port and patches in vcpkg_ports/libmariadb
of https://github.com/duckdb/duckdb-mysql. That repository publishes the
mysql_scanner source under MIT and the mysql_scanner binary under the
LGPL v2.1 (the License section of its README, below). The version and the
commit are in the MariaDB Connector/C and mysql_scanner sections below.

EOF
    # printf, not sed: the asset name holds the metis version, which may
    # contain characters sed would treat as special. No asset, no paragraph.
    if [ -n "$7" ]; then
      # shellcheck disable=SC2016 # the backticks are Markdown
      printf '%s\n' \
        'The corresponding source of mysql_scanner ships with it:' \
        '' \
        '- `LICENSES/sources/` in this folder: the MariaDB Connector/C source (the' \
        '  tarball the vcpkg port downloads, unchanged), the port with its patches,' \
        '  and a README on how they map to the binary and how to rebuild it.' \
        "- The release asset \`$7\` next to this zip on" \
        '  https://github.com/monyskow/metis/releases: the connector, the' \
        '  duckdb-mysql source at the pinned commit with its database-connector' \
        '  and extension-ci-tools submodules, and the DuckDB source.' \
        ''
    fi
    cat <<'EOF'
This product includes PHP software, freely available from
<http://www.php.net/software/>

Each section names where its text comes from. Texts are pinned by SHA-256
in checksums/duckdb-<version>.sha256 of the metis repository (the Duck-UI
part in checksums/duck-ui-<version>.sha256), the Go licence in
versions.env; the texts of the Go modules come from the module cache that
built metis (go.sum pins the modules) or from notices/go/.

## Contents

| Component | Licence | Shipped in |
|---|---|---|
EOF
    while read -r file url rest; do
      IFS='|' read -r comp lic where <<<"$rest"
      echo "| $comp | $lic | $where |"
    done <<<"$5"
    echo "| Go standard library and runtime | BSD-3-Clause | metis |"
    while read -r path ver mdir; do
      [ -n "$path" ] || continue
      echo "| Go module $path $ver | see its text | metis |"
    done <<<"$go_lines"

    while read -r file url rest; do
      IFS='|' read -r comp lic where <<<"$rest"
      _notices_section "$comp" "$lic" "$where" "$url" "$dir/$file"
    done <<<"$5"
    _notices_section "Go standard library and runtime" BSD-3-Clause metis \
      "$(notices_go_license_url)" "$6"
    while read -r path ver mdir; do
      [ -n "$path" ] || continue
      texts="$(notices_go_texts "$path" "$ver" "$mdir")"
      while read -r t; do
        _notices_section "Go module $path $ver ($(basename "$t"))" "see the text" metis \
          "$(basename "$t") of the module, https://pkg.go.dev/$path@$ver?tab=licenses" "$t"
      done <<<"$texts"
    done <<<"$go_lines"
  } >"$out"
}

_notices_section() { # component licence where source file
  local text fence='```'
  if [[ "$4" == *'#L'[0-9]* ]]; then
    text="$(duckdb_line_range "$4" "$5")" || return 1
  else
    case "$5" in
      *.c | *.cpp) text="$(sed -n '1,/\*\//p' "$5")" ;;
      *README.md) text="$(awk '/^## /{on = ($0 == "## License")} on' "$5")" ;;
      *) text="$(cat "$5")" ;;
    esac
  fi
  # A line that opens or closes a fence (up to 3 spaces, then ``` or ~~~)
  # would end the outer fence early.
  if grep -Eq '^ {0,3}(`{3,}|~{3,})' <<<"$text"; then
    echo "$5 contains a Markdown code fence, which would break the notices file" >&2
    return 1
  fi
  printf '\n## %s\n\nLicence: %s. Shipped in: %s.\nSource: %s\n\n%stext\n%s\n%s\n' \
    "$1" "$2" "$3" "$4" "$fence" "$text" "$fence"
}
