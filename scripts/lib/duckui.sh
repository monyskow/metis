# Shared by scripts/build.sh and scripts/update-duckui-notices.sh: the
# licence texts of the third-party code inside the Duck-UI bundle, which
# build.sh appends to LICENSES/THIRD_PARTY_NOTICES.md.
# Source it after versions.env and scripts/lib/duckdb.sh (for sha256 and
# duckdb_checksum).
#
# notices/duck-ui/<version>.list names one text per line:
#   <file> <url>[!<member>] <component>|<licence>|<shipped in>
# A <member> is a file inside the .tgz (or .crate) at <url>. A <url> that
# ends in "#L<first>-L<last>" names a licence block in the middle of a
# source file; only those lines are printed (duckdb_line_range). The list is
# written by scripts/update-duckui-notices.sh from a rebuild of Duck-UI and
# the reviewed notices/duck-ui/manual.list; the texts are pinned by SHA-256
# under "notices/" in checksums/duck-ui-<version>.sha256. Duck-UI is pinned
# on its own, so these do not depend on DUCKDB_VERSION.
# shellcheck shell=bash

duckui_list_file() { # duckui-version
  echo "notices/duck-ui/$1.list"
}

duckui_checksum_file() { # duckui-version
  echo "checksums/duck-ui-$1.sha256"
}

# Prints the entries of a list file, without comments and blank lines.
duckui_list() { # list-file
  grep -vE '^[[:space:]]*(#|$)' "$1" | tr -d '\r'
}

_duckui_curl() { # url dest
  echo "fetch $1" >&2
  mkdir -p "$(dirname "$2")"
  # A stalled download (under 1 KB/s for 60 s) aborts with exit 28, which --retry retries.
  curl -fsSL --retry 3 --connect-timeout 30 --speed-limit 1024 --speed-time 60 -o "$2" "$1"
}

# The tarball of a <url>!<member> source, downloaded once per call into
# <dir>/.tgz.
_duckui_tgz() { # url dir
  local tgz="$2/.tgz/${1//[^A-Za-z0-9._-]/_}"
  if [ ! -s "$tgz" ]; then
    _duckui_curl "$1" "$tgz.part" || return 1
    mv "$tgz.part" "$tgz"
  fi
  echo "$tgz"
}

# Expands the "<prefix> <url>!* ..." lines the inventory step prints into
# one line per licence file at the top of the tarball, named
# <prefix>-<file name>, and leaves out the files named by "!drop <file>"
# lines. Fails when a tarball has no licence file or a !drop matches none.
duckui_expand() { # raw-list tmp-dir
  local file src rest url tgz member name drops seen="" failed=0 found
  drops="$(sed -n 's/^!drop //p' <<<"$1")"
  while read -r file src rest; do
    case "$file" in '' | '!'*) continue ;; esac
    url="${src%!\*}"
    if [ "$url" = "$src" ]; then
      echo "$file $src $rest"
      continue
    fi
    tgz="$(_duckui_tgz "$url" "$2")" || return 1
    found=0
    while IFS= read -r member; do
      name="$file-${member##*/}"
      found=1
      seen="$seen$name"$'\n'
      grep -qxF "$name" <<<"$drops" && continue
      echo "$name $url!$member $rest"
    done < <(tar -tzf "$tgz" | LC_ALL=C grep -iE '^[^/]+/(LICEN[CS]E|COPYING|NOTICE|COPYRIGHT|UNLICENSE)[^/]*$' | sort)
    if [ "$found" = 0 ]; then
      echo "$url has no licence file at its top: write an entry for it in notices/duck-ui/manual.list (and a !covered or !nested line)" >&2
      failed=1
    fi
  done <<<"$1"
  while IFS= read -r name; do
    [ -n "$name" ] || continue
    if ! grep -qxF "$name" <<<"$seen"; then
      echo "!drop $name matches no licence file" >&2
      failed=1
    fi
  done <<<"$drops"
  if [ -n "$(sort <<<"$seen" | uniq -d)" ]; then
    echo "two texts get the same file name: $(sort <<<"$seen" | uniq -d | tr '\n' ' ')" >&2
    failed=1
  fi
  [ "$failed" = 0 ]
}

# Downloads every text of <list> into <dir>/<file>. With <sums>, each must
# match its "notices/<file>" value there, and a cached text that matches
# is not downloaded again.
duckui_fetch_texts() { # list dir [sums]
  local file src rest url want="" got tgz
  mkdir -p "$2"
  while read -r file src rest; do
    [ -n "$file" ] || continue
    if [ -n "${3:-}" ]; then
      want="$(duckdb_checksum "$3" notices "$file")"
      if [ -z "$want" ]; then
        echo "no checksum for notices/$file in $3: run scripts/update-duckui-notices.sh" >&2
        return 1
      fi
      if [ -s "$2/$file" ] && [ "$(sha256 "$2/$file")" = "$want" ]; then
        continue
      fi
    fi
    url="${src%%!*}"
    if [ "$url" = "$src" ]; then
      _duckui_curl "$url" "$2/$file.part" || return 1
    else
      tgz="$(_duckui_tgz "$url" "$2")" || return 1
      if ! tar -xzOf "$tgz" "${src#*!}" >"$2/$file.part"; then
        echo "$url has no ${src#*!}" >&2
        return 1
      fi
    fi
    if [ -n "$want" ]; then
      got="$(sha256 "$2/$file.part")"
      if [ "$got" != "$want" ]; then
        echo "checksum mismatch for $src: got $got, want $want" >&2
        rm -f "$2/$file.part"
        return 1
      fi
    fi
    mv "$2/$file.part" "$2/$file"
  done <<<"$1"
  rm -rf "$2/.tgz"
}

# The part of a file that holds its licence: the lines a "#L<first>-L<last>"
# anchor at the end of its source names, the leading comment of a source
# file, the License section of a README, else the whole file.
_duckui_text() { # file source
  if [[ "$2" == *'#L'[0-9]* ]]; then
    duckdb_line_range "$2" "$1"
    return
  fi
  # awk reads the file itself: in a pipe, its early exit would fail the
  # writer under pipefail.
  case "$1" in
    *.c | *.cc | *.cpp | *.h | *.hpp | *.js)
      awk '
        { sub(/\r$/, "") }
        NR == 1 && /^[[:space:]]*\/\// { line = 1 }
        # A "//" header runs over blank lines and ends at code or "///" docs.
        line { if ($0 ~ /^[[:space:]]*(\/\/([^\/]|$)|\/\/\/\/|$)/) { print; next } else exit }
        { print } /\*\// { exit }' "$1" ;;
    *README*)
      awk '
        { sub(/\r$/, "") }
        /^#+[[:space:]]/ {
          lvl = index($0, " ") - 1
          if (on && lvl <= onlvl) on = 0
          if (!on && tolower($0) ~ /^#+[[:space:]]+licen[cs]e/) { on = 1; onlvl = lvl }
        }
        on' "$1" ;;
    *) tr -d '\r' <"$1" ;;
  esac
}

# Lines that are copyright notices: "Copyright (c) ...", "Copyright 2020 ...",
# "(c) 2020 ...", "Copyright © ...", also behind a comment marker ("*",
# "//", "#"). Other lines stay in the text.
DUCKUI_COPYRIGHT_RE='^[[:space:]]*([*#]|//)?[[:space:]]*(copyright|\(c\)|©)[[:space:]]*(\(c\)|©|[0-9]{4})'

# Prints the Duck-UI part of the notices file. Texts that are the same
# once their copyright lines are taken out (and spaces ignored) are printed
# once, with each component's own copyright lines above them.
duckui_notices_write() { # dir list
  # A subshell, so the trap removes the work folder however it ends.
  (
  local dir="$1" list="$2" work file src rest url comp lic where text key n i line fence='```'
  work="$(mktemp -d)"
  trap 'rm -rf "$work"' EXIT
  : >"$work/order"
  i=0
  while read -r file src rest; do
    [ -n "$file" ] || continue
    i=$((i + 1))
    _duckui_text "$dir/$file" "$src" >"$work/$i.text" || exit 1
    LC_ALL=C grep -iE "$DUCKUI_COPYRIGHT_RE" "$work/$i.text" |
      LC_ALL=C sed -E 's,^[[:space:]]*([*#]|//)?[[:space:]]*,,' >"$work/$i.copy" || true
    # The body without copyright lines and without leading or trailing
    # blank lines.
    LC_ALL=C grep -viE "$DUCKUI_COPYRIGHT_RE" "$work/$i.text" |
      awk 'NF { for (; blank > 0; blank--) print ""; print; seen = 1; next } seen { blank++ }' >"$work/$i.body" || true
    if LC_ALL=C grep -Eq '^ {0,3}(`{3,}|~{3,})' "$work/$i.text"; then
      echo "$dir/$file contains a Markdown code fence, which would break the notices file" >&2
      exit 1
    fi
    key="$(tr -s '[:space:]' ' ' <"$work/$i.body" | sed 's/^ //; s/ $//' | cksum | tr ' ' _)"
    if [ ! -f "$work/$key.members" ]; then
      echo "$key" >>"$work/order"
      cp "$work/$i.body" "$work/$key.body"
    fi
    echo "$i" >>"$work/$key.members"
    url="${src%%!*}"
    if [ "$url" = "$src" ]; then
      echo "$rest|$url" >"$work/$i.meta"
    else
      echo "$rest|${src#*!} in $url" >"$work/$i.meta"
    fi
  done <<<"$list"

  cat <<EOF

# Duck-UI web bundle

The Duck-UI $DUCKUI_VERSION bundle that metis embeds holds npm packages,
the DuckDB-Wasm engine (DuckDB and its third-party code, Apache Arrow
nanoarrow and RapidJSON, compiled with Emscripten) and WebLLM with its
tokenizer and grammar engines (compiled from C++ and Rust). This part
lists them and their licence texts.

How the list was made: Duck-UI was built from the source at its
$DUCKUI_VERSION tag with its lockfile, and the output was byte for byte the
release tarball metis ships. metis then changes two files of that bundle:
it removes the excel extension install from assets/engine-*.js and the
ducklake extension from the install list in assets/store-*.js, because the
metis CSP blocks both downloads. At run time metis also serves its own page
title, web app manifest and icons in place of the bundle's files. The
packages are the ones in the modules of that build. Packages that ship
prebuilt bundles (exceljs, maplibre-gl, web-llm, duckdb-wasm,
workbox-window) were opened through their sourcemaps and lockfiles (the
duckdb-wasm worker, whose sourcemap is not published, through its code and
legal comments); the compiled code through the C++ namespaces, Rust source
paths and version strings in the wasm files. The texts come from the npm or
crates.io tarball of each version, or from the source repository at the
named commit or tag.

Licence choices and limits:

- dompurify (MPL-2.0 OR Apache-2.0) is used under Apache-2.0, jszip (MIT OR
  GPL-3.0-or-later) under MIT, @maplibre/mlt and the Rust crates that offer
  MIT under MIT, and Mbed TLS (Apache-2.0 OR GPL-2.0-or-later) under
  Apache-2.0.
- exceljs 4.4.0 has no lockfile, so the versions of the packages inside its
  bundle are not known. Each of their texts comes from the newest version
  in the declared range published before exceljs 4.4.0, as its row says.
- The tokenizer wasm of @mlc-ai/web-tokenizers links Rust crates that
  cannot be fully listed: the wasm names only the crates with code that can
  panic, and tokenizers-cpp has no Cargo.lock. The crates listed below are
  the ones the wasm names, plus onig_sys and Oniguruma, which onig needs;
  other crates it links may be missing.
- The RapidJSON licence file also holds the JSON License, which covers only
  its bin/jsonchecker; that code is not compiled into duckdb-wasm, so the
  JSON License does not apply to the shipped code.
- Not covered by a text: Duck-UI's own code and files (LICENSES/duck-ui-LICENSE.md)
  and fonts (their own files in LICENSES/); Emscripten's allocator dlmalloc,
  if linked, is in the public domain.
- Not shipped, so not listed: what the bundle loads over the network at run
  time (DuckDB extensions for the in-browser engine, WebLLM models and their
  model libraries, map tiles, and Pyodide, which metis turns off).

The texts are pinned by SHA-256 in checksums/duck-ui-$DUCKUI_VERSION.sha256
of the metis repository, the list is notices/duck-ui/$DUCKUI_VERSION.list.

## Duck-UI contents

| Component | Licence | Shipped in |
|---|---|---|
EOF
  while read -r file src rest; do
    [ -n "$file" ] || continue
    IFS='|' read -r comp lic where <<<"$rest"
    echo "| $comp | $lic | $where |"
  done <<<"$list" | awk '!seen[$0]++'

  n=0
  while read -r key; do
    n=$((n + 1))
    printf '\n## Duck-UI text %s\n\nUsed by these components, each with the copyright lines of its copy:\n\n' "$n"
    while read -r i; do
      IFS='|' read -r comp lic where text <"$work/$i.meta"
      printf -- '- %s (%s). Source: %s\n' "$comp" "$lic" "$text"
      while IFS= read -r line; do
        printf '  - %s\n' "$line"
      done <"$work/$i.copy"
    done <"$work/$key.members"
    if [ -s "$work/$key.body" ]; then
      printf '\n%stext\n' "$fence"
      cat "$work/$key.body"
      printf '%s\n' "$fence"
    else
      printf '\nThis text has only the copyright lines above.\n'
    fi
  done <"$work/order"
  )
}

# Replaces the one occurrence of <old> in the files under <dist> that match
# <glob> with <new>, as plain text on one line (<old> holds no newline).
# Fails when <old> occurs zero times or more than once over all those
# files: a Duck-UI release that changed the code must stop the build, not
# ship it unpatched. awk does the work because bash pattern expansions take
# seconds on a minified bundle; ENVIRON passes the texts without the
# backslash processing of awk -v.
duckui_replace_once() { # dist glob old new
  local dist="$1" glob="$2" old="$3" new="$4" file count found=0 target="" final_newline=""
  if [ -z "$old" ] || [[ "$old" == *$'\n'* ]]; then
    echo "duckui_replace_once: the text to replace must be one non-empty line" >&2
    return 1
  fi
  # The glob must expand, so it is unquoted.
  # shellcheck disable=SC2206
  local files=("$dist"/$glob)
  for file in "${files[@]}"; do
    [ -f "$file" ] || continue
    count="$(OLD="$old" awk '
      {
        rest = $0
        while ((at = index(rest, ENVIRON["OLD"])) > 0) {
          n++
          rest = substr(rest, at + length(ENVIRON["OLD"]))
        }
      }
      END { print n + 0 }' "$file")" || return 1
    [ "$count" = 0 ] && continue
    found=$((found + count))
    target="$file"
  done
  if [ "$found" != 1 ]; then
    echo "Duck-UI bundle changed: want exactly one '$old' in $dist/$glob, found $found." >&2
    echo "Review the new Duck-UI code and update duckui_skip_wasm_extension_installs in scripts/lib/duckui.sh." >&2
    return 1
  fi
  # awk ends every line it prints with a newline; the last line gets one
  # only when the file had one, so nothing but <old> changes.
  [ -n "$(tail -c1 "$target")" ] || final_newline=1
  OLD="$old" NEW="$new" FINAL_NEWLINE="$final_newline" awk '
    NR > 1 { printf "\n" }
    {
      line = $0
      at = index(line, ENVIRON["OLD"])
      if (at > 0) line = substr(line, 1, at - 1) ENVIRON["NEW"] substr(line, at + length(ENVIRON["OLD"]))
      printf "%s", line
    }
    END { if (ENVIRON["FINAL_NEWLINE"] != "") printf "\n" }' "$target" >"$target.part" || return 1
  mv "$target.part" "$target"
}

# Stops the in-browser DuckDB-WASM engine from installing the excel and
# ducklake extensions at start. Both are fetched from extensions.duckdb.org,
# which the metis CSP blocks, so the install always fails: excel only logs a
# warning, ducklake also shows the "Some extensions failed to load" toast on
# every page load. Neither extension works offline anyway. parquet stays in
# the list because it is built into duckdb-wasm and fetches nothing.
# The backticks are JavaScript template literals, not shell expansions.
# shellcheck disable=SC2016
duckui_skip_wasm_extension_installs() { # dist
  duckui_replace_once "$1" 'assets/engine-*.js' \
    'try{await t.query(`INSTALL excel`),await t.query(`LOAD excel`)}catch(e){console.warn(`[DuckDB] Failed to install/load excel extension:`,e)}' \
    '' || return 1
  duckui_replace_once "$1" 'assets/store-*.js' \
    'for(let e of[`parquet`,`ducklake`])try{' \
    'for(let e of[`parquet`])try{' || return 1
}
