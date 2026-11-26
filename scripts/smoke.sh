#!/usr/bin/env bash
# Smoke test an unzipped metis distribution the way a user on a fresh,
# offline machine would run it. The caller cuts the network first (see the
# smoke job in .github/workflows/release.yml); this script checks that the
# cut holds, then runs doctor, a run of the example workspace, and serve:
# in memory, then with -db on a metis.duckdb in SQLite format.
#
# Usage: scripts/smoke.sh DIST EXAMPLE WORKDIR
#   DIST     the unzipped metis-<version>-<platform> folder
#   EXAMPLE  an example workspace to copy, e.g. examples/shop
#   WORKDIR  an empty folder for the fresh home, temp and workspace
#
# HOME (and USERPROFILE, APPDATA, LOCALAPPDATA on Windows) and the temp
# folder point into WORKDIR, so no ~/.duckdb cache or other user state can
# hide a file the distribution lacks. Needs bash, curl and Node 18+ (for
# scripts/smoke-serve.mjs), no Go and no build.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
dist="$(cd "$1" && pwd)"
example="$2"
work="$3"

fail() { echo "::error::$*"; exit 1; }

case "$(uname -s)" in
  MINGW* | MSYS* | CYGWIN*) windows=1; exe=.exe ;;
  *) windows=""; exe="" ;;
esac
# A path native Windows programs accept; the same path elsewhere.
native() { if [ -n "$windows" ]; then cygpath -w "$1"; else echo "$1"; fi; }

mkdir -p "$work/home" "$work/tmp" "$work/probe"
HOME="$(native "$work/home")"
TMPDIR="$(native "$work/tmp")"
export HOME TMPDIR
if [ -n "$windows" ]; then
  mkdir -p "$work/home/AppData/Roaming" "$work/home/AppData/Local"
  USERPROFILE="$HOME"
  APPDATA="$(native "$work/home/AppData/Roaming")"
  LOCALAPPDATA="$(native "$work/home/AppData/Local")"
  TEMP="$TMPDIR"
  TMP="$TMPDIR"
  export USERPROFILE APPDATA LOCALAPPDATA TEMP TMP
fi
metis="$dist/metis$exe"
duckdb="$dist/bin/duckdb$exe"

echo "== network is off"
# The bundled DuckDB tries to fetch an extension metis does not ship. Its
# own HTTP client must fail to connect; any other outcome (a download, an
# HTTP error from a server) means a path out. The extension directory is a
# throwaway one, so a download could not leak into the checks below.
rc=0
out="$(DUCKDB_AGENT_MODE=0 "$duckdb" -c "SET extension_directories = ['$(native "$work/probe")']; INSTALL httpfs;" 2>&1)" || rc=$?
echo "$out"
if [ "$rc" = 0 ] || ! grep -q 'Could not establish connection' <<<"$out"; then
  fail "duckdb reached the network (exit $rc), want a failed connection"
fi
# On Linux and macOS the whole process tree is cut off, so curl must fail
# too. 6: cannot resolve, 7: cannot connect. Anything else (a timeout, a TLS
# error) could mean a path out. On Windows only the metis programs are
# blocked, not curl.
if [ -z "$windows" ]; then
  rc=0
  curl -sS --max-time 5 -o /dev/null https://extensions.duckdb.org/ || rc=$?
  case "$rc" in 6 | 7) ;; *) fail "curl exit $rc, want 6 or 7" ;; esac
fi

echo "== read-only tool folder"
# DuckDB must only read the extensions and the trust files (#58). They stay
# read-only for the rest of the test, and must be unchanged at the end.
if command -v sha256sum >/dev/null 2>&1; then sum=(sha256sum); else sum=(shasum -a 256); fi
tree_sums() { find "$dist/extensions" "$dist/extension_repositories" -type f -exec "${sum[@]}" {} +; }
tree_sums | sort >"$work/tool-before.txt"
chmod -R a-w "$dist/extensions" "$dist/extension_repositories"
trap 'chmod -R u+w "$dist/extensions" "$dist/extension_repositories"' EXIT

echo "== metis doctor"
ws="$work/shop"
cp -R "$example" "$ws"
"$metis" doctor -w "$(native "$ws")" | tee "$work/doctor.txt"
# The zip is named after the platform it holds; a trial build
# (DUCKDB_VERSION override) adds -duckdb<version>.
name="${dist##*/}"
name="${name%-duckdbv*}"
"$here/check-doctor.sh" "$work/doctor.txt" "${name##*-}"

echo "== metis run"
(cd "$ws" && "$metis" run)
for f in data/raw/customers.parquet data/raw/orders.parquet \
  data/stage/orders.parquet data/mart/sales_by_segment_month.parquet; do
  [ -s "$ws/$f" ] || fail "metis run left no $f"
done

echo "== metis serve"
# The same serve helpers as the offline UI check. It always stops serve and
# prints its output. Without -db, serve writes nothing into the workspace;
# its temp folder is under TMPDIR and goes when it stops.
temp_dirs() { find "$work/tmp" -maxdepth 1 -name 'metis-serve-*' | sort; }
before="$(cd "$ws" && find . | sort)"
node "$here/smoke-serve.mjs" "$(native "$dist")" "$(native "$ws")"
# smoke-serve.mjs itself writes its tampered extension to tmp/tampered.
after="$(cd "$ws" && find . | grep -v '^\./tmp/tampered' | sort)"
[ "$before" = "$after" ] || fail "serve without -db changed the workspace: $(diff <(echo "$before") <(echo "$after") || true)"
# On Windows smoke-serve.mjs kills serve (taskkill /T /F), so its temp
# folder stays, as after any crash: the next serve must remove it. Elsewhere
# serve stopped on SIGTERM and removed it itself.
killed="$(temp_dirs)"
if [ -n "$windows" ]; then
  [ "$(printf '%s\n' "$killed" | grep -c .)" -le 1 ] || fail "more than one temp folder after one serve: $killed"
else
  [ -z "$killed" ] || fail "serve left its temp folder after SIGTERM: $killed"
fi
# A folder left by a serve that crashed: its lock file holds a pid, but no
# process holds the lock. The next serve must remove it.
mkdir -m 700 "$work/tmp/metis-serve-crashed"
echo 1 >"$work/tmp/metis-serve-crashed/metis.lock"
echo spill >"$work/tmp/metis-serve-crashed/duckdb_temp_storage-0.tmp"

echo "== metis serve -db on a SQLite-format metis.duckdb"
# Opening such a file makes DuckDB load sqlite_scanner. It must come from
# the distribution, after the offline settings, not from ~/.duckdb or the
# network (#65). The file is made with the bundled sqlite_scanner.
sqlite_ws="$work/shop-sqlite"
cp -R "$ws" "$sqlite_ws"
rm -f "$sqlite_ws/metis.duckdb" "$sqlite_ws/metis.duckdb.wal"
(cd "$sqlite_ws" && DUCKDB_AGENT_MODE=0 "$duckdb" -bail -batch <<SQL
SET extension_directories = ['$(native "$dist/extensions")'];
SET autoinstall_known_extensions = false;
ATTACH 'metis.duckdb' AS m (TYPE sqlite);
CREATE TABLE m.note AS SELECT 'sqlite' AS kind;
SQL
)
head -c 15 "$sqlite_ws/metis.duckdb" | grep -q '^SQLite format 3' || fail "metis.duckdb is not a SQLite file"
node "$here/smoke-serve.mjs" "$(native "$dist")" "$(native "$sqlite_ws")" -db "$(native "$sqlite_ws/metis.duckdb")"
for d in $killed "$work/tmp/metis-serve-crashed"; do
  [ ! -e "$d" ] || fail "the next serve did not remove the stale temp folder $d"
done
left="$(temp_dirs)"
if [ -n "$windows" ]; then
  [ "$(printf '%s\n' "$left" | grep -c .)" -le 1 ] || fail "temp folders pile up: $left"
else
  [ -z "$left" ] || fail "serve left its temp folder after SIGTERM: $left"
fi

# Everything metis needs is in the distribution and the workspace. DuckDB's
# cache folder counts even when empty: a failed download leaves its folders.
left="$(find "$work/home" -type f)"
[ -z "$left" ] || fail "files written to the home folder: $left"
[ ! -e "$work/home/.duckdb" ] || fail "DuckDB wrote to the home folder: $(find "$work/home/.duckdb")"
tree_sums | sort >"$work/tool-after.txt"
diff "$work/tool-before.txt" "$work/tool-after.txt" || fail "the tool's extensions or trust files changed"

echo "smoke test passed"
