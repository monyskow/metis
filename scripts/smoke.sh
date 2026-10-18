#!/usr/bin/env bash
# Smoke test an unzipped metis distribution the way a user on a fresh,
# offline machine would run it. The caller cuts the network first (see the
# smoke job in .github/workflows/release.yml); this script checks that the
# cut holds, then runs doctor, a run of the example workspace, and serve.
#
# Usage: scripts/smoke.sh DIST EXAMPLE WORKDIR
#   DIST     the unzipped metis-<version>-<platform> folder
#   EXAMPLE  an example workspace to copy, e.g. examples/shop
#   WORKDIR  an empty folder for the fresh home, temp and workspace
#
# HOME (and USERPROFILE, APPDATA, LOCALAPPDATA on Windows) and the temp
# folder point into WORKDIR, so no ~/.duckdb cache or other user state can
# hide a file the distribution lacks.
set -euo pipefail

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
out="$("$duckdb" -c "SET extension_directory = '$(native "$work/probe")'; INSTALL httpfs;" 2>&1)" || rc=$?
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

echo "== metis doctor"
ws="$work/shop"
cp -R "$example" "$ws"
"$metis" doctor -w "$(native "$ws")"

echo "== metis run"
(cd "$ws" && "$metis" run)
for f in data/raw/customers.parquet data/raw/orders.parquet \
  data/stage/orders.parquet data/mart/sales_by_segment_month.parquet; do
  [ -s "$ws/$f" ] || fail "metis run left no $f"
done

echo "== metis serve"
log="$work/serve.log"
"$metis" serve -w "$(native "$ws")" -no-open >"$log" 2>&1 &
pid=$!
url=""
for _ in $(seq 120); do # 60 s
  url="$(tr -d '\r' <"$log" | sed -nE 's|^ui +(http://127\.0\.0\.1:[0-9]+/)$|\1|p')"
  [ -n "$url" ] && break
  kill -0 "$pid" 2>/dev/null || { cat "$log"; fail "metis serve exited before it printed its URL"; }
  sleep 0.5
done
[ -n "$url" ] || { cat "$log"; fail "metis serve printed no URL within 60 s"; }
echo "serve is at $url"

stopped=""
stop() { # ends serve and waits for it; sets stopped to its exit code
  if [ -n "$windows" ]; then
    # No SIGTERM on Windows: kill the tree, metis and duckdb (see #37).
    taskkill //T //F //PID "$(cat "/proc/$pid/winpid")" >/dev/null
  else
    kill -TERM "$pid"
  fi
  stopped=0
  wait "$pid" || stopped=$?
}

page="$(curl -fsS --max-time 10 "$url")" || { stop; cat "$log"; fail "GET / failed"; }
grep -qi '<html' <<<"$page" || { stop; fail "GET / is not the UI page"; }
# A query through the HTTP API the UI uses, on the source sources.sql
# attaches, so the engine and the workspace are both in the answer.
key="$(tr -d '\r\n' <"$ws/tmp/ui.key")"
answer="$(curl -fsS --max-time 30 -H "X-API-Key: $key" -H 'format: JSONCompact' \
  --data-binary 'SELECT count(*) AS n FROM shop.orders' "${url}api/")" ||
  { stop; cat "$log"; fail "query through the HTTP API failed"; }
echo "query: $answer"
grep -q '"data":\[\[[1-9][0-9]*\]\]' <<<"$answer" ||
  { stop; fail "query answer is not a row count: $answer"; }

stop
cat "$log"
if [ -z "$windows" ] && [ "$stopped" != 0 ]; then
  fail "metis serve exited with $stopped after SIGTERM, want 0"
fi
if curl -s --max-time 5 -o /dev/null "$url"; then
  fail "metis serve still answers after it was stopped"
fi
# Everything metis needs is in the distribution and the workspace.
left="$(find "$work/home" -type f)"
[ -z "$left" ] || fail "files written to the home folder: $left"

echo "smoke test passed"
