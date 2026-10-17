# metis

A portable, offline SQL workbench and ETL runner built on the DuckDB CLI.
Scripts are plain DuckDB SQL, the hand-off format is Parquet, and the whole
tool is one folder you unzip. See [docs/vision.md](docs/vision.md),
[docs/architecture.md](docs/architecture.md) and [docs/plan.md](docs/plan.md).

Status: M2. `metis init`, `metis run`, `metis serve` and `metis doctor`
work.

## Build

Needs Go, bash, curl and unzip (on Windows: Git Bash). Downloads are cached in `build/cache`.

```sh
scripts/build.sh            # host platform
scripts/build.sh linux_amd64
```

The result is `dist/metis-<version>-<platform>/`:

```
metis
bin/duckdb
extensions/<duckdb version>/<platform>/*.duckdb_extension
```

Pinned versions live in [versions.env](versions.env).

## Releases

[.github/workflows/release.yml](.github/workflows/release.yml) builds
linux_amd64, linux_arm64, osx_arm64 and windows_amd64, each on its own
runner. Every job runs `metis doctor`, `metis run` on examples/shop, the
tests against the real DuckDB and the offline UI check, then zips the
folder. A tag `v*` publishes the zips and `SHA256SUMS` as a draft
[GitHub release](https://github.com/monyskow/metis/releases); pull
requests keep them as workflow artifacts.

Download `metis-<version>-<platform>.zip` and `SHA256SUMS`, then check
and unzip. Linux and macOS:

```sh
sha256sum -c --ignore-missing SHA256SUMS    # macOS: shasum -a 256 -c --ignore-missing SHA256SUMS
unzip metis-<version>-<platform>.zip
```

Windows (PowerShell): compare the hash with the line in `SHA256SUMS`,
then extract:

```powershell
Get-FileHash -Algorithm SHA256 metis-<version>-windows_amd64.zip
Expand-Archive metis-<version>-windows_amd64.zip .    # or: tar -xf metis-<version>-windows_amd64.zip
```

### macOS and Windows block the download

`metis` is not signed with a developer certificate and not notarized.
The OS marks files downloaded by a browser, and may refuse to start
`metis`. The bundled `bin/duckdb` and extensions may be blocked as well.
Check the checksum first, then clear the mark on the folder you actually
extracted. Its path may differ from the examples below (for example
`~/Downloads/...`, or a ` 2` suffix if you downloaded it twice).

macOS: needed if you extracted the zip in Finder or Safari did it for you
(terminal `unzip` does not copy the mark), or if a dialog says `metis`
"cannot be opened" or "could not be verified". Type the start of the
command, then drag the folder into Terminal to fill in its path:

```sh
xattr -dr com.apple.quarantine metis-<version>-osx_arm64
```

Windows: in PowerShell, unblock every file in the extracted folder,
including `bin\duckdb.exe` and the extensions:

```powershell
Get-ChildItem -Recurse -File metis-<version>-windows_amd64 | Unblock-File
```

If you start `metis.exe` by double-clicking it in Explorer and SmartScreen
shows "Windows protected your PC", click **More info**, then
**Run anyway**. With Smart App Control on, Windows may block unsigned
files with no such button.

## Use

```sh
metis init my-workspace
cd my-workspace
metis doctor
metis run                       # all stages
metis run -stage-filter 10,20   # some stages
metis run scripts/10_a.sql      # one script
metis run -env prod             # sources.prod.sql instead of sources.sql
```

Each run writes `logs/run-<timestamp>.log` and `logs/run-<timestamp>.json`.
Exit codes of `metis run`: 0 ok, 1 a script failed or the run could not
start (engine missing, `logs/` or `data/` not writable), 2 bad arguments
(not a workspace, unknown script, missing sources file), 130 cancelled.

[examples/shop](examples/shop) is a four-stage workspace over SQLite and
Parquet that runs without network.

## SQL in the browser

```sh
metis serve                     # workspace in the current folder
metis serve -w my-workspace -env prod -port 8080 -no-open
```

`metis serve` runs `sources.sql` in one DuckDB process, serves
[Duck-UI](https://github.com/caioricciuti/duck-ui) on `127.0.0.1` and opens
the browser. Everything is offline: the UI is inside the `metis` binary.

- CTRL+C (or SIGTERM) stops the UI and DuckDB. A second CTRL+C exits at once.
- A query cannot be cancelled from the UI. Type `r` and Enter in the
  terminal to restart DuckDB: the running query ends, `sources.sql` runs
  again, temp tables and `SET` settings are lost.
- If DuckDB dies, the UI shows an error until you restart it with `r`.
  Without a terminal (a service, `nohup`), `metis serve` exits with 1.
- `-port` picks the UI port; without it metis takes a free one. DuckDB's own
  port is internal.

### On a server: SSH tunnel

`metis serve` listens on `127.0.0.1` only and has no flag to change that:
DuckDB behind it can read every file and attached database the user can,
so it must not be reachable from the network. To use it on a server,
forward a local port over SSH:

```sh
ssh -L 8080:127.0.0.1:8080 server    # then, on the server:
metis serve -w my-workspace -no-open -port 8080
```

Open <http://127.0.0.1:8080> on your machine. The local port may differ
from the server's (`-L 9000:127.0.0.1:8080` and http://127.0.0.1:9000):
the UI takes its address from the browser's request.

## Development

`metis` finds DuckDB next to its own binary. During development point it at
an assembled folder:

```sh
METIS_HOME=dist/metis-dev-osx_arm64 go run ./cmd/metis doctor
go test ./...
```

### Offline UI check

`scripts/check-offline-ui.mjs` proves the UI makes no outbound request. It
runs `metis serve -no-open` from a built folder on a fresh workspace, opens
the UI in headless Chrome behind a proxy that refuses everything, creates a
profile, runs a query through `/api/`, then stops serve with SIGTERM and
expects exit code 0 (on Windows it kills the process tree instead and
does not check the exit). It fails on any request or resource hint to a
host other than 127.0.0.1, localhost or [::1], and on any CSP violation.
Needs Node 22+ and Chrome or Chromium; no npm packages. CI runs it on
linux_amd64, and the release workflow on all four platforms. Exit codes: 0 ok, 1 check failed, 2 setup error.

```sh
scripts/build.sh
node scripts/check-offline-ui.mjs                # newest dist/metis-*-<host>
node scripts/check-offline-ui.mjs -dist dist/metis-dev-osx_arm64 -chrome /path/to/chrome
node scripts/check-offline-ui.mjs -inject fetch:https://example.com/   # must fail
```

`-inject` (repeatable) tests the check itself: `fetch:URL`, `tab:URL`,
`preconnect:URL`, `script:URL`, `inline` or `eval`.

Allowed, and listed in the output: the in-browser engine's fetch of the
`excel`, `ducklake` and (not every run) `autocomplete` WASM extensions
from `extensions.duckdb.org` (CSP blocks it), one CSP eval report from `assets/store-*.js` (zod probing
`Function("")`), and Chrome's own background traffic to a fixed list of
Google hosts (see `CHROME_BACKGROUND` in the script), which the proxy
refuses. `fonts.googleapis.com` and the like are not on the list, and a
page request to any Google host still fails the check.
