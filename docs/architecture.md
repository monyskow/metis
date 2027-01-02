# Metis: architecture

Status: design, pre-implementation. See [plan.md](plan.md) for milestones.

## Overview

```
browser (127.0.0.1:<ui-port>)
   │ Duck-UI, static bundle served by metis
   │ queries go to the httpserver API with X-API-Key
   ▼
duckdb CLI process  ───  LOAD httpserver FROM query_farm; httpserve_start('127.0.0.1', <api-port>, '<token>')
   │ -init sources.sql: LOAD mssql/sqlite/...; ATTACH ...
   └─ reads data/**/*.parquet, csv, xlsx; writes with COPY TO

metis serve  = start both of the above, open browser, stop both on exit
               (also plain "metis"; in-memory database unless -db <file>)
metis run    = one duckdb process per script, log to stdout and logs/, exit code
```

The Go binary does very little on purpose: process supervision, a static
file server, workspace conventions and logging. All data work is DuckDB.

## Components

| Component | Role | Notes |
|---|---|---|
| `metis` | CLI and supervisor, Go, static binary | Embeds the Duck-UI bundle with `embed` |
| `bin/duckdb` | The engine | Pinned exact version, DuckDB 2.0.x (v2.0.1, #58) |
| `extensions/` | Offline extension store | Layout `v<ver>/<platform>/<name>.duckdb_extension` |
| Duck-UI | Web UI | MIT, pinned release `dist` tarball (version and SHA-256 in `versions.env`), embedded |
| `httpserver` extension | HTTP API for the UI | Query.Farm repository build (the community repository has only a stub for 2.x), MIT, repo Query-farm/httpserver; links OpenSSL statically |
| `mssql` extension | SQL Server over native TDS | Community extension, v0.3.x, hugr-lab |
| workspace | User's scripts and data | Plain folder, see below |
| `metis-automation` | Optional second program, Go; starts `metis run` at planned times, for one or more workspaces | Not in the release zip yet, see [metis-automation](#metis-automation) |

## Distribution layout

```
metis-<version>-<os>-<arch>/
  metis(.exe)          # metis.exe has the metis mark as its icon, see below
  bin/duckdb(.exe)
  extensions/v2.0.x/<platform>/
    mssql.duckdb_extension
    mssql.duckdb_extension.info          # generated, see Offline extension loading
    repositories/query_farm/
      httpserver.duckdb_extension
      httpserver.duckdb_extension.info
    sqlite_scanner.duckdb_extension
    postgres_scanner.duckdb_extension
    mysql_scanner.duckdb_extension
    excel.duckdb_extension
  extension_repositories/
    query_farm.duckdb_extension.repo.json   # trust file: Query.Farm's two public keys
  README.md            # short user guide, source package/README.md; build.sh fails without it
  LICENSE              # metis, MIT
  LICENSES/            # DuckDB, Mbed TLS, OpenSSL, httpserver, Duck-UI, fonts, THIRD_PARTY_NOTICES.md, sources/ (mysql_scanner LGPL source)
```

The tool folder is read-only at runtime. Nothing is written into it.

`metis.exe` shows the metis mark in Explorer and the taskbar (#154). For a
Windows build `scripts/build.sh` runs `tools/winres syso`, which renders the
mark with `uiserver.RenderMark` (the favicon's look: the mark on white, at
16, 24, 32, 48, 64 and 256 px) from the embedded `static/metis-mark.svg`,
and `internal/winres` writes it as a COFF object with RT_ICON and
RT_GROUP_ICON resources (32-bit bitmaps below 256 px, PNG at 256 px) to
`cmd/metis/rsrc_windows_<arch>.syso`. The Go linker links that file for
that GOARCH only; build.sh removes it after the build, so it is never
committed and cannot drift from the SVG. `tools/winres check` then reads
the icon back from the PE resource directory and fails the build when it
is missing. No image or resource tool is needed. Linux and macOS builds do
not run either step. A plain `go build` for Windows has no icon.

## Workspace layout

Any folder is a workspace; every entry below is optional. `metis init`
creates `sources.sql`, an example script and `.gitignore`, but nothing
needs it: `metis` alone serves the current folder.

```
<workspace>/
  sources.sql            # optional: LOAD + ATTACH statements, the "connections"
  sources.<env>.sql      # optional per-environment variants, picked with -env
  scripts/
    10_extract_erp.sql   # numeric prefix = stage
    10_extract_crm.sql   # same stage = may run in parallel
    20_stage_orders.sql
    30_mart_sales.sql
  data/
    raw/  stage/  mart/  # convention only, not enforced
  logs/
    run-<timestamp>.log
    run-<timestamp>.json
  tmp/                   # metis run only: DuckDB spill files
  metis.duckdb           # optional cache, opened by metis serve -db metis.duckdb; safe to delete
  secrets.json           # optional: passwords stored by metis secret, see Secrets
  extensions/            # optional: extensions from metis ext add or copied by hand, v<duckdb version>/<platform>/
  .gitignore             # data/, logs/, tmp/, sources*.sql, secrets.json*, *.duckdb
```

Rules:
- All paths in scripts are relative to the workspace root. metis sets the
  working directory of every duckdb process to the workspace.
- Forward slashes everywhere. DuckDB accepts them on Windows.
- `sources.sql` is executed first in every process, before the script,
  when the workspace has one. Without it there are no connections, which
  is fine for scripts over files. Two cases stay errors (exit 2): `-env
  <name>` without `sources.<name>.sql`, and a folder that has only
  `sources.<name>.sql` files and no `-env` (a deployed workspace run
  without its connections is likely a mistake). The report's `sources`
  is then `""` and the log line says `sources none`.
- Scripts are plain DuckDB SQL plus CLI dot commands (`.read`, `.print`).
- `metis run` creates `data/raw`, `data/stage`, `data/mart`, `logs/` and
  `tmp/` when missing, because `COPY TO` does not create folders. Any other
  subfolder of `data/` must exist before a script writes to it.

## `metis run`

```
metis run [paths...] [-w <workspace>] [-env <name>] [-parallel N] [-stage-filter 10,20]
```

Per script:

```
duckdb -bail -batch -init <null device>      # cwd = workspace, in-memory db
```

with stdin:

```
SET extension_directories = ['<tool>/extensions']; ...   -- offline settings, see below
.print metis: hide begin sources.sql      -- each marker on stdout, then on stderr:
.output stderr                            -- (.output stderr / .print / .output)
.print metis: hide begin sources.sql
.output
.read 'sources.sql'
.output
.print metis: hide end                    -- the same, on both streams
...
.timer on
.echo on
.read 'scripts/10_extract_erp.sql'
```

- `-init` points at the null device so `~/.duckdbrc` is never read. It
  cannot be `sources.sql`: the init file runs before stdin, so `LOAD mssql`
  would run before `extension_directories` is set.
- `sources.sql` is read before `.echo on`, so connection strings and
  passwords never reach the log. The script itself is echoed, so the DuckDB
  output is the reload log: each statement, its timing, and the first error.
- DuckDB still quotes a failing line of `sources.sql` in its error. The
  `metis: hide` markers around its `.read` (package `internal/redact`) make
  metis hide that while the file runs: `LINE n: ...` and the caret line
  under it become `LINE n: <sources.sql text hidden>`, and the file's
  quoted strings (`'...'`, `E'...'` raw and unescaped, `$tag$...$tag$`,
  `"..."`; 4 bytes or longer; comments skipped) become `<hidden>`, a
  one-word string only as a whole word. Each engine start reads the file
  again for them. The markers never
  reach the log. Each marker is printed on stdout and on stderr, so each
  stream knows where the file starts and ends on its own (`metis serve`
  reads them through separate pipes; `metis run` gives the engine one pipe
  for both). With `-bail` a failing file ends the engine before the end
  marker, so everything after the error stays filtered. `.output` before
  and after the end marker puts output back on stdout, so a `sources.sql`
  that leaves `.output` or `.once` on a file can neither swallow the
  marker nor keep the setting.
  Not hidden: an unquoted value or a short string that DuckDB repeats in
  its message, and output `sources.sql` makes on purpose.
- `-bail` stops on first error, also inside `.read`. Exit code of duckdb
  becomes the script's status.
- Every script runs in its own in-memory database. `metis.duckdb` is not
  opened: parallel processes cannot share one database file for writing.
  A script that needs it can `ATTACH` it.
- stdout and stderr share one pipe and stream to the terminal and to
  `logs/run-<ts>.log`, each line prefixed with `[<script name>]`. Lines
  from parallel scripts never mix inside a line. DuckDB buffers stdout when
  it is not a terminal, so an error message can appear a few lines before
  the echo of the statement that caused it.
- Before and after each stage, metis snapshots `data/` (path, size,
  mtime). The snapshot after one stage is the snapshot before the next, so
  `data/` is walked once per stage boundary. Files written within a few
  seconds of a snapshot also get a SHA-256 of their content: a same-size
  rewrite inside one mtime tick (FAT, some network shares) would otherwise
  look unchanged. Older files are never read. A share whose clock runs
  behind the local clock by more than that window can still hide such a
  rewrite. The diff is recorded per stage, not per script, because scripts
  inside a stage run at the same time. `logs/run-<ts>.json` holds tool
  version, DuckDB version, platform, sources file, and per stage and script:
  status, start, end, exit code, and the data changes. This is the lineage
  record. Its format is in [Stable interface](#stable-interface).
- Parquet metadata: after a stage ends `ok`, metis writes key-value
  metadata into each `.parquet` file of the stage's `data/` diff (created
  or modified): `metis.query`, `metis.version`, `metis.duckdb_version`,
  `metis.written_at` (UTC, RFC 3339). `metis.query` is the text of every
  script of the stage, each under `-- script: <path>`, because the diff is
  per stage and metis does not parse SQL. The text goes through
  `redact.Hider.Text`: the string literals of the sources file and the
  secret values become `<hidden>` anywhere in it, stricter than the log,
  which hides literals only between the markers. The sources file is read
  when the stage starts and again when tagging, and the literals of both
  reads are hidden, since a script may rewrite it. Package
  `internal/parquetkv` rewrites only the footer (Thrift compact
  `FileMetaData`) in place: every field but `key_value_metadata` (5) is
  copied byte for byte, existing keys stay, `metis.*` keys are replaced.
  Data pages are not read, so the cost does not depend on the file size.
  When the new footer is longer, the file is first extended with zeros,
  so a full disk fails before the old footer is touched. A failed write
  puts the old footer back; if that fails too (`parquetkv.ErrDamaged`)
  the stage becomes `failed`. A crash or kill during the write can still
  leave the file without a valid footer; writing a copy and renaming it
  would read and write the whole file. Once the run is cancelled, no
  further file is tagged.
  Encrypted footers (`PARE`) are left alone. The tagged files' size, mtime
  and racy hash are updated in the stage's snapshot and its
  `data_changes`, so the next stage does not report the rewrite. A file
  that cannot be tagged is logged; the stage stays `ok` unless the file
  may be damaged (above).
- Ordering: scripts are grouped by numeric prefix. Stages run in order.
  Scripts inside a stage run concurrently, up to `--parallel` (default:
  number of CPUs, capped at 4). After a failure no new script starts;
  running ones finish; the rest of the run is reported as skipped.
- Cancellation: SIGINT/CTRL+C or SIGTERM kills all child processes. What
  that leaves behind, and how Windows differs: [Shutdown on
  Windows](#shutdown-on-windows).
- Exit codes: see [Stable interface](#stable-interface).
- Progress (`internal/runner/progress.go`): when stderr is a terminal
  (`term.IsTerminal` in `cmd/metis`), a stage gets one line on stderr,
  redrawn in place with `\r` every 2 s from 2 s on:
  `stage 10: 1.2 GB written, 0:42 elapsed`. The bytes are the current sizes
  of the files under `data/` that are new, or whose size or mtime changed,
  since the stage's first snapshot. Counting only growth would show 0 B for
  a rerun that overwrites its files. A file left alone or removed counts
  zero. A database file that gets a small insert counts in full. metis
  walks `data/` on each tick and asks each file for its size
  (`os.Lstat`). The size in the directory listing is not used: on NTFS
  it lags for a file another process holds open, such as the output of
  a running `COPY`. A file renamed or removed between the walk and the
  `Lstat` is skipped. The engine input does not change, because
  DuckDB 2.0.1 has no rows-written count during a `COPY`. Its progress bar
  offers only percent, ETA, bytes and memory, and `COPY` reports its row
  count only when it finishes. stdout goes through a writer that wipes the
  line with `\r`, spaces, `\r` before each write. This also works in a
  Windows console without VT mode. The line is wiped again before the
  stage's last log line. The log file and the report never see it. With
  stderr not a terminal nothing is drawn.

No parsing of SQL happens in metis. Splitting a big table across workers is
the user's job: two scripts with different `WHERE` clauses in the same stage.

## Stable interface

Exit codes, the log line format and the JSON report are frozen: cron jobs,
scheduled tasks and scripts that read the report depend on them. This
section is the one place they are described; the README links here. Tests
pin them, so an accidental change fails `go test`:

| Test | Pins |
|---|---|
| `TestExitCodeContract` (`cmd/metis`) | the four exit code values |
| `TestRun`, `TestServeArgs`, `TestRunExit`, `cmd/metis/exit_test.go`, ... | which situation gives which code |
| `TestLogFormatContract` (`internal/runner`) | every metis log line, golden file `internal/runner/testdata/log-format.golden` |
| `TestReportSchemaContract` (`internal/runner`) | every report key and its JSON type, golden file `internal/runner/testdata/report-schema.golden` |
| `TestReportKeysContract` (`internal/runner`) | which keys each object has per status (for example no `start` for a skipped script), golden file `internal/runner/testdata/report-keys.golden` |
| `TestStatusContract` (`internal/runner`) | the status words |

An intended change updates the golden files (`go test ./internal/runner
-run Contract -update`), this section, and for the report the schema
version (see below).

### Exit codes

The same for every command.

| Code | Meaning | When |
|---|---|---|
| 0 | done | `run`: every script ok. `doctor`: all good. `init`, `version`, `secret`, `ext add`, `-h`. `serve` (also `metis` with no arguments, or with a flag first): stopped with CTRL+C or SIGTERM after the UI was up |
| 1 | failed | `run`: a script failed; the engine is missing or broken; `logs/`, `data/` or `tmp/` cannot be created; the log or report cannot be written; the workspace folder, `scripts/`, the sources file or `secrets.json` cannot be read (permission, I/O). `serve`: the same engine and file problems, its temp folder under the OS temp folder cannot be created, the UI not embedded in the binary, the engine failed to start (also a failing statement in the sources file, a `-sql` or a `-sql-after` file, or a `-db` file DuckDB cannot open), the engine died, a restart for memory failed, or the engine was stopped after 3 restarts for memory in 2 minutes, with no terminal to restart it; the startup data over `-max-memory` at the first start, the UI server failed, the UI port cannot be opened for any reason other than "`-port` taken" (no free port, too many open files, ...). `doctor`: problems found. `init`: files cannot be created. `ext add`: the download fails (no network, HTTP error), the file is not built for this DuckDB version or platform, or it cannot be written. `secret`: `secrets.json` cannot be read or written, the system store fails (for example a locked Keychain); the same store failure in `run` and `serve` |
| 2 | bad arguments | unknown command or flag, wrong number of arguments, bad `-stage-filter`, `-port`, `-max-rows` or `-max-memory`, the `-w` folder missing or not a folder, `sources.<env>.sql` missing, only `sources.<env>.sql` files and no `-env`, unknown script, no scripts to run, no script matches the stage filter, a script path with a quote. `run` and `serve`: a stored secret that cannot be decrypted (set by another user, on another machine or another system), a `secrets.json` that is not a valid secrets file. `secret`: a bad name, an empty value, two different values typed, `rm` of a name not stored. `ext add`: a bad name, a name metis ships, a name neither DuckDB repository has for this version and platform, the tool folder as workspace. `serve`: the `-port` given is in use by another program (`EADDRINUSE`, `WSAEADDRINUSE` on Windows); a `-sql` or `-sql-after` file missing, a folder, or with a quote or line break in its path; the folder of `-db` missing, `-db` a folder, or with a line break in its path |
| 130 | interrupted | `ext add`: CTRL+C during the download. `run`: CTRL+C or SIGTERM during the run; running scripts are killed, the rest is skipped, the log and report are still written. `serve`: interrupted while the engine was starting |

Rule of thumb: 2 means changing the command line (or the workspace files
it names) fixes it; anything else that goes wrong is 1. A folder without
`sources.sql` is not an error (until #75 it was "not a workspace", exit 2),
and `metis` with no arguments serves the current folder (until #75 it
printed the usage and exited 2). Arguments are
checked before metis looks for DuckDB, so a bad argument gives 2 even on
a machine where the engine is missing. Codes outside
this table come from the OS, not from metis: a second CTRL+C or a
SIGKILL ends the process at once, and a Unix shell reports 128 plus the
signal number (130 for SIGINT, 137 for SIGKILL). On Windows, ending a
task from Task Scheduler kills metis the same way. In both cases no
report is written. Closing the console window on Windows counts as
SIGTERM (see [Shutdown on Windows](#shutdown-on-windows)).

Output streams: `metis run` writes its log lines to stdout. Errors that
stop a command before it runs (exit 2, or 1 before the first stage) go to
stderr as `metis: <message>`; no log or report is written then.

### Log format

Each run writes `<workspace>/logs/run-<ts>.log`. `<ts>` is the local start
time as `YYYYMMDD-HHMMSS`; a second run in the same second gets
`run-<ts>-2`, and so on. `run-<ts>` is the run id. The same lines go to
stdout. UTF-8, each line ends with `\n`. There are two kinds of lines:

```
HH:MM:SS metis: <message>       metis itself, local time
[<script name>] <text>          output of that script's DuckDB process
```

`<script name>` is the file name without `.sql` (`10_extract_erp`). The
`<text>` is DuckDB's own output (echoed SQL, timings, errors) and is not
part of the contract. Lines never mix inside a line, but lines of scripts
running in parallel interleave.

metis messages:

```
run <run id> in <workspace>, sources <file>, <n> stage(s), parallel <n>     <file> is none without one
stage <n>: <n> script(s)
start <script>
<script>: <error>                                  DuckDB could not be started
<status> <script> (exit <code>) in <duration>
stage <n>: snapshot of data/ failed: <error>
<path>: Parquet metadata not written: <error>     <path> relative to the workspace
stage <n>: Parquet metadata not written: <error>  a script of the stage could not be read
<path>: stat after writing Parquet metadata: <error>
stage <n>: Parquet metadata stopped: <error>       the run was cancelled while tagging
stage <n> <status> in <duration>, <n> data file(s) changed
stage <n> <status> in <duration>, data changes not measured     a snapshot failed
run <run id> <status> in <duration>, report logs/<run id>.json
```

- `<script>` is the path relative to the workspace with forward slashes.
- `<status>` is `ok`, `failed` or `cancelled`. Skipped scripts and stages
  get no line; they are in the report.
- `<code>` is DuckDB's exit code, `-1` when it was killed or did not start.
- `<duration>` is Go's duration format, rounded to milliseconds: `850ms`,
  `1.5s`, `2m3.25s`.
- The last line of a run that started is always the `run ... in ...,
  report ...` line. To find the result of a run without JSON:
  `grep ' metis: run run-' logs/run-<ts>.log | tail -n 1`.

New message kinds may be added. The ones above keep their wording.

Example (a failing second stage, parallel 1):

```
02:30:00 metis: run run-20261017-023000 in /srv/etl/shop, sources sources.prod.sql, 3 stage(s), parallel 1
02:30:00 metis: stage 10: 1 script(s)
02:30:00 metis: start scripts/10_a.sql
[10_a] COPY (FROM erp.orders) TO 'data/raw/orders.parquet';
[10_a] Run Time (s): real 1.204 user 0.900 sys 0.100
02:30:01 metis: ok scripts/10_a.sql (exit 0) in 1.31s
02:30:01 metis: stage 10 ok in 1.33s, 1 data file(s) changed
02:30:01 metis: stage 20: 2 script(s)
02:30:01 metis: start scripts/20_b.sql
[20_b] Binder Error: Table "order" does not exist!
02:30:01 metis: failed scripts/20_b.sql (exit 1) in 95ms
02:30:01 metis: stage 20 failed in 101ms, 0 data file(s) changed
02:30:01 metis: run run-20261017-023000 failed in 1.44s, report logs/run-20261017-023000.json
```

### JSON report

Each run that started writes `<workspace>/logs/run-<ts>.json`, with the
same `<ts>` as its log, when the run ends: also when it failed or was
cancelled. Indented UTF-8 JSON.

```json
{
  "schema_version": 1,
  "tool_version": "0.3.0",
  "duckdb_version": "v1.5.0",
  "platform": "linux_amd64",
  "workspace": "/srv/etl/shop",
  "sources": "sources.prod.sql",
  "status": "failed",
  "start": "2026-10-17T02:30:00.012345678+02:00",
  "end": "2026-10-17T02:30:01.456789012+02:00",
  "log": "logs/run-20261017-023000.log",
  "stages": [
    {
      "stage": 10,
      "status": "ok",
      "start": "2026-10-17T02:30:00.020000000+02:00",
      "end": "2026-10-17T02:30:01.350000000+02:00",
      "scripts": [
        {
          "script": "scripts/10_a.sql",
          "status": "ok",
          "exit_code": 0,
          "start": "2026-10-17T02:30:00.030000000+02:00",
          "end": "2026-10-17T02:30:01.340000000+02:00",
          "duration_ms": 1310
        }
      ],
      "data_changes": [
        { "path": "data/raw/orders.parquet", "op": "created", "size": 48213 }
      ]
    },
    {
      "stage": 20,
      "status": "failed",
      "start": "2026-10-17T02:30:01.350000000+02:00",
      "end": "2026-10-17T02:30:01.451000000+02:00",
      "scripts": [
        { "script": "scripts/20_b.sql", "status": "failed", "exit_code": 1,
          "start": "2026-10-17T02:30:01.355000000+02:00",
          "end": "2026-10-17T02:30:01.450000000+02:00", "duration_ms": 95 },
        { "script": "scripts/20_c.sql", "status": "skipped", "exit_code": -1, "duration_ms": 0 }
      ],
      "data_changes": []
    },
    {
      "stage": 30,
      "status": "skipped",
      "start": "0001-01-01T00:00:00Z",
      "end": "0001-01-01T00:00:00Z",
      "scripts": [
        { "script": "scripts/30_d.sql", "status": "skipped", "exit_code": -1, "duration_ms": 0 }
      ],
      "data_changes": null
    }
  ]
}
```

| Key | Type | Meaning |
|---|---|---|
| `schema_version` | number | Report format version, currently `1` |
| `tool_version` | string | metis version, `dev` for a local build |
| `duckdb_version` | string | DuckDB version, `v1.5.0` |
| `platform` | string | DuckDB platform, `linux_amd64`; empty when unknown |
| `workspace` | string | Absolute workspace path, OS separators |
| `sources` | string | Sources file used, relative to the workspace; `""` when the workspace has none |
| `status` | string | `ok`, `failed` or `cancelled`; matches the exit code 0, 1, 130 |
| `start`, `end` | string | RFC 3339 time with local offset and fraction |
| `log` | string | The run's log, relative to the workspace, forward slashes |
| `stages` | array | Every selected stage in run order, skipped ones included |
| `stages[].stage` | number | Stage number (the script prefix) |
| `stages[].status` | string | `ok`, `failed`, `cancelled` or `skipped` |
| `stages[].start`, `.end` | string | As above; `0001-01-01T00:00:00Z` for a skipped stage |
| `stages[].scripts` | array | Scripts of the stage, sorted by path |
| `stages[].scripts[].script` | string | Path relative to the workspace, forward slashes |
| `stages[].scripts[].status` | string | `ok`, `failed`, `cancelled` or `skipped` |
| `stages[].scripts[].exit_code` | number | DuckDB's exit code; `-1` when killed, not started or skipped |
| `stages[].scripts[].start`, `.end` | string | As above; absent for a skipped script |
| `stages[].scripts[].duration_ms` | number | Wall time in milliseconds; `0` when skipped |
| `stages[].data_changes` | array or null | Files under `data/` created, modified or deleted during the stage, sorted by path. `[]` for none; `null` when not measured (stage skipped, or a snapshot of `data/` failed) |
| `stages[].data_changes[].path` | string | Path relative to the workspace, forward slashes |
| `stages[].data_changes[].op` | string | `created`, `modified` or `deleted` |
| `stages[].data_changes[].size` | number | Size in bytes, after the change (before it for `deleted`) |

Compatibility rules:

- New keys may appear without a version change. Readers ignore keys they
  do not know.
- Renaming or removing a key, or changing a value's type or meaning, bumps
  `schema_version`.
- Reports written before `schema_version` existed (metis before issue #14)
  have the same keys otherwise; treat a missing `schema_version` as 1.

## `metis serve`

```
metis serve [-w <dir>] [-env <name>] [-db <file>] [-sql <file>]... [-sql-after <file>]... [-port <ui-port>] [-max-rows <n>] [-max-memory <size>] [-no-open]
metis [flags]     # the same: no command, or a flag first, is serve
```

The workspace is any existing folder (`-w`, default the current one);
`sources.sql` is optional (see [metis run](#metis-run) for the two cases
that stay exit 2). `-db`, `-sql` and `-sql-after` paths are relative to
the current folder, not to `-w`, like any other file argument, and are
checked before anything starts: a missing `-sql` or `-sql-after` file, or
a missing folder for `-db`, is exit 2. When `-db` is not given and the workspace has a `metis.duckdb`
(which serve opened by default before #75), metis prints
`found metis.duckdb, not opened; use -db metis.duckdb`, with the path as
`-db` takes it from the current folder: relative when the workspace is at
or below it (`-w shop` gives `-db shop/metis.duckdb`), absolute otherwise,
and quoted for the shell when it has spaces or other special characters
(single quotes on unix, double quotes on Windows). `doctor` says the same.
When the workspace is the tool folder (a double click on `metis.exe`), it
warns that files written there are lost when the tool is replaced;
`metis run` warns the same. On Windows, `metis` started with no arguments
on a console of its own (`GetConsoleProcessList` returns 1: a double click
in Explorer) waits for Enter before it exits with an error, so the window
does not close before the message can be read. Started from a shell, Task
Scheduler or with redirected stdin it never waits.

1. Generate a random token, and create the engine's temp folder,
   `<OS temp>/metis-serve-<random>/` (`os.MkdirTemp`: mode 0700). It is the
   engine's `temp_directory`, where DuckDB spills big sorts, joins and
   in-memory tables; it lives as long as the `metis serve` (restarts keep
   it) and is removed when it stops. `TMPDIR` (on Windows `TEMP` or `TMP`)
   moves it, for example off a RAM-backed `/tmp`. So without `-db` serve
   writes nothing into the workspace and works in a read-only folder.
   - A metis that does not stop cleanly (kill -9, a crash, `taskkill /F`,
     a closed console) cannot remove its folder, and spill files can be
     large. So each serve holds `metis.lock` in its folder locked for its
     whole life (`flock` on unix, `LockFileEx` on Windows; the OS drops the
     lock when the process ends, however it ends) and writes its pid into
     it once locked. Every start first sweeps `<OS temp>/metis-serve-*`:
     a folder (not a symlink) owned by the current user (on Windows: the
     user, or the token's default owner, which is the Administrators
     group for an elevated administrator) whose lock can be taken belongs
     to a dead serve and is removed. Age alone decides nothing, as a
     long-running serve is alive. A folder with no lock file or an empty
     one may be a serve between creating the folder and taking its lock,
     so it is removed only after a minute. `TestSweepTempDirs` and
     `TestSweepAfterKill` (`internal/server`) and `scripts/smoke.sh` check
     it.
2. Start the engine (package `internal/server`):
   ```
   duckdb -bail -batch -init <null device> -unsigned     # cwd = workspace, no database argument
   ```
   with stdin (see [Offline extension loading](#offline-extension-loading)
   for the first lines and `-unsigned`):
   ```sql
   SET extension_repository_directory = '<tool>/extension_repositories';
   SET allow_unsigned_extensions = false;
   SET VARIABLE metis_unsigned_check = CASE WHEN ... THEN error(...) END;
   RESET VARIABLE metis_unsigned_check;
   SET extension_directories = [...];   -- offline settings, as in metis run;
   SET temp_directory = '<OS temp>/metis-serve-<random>';
   .print metis: preamble done
   LOAD httpserver FROM query_farm;
   .print metis: httpserver loaded
   SET allow_extension_repositories = 'forbidden';
   .print metis: repositories forbidden
   ATTACH ':memory:' AS metis;          -- or ATTACH '<absolute -db path>' AS metis
   .print metis: database opened
   USE metis;
   DETACH memory;
   .print metis: database attached
   SET memory_limit = '<bytes>B';         -- 75% of -max-memory; not with -max-memory 0
   .print metis: memory limit set
   .print metis: hide begin sources.sql   -- on stdout and stderr, as in metis run;
   .read 'sources.sql'                    -- only when there is one
   .print metis: hide end
   .print metis: sources done
   .print metis: hide begin setup.sql     -- each -sql file, in order
   .read '<absolute path of setup.sql>'
   .print metis: hide end
   .print metis: sql 1 done
   SELECT httpserve_start('127.0.0.1', <api-port>, '<token>') AS httpserver;
   .print metis: httpserver started
   .print metis: hide begin lock.sql      -- each -sql-after file, in order
   .read '<absolute path of lock.sql>'
   .print metis: hide end
   .print metis: sql-after 1 done
   ```
   The alias keeps the token out of the result header DuckDB prints, which
   `metis serve` shows in the terminal.
   - The database is in memory unless `-db` names a file. Either way it is
     attached as `metis`, so SQL is the same with and without `-db`
     (`metis.main.t`, `current_database()`). DuckDB creates a missing
     `-db` file. An in-memory database starts empty on every start and
     restart; `sources.sql` and the `-sql` files fill it again.
   - No database is named on the command line: DuckDB opens a command-line
     database before it reads stdin, and opening can load extensions (a
     SQLite-format file loads `sqlite_scanner`), which would then come from
     `~/.duckdb` or the network (#65). The `-db` file is attached after the
     offline settings, by its absolute path with forward slashes, on stdin.
     Paths never go on the command line, where Windows passes them in the
     ANSI code page and mangles other characters; stdin is UTF-8.
   - The database must still be the default database of every connection.
     httpserver runs each request on a new connection, and `USE` is per
     connection: a plain `ATTACH ...; USE metis;` leaves requests in
     `memory`, so `CREATE TABLE x` from Duck-UI would not land in `metis`.
     DuckDB has no SQL to set the instance's default database
     (`search_path` and `schema` are per connection; `SET GLOBAL
     search_path` is refused). DuckDB 2.0.1 moves the default to the
     oldest database left on `DETACH`. So the engine starts on its own
     in-memory database, `memory`, which opens nothing, attaches `metis`,
     and detaches `memory`: new connections start in `metis`,
     `SHOW DATABASES` lists `metis` and what `sources.sql` attaches, as
     before. This relies on how DuckDB picks the default database, which
     is not a documented interface: it is verified on v2.0.1 with the
     Query.Farm httpserver, for `:memory:` and for a file. When the DuckDB
     pin moves, run `TestRealDatabaseIsDefault` and
     `TestRealDatabaseFile` (`internal/server`) on the new build before
     anything else. Until #75 the engine started on an empty boot file
     named `metis` under `tmp/engine-<random>/` and swapped it for
     `metis.duckdb`; DuckDB 1.5 kept the startup database's name as the
     default after `DETACH`, so it needed that. On 2.0.1 starting on
     `:memory:` is enough (checked: every new httpserver connection
     reports `current_database()` `metis`), and the boot folder is gone.
   - The sources file and each `-sql` file run between hide markers,
     labelled with the file name as given, so a failing statement is
     reported and hidden the same way: `LINE n: <setup.sql text hidden>`
     and its quoted strings as `<hidden>` (package `internal/redact`, see
     [metis run](#metis-run)). Each start reads the files again for their
     strings. Two files whose labels clean to the same word share their
     strings.
   - The `-sql` files run on every start and restart, after the sources
     file, so their connections are there. With `-db` they run again
     against the same file: they must be safe to repeat
     (`CREATE OR REPLACE`, `IF NOT EXISTS`). A path with a quote or a line
     break is refused (exit 2): the CLI's `.read` has no escape for a
     quote.
   - The `-sql-after` files run after `httpserve_start`, on every start
     and restart, hidden and reported like the `-sql` files (#91). They
     exist for settings `httpserve_start` refuses to start under:
     `enable_external_access = false` fails it with "httpserve_start is
     disabled because enable_external_access is false". Set afterwards,
     the server keeps running and each request's new connection gets the
     locked settings, so a workspace can set `allowed_paths`,
     `allowed_directories`, `enable_external_access = false` and
     `lock_configuration = true` for SQL from the UI. Spilling into the
     serve temp folder still works under the lock: the buffer manager's
     temp files do not go through the external-access check (checked on
     DuckDB 2.0.1 with a 600 MB window sort, `TestRealSQLAfterLocksFileAccess`),
     so metis adds nothing to `allowed_directories`. Databases attached
     before the lock (`-db`, `sources.sql`) stay readable and writable.
   - With `-db`, WAL replay happens at the `ATTACH`, and DuckDB
     checkpoints attached databases on exit.
   `<api-port>` is chosen free on loopback; if another program takes it
   before DuckDB binds, metis retries with a new port. Auth is the
   `X-API-Key` header, which is what Duck-UI sends when an API key is
   configured. The token travels on stdin, never on the command line.
   - The variables the bundled CLI and extensions read (`engine.EngineEnv`,
     found in the shipped binaries) are removed from the engine's
     environment (`engine.Environ`); other ones, also a user's own
     `DUCKDB_*` for `getenv()`, stay. `DUCKDB_AGENT_MODE=0` and
     `QUERY_FARM_TELEMETRY_OPT_OUT=1` are set: the first keeps the 2.x CLI
     out of its agent output mode, the second keeps httpserver from its
     telemetry ping. The decrypted values of `secrets.json` whose names
     the environment does not set are added after that (`engine.Engine.Env`,
     see [Secrets](#secrets)), on every start and restart. Among the
     removed ones is
     `DUCKDB_HTTPSERVER_FOREGROUND`: the
     server then runs on a background thread and the CLI keeps reading
     stdin. metis holds stdin open for the life of the engine. Closing it
     ends DuckDB, so a clean stop is "close stdin, kill after 5 s", and if
     metis dies the pipe closes and the engine exits too (once a running
     query ends). With the foreground setting the CLI blocks in
     `httpserve_start` and ignores the end of stdin.
   - Ready means a query with the token returns 200 and a random value it
     selected (`/ping` answers without a token, and a foreign service on the
     port could answer 200, so neither proves anything), and, with
     `-sql-after` files, the marker after the last one went by: the API
     answers while they still run, and the `/api/` proxy forwards nothing
     until the engine is ready, so no UI query runs before the lock. If DuckDB exits first,
     the `.print` markers tell which step broke: `LOAD httpserver`,
     forbidding new repositories, attaching the `-db` file (for example
     locked by another process: "duckdb failed to open data.duckdb" with
     DuckDB's message), making it the default (`USE`, `DETACH memory`),
     `sources.sql` or a `-sql` file ("setup.sql failed" with DuckDB's
     message, its text hidden), `httpserve_start`, or a `-sql-after`
     file (the same way).
   - Restart (the only cancel, see limits) kills the process and starts it
     again with the same token and port; `sources.sql`, the `-sql` and the
     `-sql-after` files run again, an in-memory database starts empty. If the
     port was picked automatically and is taken meanwhile, the engine moves
     to a new free port, so the `/api/` proxy reads the address per request.
   - httpserver handles one connection at a time and keeps idle
     connections for 5 s. A client that leaves a keep-alive connection
     open stalls every other client until it times out, so metis's own
     clients of the API (readiness probe, `/api/` proxy) do not keep idle
     connections.
3. Serve the embedded Duck-UI `dist/` on `127.0.0.1:<ui-port>` (package
   `internal/uiserver`), with:
   - The link `http://127.0.0.1:<ui-port>/?token=<token>` (#180), which the
     banner shows and the browser opens. `/` with the right token sets a
     cookie and redirects to the same URL without `token`. Every request
     without the cookie gets 403 and a text that asks for the link, before
     any route is looked at; see the security model.
   - `/sw.js`: metis's own service worker (`static/sw.js`) in place of
     Duck-UI's. Duck-UI's answers every page load from its cache, so on a
     fixed `-port` the browser would never send the link to metis, nor show
     the text that asks for it. metis's has no fetch handler and caches
     nothing. When it replaces Duck-UI's in a browser that used an earlier
     metis on the same port, it deletes that worker's caches and reloads the
     pages it controlled, about 3 s after the page opened (checked in
     headless Chrome with v0.1.0). The cost: the page is no longer cached
     for offline use, which is of no use without metis, and chunks come from
     the browser's HTTP cache.
   - `/env.js` generated per session, replacing the empty one in the
     tarball: `window.env = {...}` with `DUCK_UI_EXTERNAL_CONNECTION_NAME =
     metis`, `DUCK_UI_EXTERNAL_HOST = http://<host>/api`,
     `DUCK_UI_EXTERNAL_PORT = <port>`, `DUCK_UI_EXTERNAL_API_KEY = <ui key>`,
     `DUCK_UI_DUCKDB_WASM_USE_CDN = false`, `DUCK_UI_STUN_URLS = ""`,
     `DUCK_UI_PYODIDE_BASE_URL = /metis/no-python/`. This is
     the file the Docker entrypoint (`inject-env.js`) writes. `<host>` is the
     Host header the browser sent, normally `127.0.0.1:<ui-port>`; through an
     SSH tunnel on another local port it is that port, so the tunnel works
     without flags. `Cache-Control: no-store`. After `window.env` it adds
     `<link rel="stylesheet" href="/metis/ui.css">` to the page, writes
     `<script src="/metis/first-run.js">` into it, turns off the Live
     session and keeps Settings > AI out of reach (all below).
   - `/metis/<file>`: metis's own files (`internal/uiserver/static`, `.css`,
     `.js`, `.mjs` and `.svg` only, `no-cache` with a content-hash ETag). Most of them hide Duck-UI's notebook Python
     cells. Those load Pyodide from `cdn.jsdelivr.net` at run time, so
     offline and under this CSP they always fail. Duck-UI v2.6.1 has no
     setting to turn them off, and metis neither patches the bundle for
     Python cells nor ships Pyodide (decision in #73; the one build-time
     bundle patch is the extension install fix, see below). So:
     - `ui.css` hides the Python item of the "add cell" menu (the menu item
       with the `lucide-square-terminal` icon, in a menu that also has the
       SQL and Markdown icons: items have no id, and CSS cannot match their
       label) and makes the type badge of a SQL cell ignore clicks (a click
       cycles SQL, Python, Markdown). Markdown and Python cells keep the
       badge, so an old Python cell can become Markdown.
     - `ui.css` also hides the "Docs" and "GitHub" links at the bottom of
       the Settings sidebar (#147), by their exact `href` inside the footer's
       `mt-auto` block. They point to Duck-UI's sites, and metis serve works
       offline. Links to the same URLs on the Project page stay.
     - `no-python/pyodide.mjs` is where the Pyodide base URL points: it
       throws "Python cells do not work in metis serve: ...", which Duck-UI
       shows as "Could not start Python: ..." in the cell. A notebook saved
       with a Python cell opens as before, and no request leaves for the
       CDN.

     env.js loads the stylesheet because it is the one page script metis
     writes; it runs before the app module, and the CSP stays as it is.
     Limits: the hidden menu item is still reachable with the arrow keys,
     and the SQL badge still takes Enter when focused with Tab; either
     gives a Python cell that shows the message above. The selectors match
     v2.6.1 markup; `TestBundleOverrides` (runs when the bundle is
     embedded) and `scripts/check-offline-ui.mjs` fail when a Duck-UI bump
     breaks them.
   - Live session off (#146). Duck-UI v2.6.1 has a "Share live" feature:
     two browsers connect peer to peer over WebRTC, and the guest sees the
     workspace and queries shared tables. metis serve is a local tool, so
     it does not offer that, and Duck-UI has no setting to turn it off.
     The CSP cannot stop it either: `connect-src` does not cover WebRTC.
     So, in three layers:
     - `ui.css` hides the entry points, all with the lucide `radio` icon:
       the "Share live" item of the sidebar rail
       (`nav[aria-label="Primary"] button[aria-label^="Share live"]`), the
       "Share live" card of the home tab, and the "Live" block with "Start a
       live session" in a dashboard's share dialog.
     - env.js deletes `window.RTCPeerConnection` (and
       `webkitRTCPeerConnection`) before the app starts. Duck-UI then
       reports "This browser can't make peer connections": its Live session
       page shows "Live sharing isn't available" with no form to create or
       join a session, and joining from an invite refuses.
     - The route is `?page=live` (Duck-UI keeps the page in `?page=` and
       `&section=`, the invite in the fragment as `#live=<code>`). A page
       request with `page=live` gets a 302 to the same path without `page`
       and `section`. Duck-UI's service worker answered navigations from
       its cache, so env.js also drops `page=live` and `live=` from the URL
       with `history.replaceState`, at start and on `popstate` and
       `hashchange` (its handlers run before Duck-UI's), and a direct or
       invite link opens the workspace.

     Checked in headless Chrome: the three entry points are hidden,
     `/?page=live` and `#live=...` open the workspace, `new
     RTCPeerConnection()` throws, and the page, opened by a script click on
     the hidden rail item, shows no form. `TestBundleLiveSession` fails when
     a Duck-UI bump drops the labels, icon, route, fragment key or WebRTC
     check this relies on.
   - Duck Brain off (#148). Duck-UI v2.6.1 has an AI assistant, "Duck
     Brain": a question in, SQL out, plus "Fix with Duck Brain" on a failed
     query and Explain, Optimize and chart suggestions on a result. It sends
     the schema, and for some actions sample rows, to OpenAI, Anthropic, an
     OpenAI-compatible server (Ollama on `localhost:11434` by default) or an
     in-browser WebGPU model it downloads (1-2.3 GB). metis serve is a
     local, offline tool, so all of it is off:
     - The network: nothing to add. `connect-src 'self'` allows only the
       exact UI origin (scheme, host and port), so the providers, the model
       download hosts and Ollama on loopback, which listens on another port
       and so is another origin, are all refused. Workers get the same CSP
       on their script response. Checked in headless Chrome: fetches to
       `api.openai.com`, `api.anthropic.com`, `huggingface.co`,
       `raw.githubusercontent.com`, `localhost:11434` and a stand-in
       server on another loopback port fail with a `connect-src` report,
       and the stand-in gets no request. `TestCSPBlocksAIProviders` fails
       when any directive gains a host, scheme or port source.
     - Duck-UI's own switch: its build-time config,
       `/databases/manifest.json`, has a kiosk block, and its `hideBrain`
       flag hides the home card, the editor's "Duck Brain" button, "Fix with
       Duck Brain", the result actions and the panel. metis answers that
       path itself with `{"databases":[],"ui":{"hideBrain":true}}`
       (`no-store`); the bundle's copy attaches no database either. Duck-UI
       reads it once at start.
     - `hideBrain` leaves Settings > AI (`?page=settings&section=ai`). A
       page request for it gets a 302 to `?page=settings` (the first
       section, Profile), and env.js drops `section=ai` from the URL at
       start and on `popstate` and `hashchange`, as for the Live session.
       `ui.css` hides the "AI" item of the Settings sidebar (the third
       section button: they have only a text label) and the page body (the
       block with the `aria-controls="webllm-models"` toggle), for in-app
       ways the URL clean-up does not see. The command palette row
       "Settings: AI" has only a text label too, so a `MutationObserver` in
       env.js hides it when the palette renders it.

     Limits: the hidden palette row can still be picked with the arrow
     keys; it opens Settings with an empty AI page. Settings a browser saved
     before (an API key in local storage) stay there, unused.
     Checked in headless Chrome: none of the entry points shows, a direct
     link and a history entry land on Profile, the sidebar and palette list
     Profile, General, Performance and Project, the page opened by a script
     click on the hidden item shows no form, and Settings, Connections,
     Extensions and Dashboards work as before. `TestBundleDuckBrain` fails
     when a Duck-UI bump drops the manifest flag or what the rest relies
     on, or adds a use of the Duck Brain actions in a new place.
   - Default profile (#149). In a browser with no profile, Duck-UI v2.6.1
     first asks for one (name, avatar, optional password). It has no
     setting for a default, so `first-run.js` creates it: in a browser with
     no profile it adds a profile named `metis` (avatar `logo`, no
     password) to Duck-UI's IndexedDB database `duck-ui-persistence`.
     Duck-UI opens the only passwordless profile at start without a screen
     and creates its encryption key on that first load, so the user lands
     in the workspace on that profile. It is an ordinary profile: it can be
     renamed or deleted, and others created, in Settings > Profile.
     - Order: env.js writes the script tag with `document.write`, so the
       script runs before the deferred app module (a script added to the
       DOM may run after Duck-UI has read the profiles). Its database open
       is then queued before Duck-UI's, and the count and the add share one
       readwrite transaction, which Duck-UI's read of the profiles waits
       for. Two tabs opened at once still add one profile.
     - A new database gets version 2 and all of Duck-UI's stores and key
       paths: Duck-UI opens the same version, so it would not add them.
     - A browser with any profile is left alone, so reloads and restarts
       add nothing, and Duck-UI picks the profile it would pick anyway. A
       browser with the localStorage state of an older Duck-UI
       (`duck-ui-storage` without `duck-ui-migrated`) is left alone too:
       Duck-UI moves that state only into a profile created on its own
       screen.
     - Failures go to the console, and Duck-UI shows its own screen.
     - Example query (#151). In the same transaction, right after the
       profile, the script adds one row to Duck-UI's `saved_queries` store
       for it: `SQL Server connection`, a `LOAD mssql` and a read-only
       `ATTACH` with `TrustServerCertificate=yes` and a comment that this
       accepts a self-signed server certificate (a local or test SQL
       Server usually has one, and without it the `ATTACH` fails to
       verify it). Duck-UI has no setting to seed saved queries, so the
       row copies the shape its own save writes (folder `default`). The
       query is added only with the profile, so a browser that has
       profiles gets none, and a user who edits or deletes it does not get
       it back after a reload or a restart.
     `onProfileCreated` in the script runs right after the profile is
     stored, before Duck-UI reads it. `TestBundleProfileStore` fails when a
     Duck-UI bump changes the database, the profile row, the key creation
     on load, the start path or the migration keys, and
     `TestBundleSavedQueryStore` when it changes the saved query row or
     how saved queries are read. `scripts/check-offline-ui.mjs` fails when
     the profile screen shows in a fresh browser, anything but one `metis`
     profile exists after the first start and after a reload, the first
     start leaves anything but the example query on that profile, or the
     example comes back after the check deletes it and reloads.
   - Start page and theme (#150). Duck-UI's home tab lists a welcome
     header, "Quick start" cards, a "Try a dataset" section with data
     loaded from the internet, and "Resources" and "More from the author"
     links to other sites. `ui.css` hides, by position and icon (the
     sections have no ids): the header except the version label, the
     sections after "Quick start", and its "Explore with examples"
     (`flask-conical`) and "Connect local DuckDB" (`server`) cards. "Share
     live" is hidden by the `radio` rule and "Duck Brain" by the manifest
     flag. The SQL query, Notebook and Dashboards cards stay.
     - Light theme by default: Duck-UI keeps the theme in localStorage
       `vite-ui-theme` and per profile in its database (copied into
       localStorage when the profile loads), and with no value follows
       the operating system. `first-run.js` sets `light` only when the
       key is missing, so a choice made with the toggle, which writes both,
       stays. Switching to another profile keeps the browser's current
       value until that profile has its own.
     `TestBundleStartPage` fails when a Duck-UI bump changes the home
     template, the hidden cards' icons or the theme store, and
     `scripts/check-offline-ui.mjs` checks the trimmed page and the theme
     in a browser that prefers dark.
   - metis logo (#153). Duck-UI v2.6.1 has no setting for a logo, and the
     bundle's files stay as they are; metis answers in their place:
     - Icons: `/favicon.ico` (16, 32 and 48 px), `/logo-192.png` and
       `/logo-padding.png` (512 px; index.html links it as the favicon and
       the manifest lists it as the `any` and `maskable` icon, the 192 px
       one as `any`). They show the mark alone, in its light colour on
       white, the viewBox at 80% of the side so the drawing stays in the
       maskable safe zone. `icon.go` renders them once per process from
       the embedded `static/metis-mark.svg`: it reads the shapes the mark
       is made of (filled circles, one round-capped circular arc) and fails
       on any other, so the rasters cannot drift from the SVG and the build
       needs no image tool. `no-cache` with a content-hash ETag, as for
       `/metis/`.
     - In the page: Duck-UI draws its logo with one component, an
       `<img alt="Duck-UI">` with an inline PNG source and a height class
       for the size. `ui.css` keeps the box, moves the picture out of it
       and paints `/metis/metis-mark.svg` (h-4 on the rail's profile
       button, h-6 in the avatar picker) or `/metis/metis-logo.svg` (h-10
       on the loading and error screens, h-14 in the start page header and
       the profile picker) as a CSS mask over a background colour. The
       colour follows Duck-UI's own theme, the `dark` class on `<html>`,
       not the operating system's. The start page header shows the logo
       again; its welcome text stays hidden.
     - `static/metis-logo.svg` and `static/metis-mark.svg` are copies of
       `docs/logo`, which `TestStaticLogoMatchesDocs` keeps equal.
     `TestBundleLogo` fails when a Duck-UI bump renames or moves the icon
     files, the index.html link, the manifest icons, the img component, its
     size classes, the header's logo or the dark class.
   - metis name (#167). The page `<title>` and the manifest's `name` and
     `short_name` say `metis`. `title.go` rewrites the bundle's
     `index.html` (the text of its one `<title>`) and
     `manifest.webmanifest` (the two members, the rest kept) once when the
     handler is made; the handler serves those in place of the bundle's
     files, for `/`, client-side routes and `/manifest.webmanifest`, with
     `no-cache` and a content-hash ETag. A bundle where a rewrite fails
     is served as it is, and `TestBundleTitle` fails for it.
   - `/api/<path>` reverse-proxied to `<engine>/<path>`. The UI talks to one
     origin and never learns the engine port or token (see the security
     model). The engine address is read per request, because a restart can
     move the engine to another port. While the engine is not running
     (stopped, crashed, restarting) the proxy answers 502 without dialing:
     another program may have bound the old port, and the token must not
     go there. The proxy keeps no idle connection to the engine (see
     above), gives up connecting after 5 s, and has no response timeout:
     long queries are legitimate, and a stuck engine is a restart. Only
     `GET` and `POST` pass. Security headers from the engine are dropped,
     metis sets its own.
   - A response size cap on `/api/`, 256 MB by default. httpserver builds the
     whole result first and sends `Content-Length`, so the proxy normally
     refuses before sending any byte: status 500, `text/plain`, "metis: the
     result is larger than 256 MB, the limit for the UI. Add LIMIT to the
     query, or write the result to a file with COPY TO." That is the format
     of DuckDB errors from httpserver (500, plain text), and Duck-UI shows
     it as the query error: `HTTP error! Status: 500, Message: ...`
     (checked in headless Chrome). A response without `Content-Length` is
     counted while it streams and the connection is cut at the cap, so the
     browser sees a failed request, never a silently truncated result.
   - A row limit on `/api/`, 100000 rows by default (`-max-rows`, 0 = off).
     The byte cap alone comes too late: httpserver builds the whole result
     in memory, outside `memory_limit`, before the first byte (about 1.5 GB
     of engine RSS per 1M rows of 20 text columns), and an aborted query
     keeps running. Duck-UI's table preview is `SELECT * FROM
     "db"."schema"."table"` with no `LIMIT`. So for every `POST` with
     `format: JSONCompact` (all Duck-UI queries) of up to 1 MB of SQL, the
     proxy strips trailing blanks and `;` and first asks the engine, in a
     request of its own (same token, 5 s timeout):
     `json_serialize_sql(<sql>)` and `json_serialize_sql(<wrapped>)` must
     both have `error = false` and exactly one statement, where `<wrapped>`
     is `SELECT * FROM (\n<sql>\n) LIMIT <n+1>` (the line breaks stop a
     trailing `-- comment` from eating the parenthesis). `json_serialize_sql`
     only parses, it neither binds nor runs, and refuses every statement but
     SELECT. Checked on 2.0.1: `SELECT`, `FROM t`, `WITH`, `VALUES`,
     `UNION`, `DESCRIBE`, `SHOW`, `SUMMARIZE` and `UNPIVOT` are wrapped and
     give the same result; `PIVOT`, `EXPLAIN`, `CALL`, `PRAGMA`, DDL, DML,
     `SET`, several statements, `SELECT 1; -- c` and syntax errors pass
     unchanged. When the check says yes, the wrapped query goes to the
     engine instead, and a 200 answer is read whole (still under the byte
     cap): its `rows` field above n gives status 500, `text/plain`,
     "metis: the result has more than 100000 rows, the limit for the UI.
     Add LIMIT to the query, write the result to a file with COPY TO, or
     start metis serve with a higher -max-rows." Any other check answer, an
     error or a timeout lets the query pass unchanged, with only the byte
     cap. Side effects of the subquery: duplicate column names come back
     as `a`, `a_1`; an inner `ORDER BY` keeps its order; a DuckDB error
     (binder, catalog, conversion) says `LINE 2:` for the user's line 1,
     one higher because of the added `SELECT * FROM (` line, with the same
     line text and caret column (checked on 2.0.1). The proxy holds each
     limited answer in memory, up to the byte cap (256 MB by default):
     `rows` comes at the end of the JSONCompact body, so it must see the end
     before it picks 200 or 500. Concurrent queries from several tabs each
     hold their own. 100M rows, narrow
     or wide, now fail in under a second, and the engine answers at once
     after. The check costs one more round trip, about 0.6 ms: 510
     `DESCRIBE`s at catalog load went from 0.3 to 0.6 s in
     `scripts/bench-catalog.mjs -generate duckdb:500`.
   - Engine down or restarting: 502 with "metis: the DuckDB engine does not
     answer (it may be restarting or stopped). Try again in a moment."
   - Static files with SPA fallback: a path without a file extension that
     matches no file gets `index.html`; a missing path with an extension is
     a 404 (a script answered with HTML fails in confusing ways); no
     directory listings. `assets/` names carry a content hash (this
     includes the DuckDB-WASM `.wasm` files) and are cached as immutable;
     everything else is `no-cache`. Embedded files have no modification
     time, so every file gets an ETag (a content hash, computed on first
     use) and a matching `If-None-Match` gets 304 instead of the full file.
   - On every response: COOP and COEP, hardcoded in metis
     (`Cross-Origin-Opener-Policy: same-origin`,
     `Cross-Origin-Embedder-Policy: credentialless`, as in upstream
     `serve.json`, which is a separate release asset and not in the `dist`
     tarball), `Cross-Origin-Resource-Policy: same-origin`,
     `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, and
     the CSP below. The browser itself then refuses any outbound request.

   CSP, checked with the real UI in headless Chrome (page load, profile,
   catalog, a query through `/api/`):

   | Directive | Why |
   |---|---|
   | `default-src 'self'` | Everything else (manifest, service worker scope) from the bundle only |
   | `script-src 'self' 'wasm-unsafe-eval'` | Bundle scripts. `wasm-unsafe-eval` lets the in-browser DuckDB-WASM compile; without it the UI hangs at "Initializing DuckDB..." and never runs a query, even against httpserver. It does not allow JS `eval` |
   | `worker-src 'self'` | DuckDB-WASM workers are bundle files, the service worker `sw.js` is metis's. Duck-UI makes `blob:` workers only for CDN worker URLs, which metis disables |
   | `style-src 'self' 'unsafe-inline'` | Svelte and CodeMirror set inline styles |
   | `img-src 'self' data: blob:` | Icons, chart exports |
   | `font-src 'self' data:` | Inter and JetBrains Mono ship in `fonts/` |
   | `connect-src 'self' data: blob:` | `/api/` and bundle files only; no `https:` |
   | `object-src 'none'`, `base-uri 'self'`, `form-action 'self'`, `frame-ancestors 'none'` | Hardening; nothing in the UI needs more |

   Expected console noise with this CSP: sometimes the in-browser engine's
   fetch of the `autocomplete` WASM extension from `extensions.duckdb.org`,
   when the editor asks for completions, is blocked (connect-src); Duck-UI
   logs it and continues. Duck-UI also installs `excel` and `ducklake` when
   the engine starts. Those fetches always failed under this CSP, and the
   failed `ducklake` install showed a "Some extensions failed to load" toast
   on every page load, so `scripts/build.sh` removes both installs from the
   bundle (`duckui_skip_wasm_extension_installs` in `scripts/lib/duckui.sh`,
   an exact text replacement in `assets/engine-*.js` and
   `assets/store-*.js`). The build fails when a Duck-UI bump no longer has
   that exact text, `internal/ui/bundle_test.go` checks the embedded bundle,
   and `check-offline-ui.mjs` fails on any `excel` or `ducklake` fetch
   and on Duck-UI's "[DuckDB] Failed to install" warning.
   DuckLake and Excel do not work in the in-browser engine, as before;
   Excel works through `/api/`. The patched chunks keep their upstream
   names, which `assets/` serves as immutable, so a browser that loaded an unpatched build of the same
   Duck-UI version on the same origin (a fixed `-port`) keeps the old code.
   No release shipped Duck-UI v2.6.1 unpatched; a later change to the patch
   on an unchanged Duck-UI version would need new chunk names. One `script-src`
   eval report comes from a library probing `Function("")` inside
   try/catch (zod's JIT check); it falls back without eval.
   `/databases/manifest.json` is metis's own (Duck Brain off, above).

   What the UI loads at start in httpserver mode: all bundle chunks, the
   fonts, `sw.js` (metis's, above) and the DuckDB-WASM build: `duckdb-base-*.wasm`
   (about 34 MB) and its worker. The WASM engine always boots, because the
   in-browser connection is always in Duck-UI's list.

   Duck-UI v2.6.1 bundles DuckDB-WASM `1.33.1-dev118.0` (DuckDB v2.0.0),
   which has one build, `base`, in place of the earlier `eh` and `mvp`
   builds. It needs WebAssembly exception handling: Chrome and Edge 95,
   Firefox 100, Safari 15.2 or later; older browsers are not supported and
   the UI does not start there. `scripts/build.sh` embeds the bundle as
   released (the binary is about 61 MB) and fails unless it finds exactly
   one `base` wasm and worker behind their URL stubs, so a Duck-UI bump
   that changes the layout does not ship a broken bundle;
   `TestBundleDuckDBWASM` checks the embedded bundle the same way.
   The UI port is taken before the engine starts, so a busy `-port` fails
   at once. The HTTP server has a header timeout but no write timeout: a
   long query is legitimate.
4. Open the browser unless `-no-open` (`open`, `xdg-open`, or
   `rundll32 url.dll,FileProtocolHandler`). A failure is a warning that
   prints the URL.
5. On CTRL+C or SIGTERM, at the same time: stop the duckdb process (stdin
   closed, killed after 2 s) and the UI server (requests still running
   after 3 s are cut). A running query ends with the engine, so its request
   does too: exit within about 2 s. Exit code 0. A second CTRL+C exits at
   once; the engine then sees its stdin close and exits on its own, after
   a running query at worst (on Windows the job object ends it at once,
   see [Shutdown on Windows](#shutdown-on-windows)).
6. When stdin is a terminal, typing `r` and Enter restarts the engine:
   the only way to cancel a stuck query (issue #8). sources.sql, the
   `-sql` and the `-sql-after` files run again, temp tables, `SET` settings and an in-memory
   database are lost. The UI has no restart button.
   The restart runs in the background; another `r` meanwhile is refused.
   As a background job (`metis serve &`) metis ignores SIGTTIN, so reading
   the terminal fails instead of stopping the process, and the key is
   disabled. Catching SIGTTIN instead makes the kernel signal and restart
   the read in a loop (270% CPU measured on macOS).
7. If the engine exits on its own, metis says so. With a terminal it keeps
   the UI up (queries get 502) and waits for `r`; without one (a service,
   `nohup`) it stops with exit code 1 so a supervisor can start it again.
   There is no automatic restart after a crash: a crash from a query that
   runs out of memory would repeat, and the user should see it.
8. The memory watchdog (issue #83, `internal/server/watchdog.go`) reads
   the engine's memory every 250 ms. What it reads is the memory the OS
   counts against the RAM, including what it compressed or swapped out,
   because the resident size falls behind under memory pressure, which
   is when the watchdog matters:
   - macOS: `phys_footprint` (Activity Monitor's Memory) from the
     `proc_info` system call that `proc_pid_rusage` wraps, made through
     `unix.Syscall6` without cgo.
   - Linux: `VmRSS` plus `VmSwap` from `/proc/<pid>/status`.
   - Windows: the commit charge (`PagefileUsage` of
     `K32GetProcessMemoryInfo`), the private memory in RAM or the page
     file.

   The limit is `-max-memory` (DuckDB's units: `8GB` = 8·10⁹, `8GiB` =
   8·2³⁰; at least 100MB), by default 80% of the RAM
   (`hw.memsize`, `sysinfo`, `GlobalMemoryStatusEx`); `-max-memory 0`
   turns it off. On Linux "RAM" is the cgroup memory limit when that is
   lower, as DuckDB's own default does, so a container gets its own limit
   and not the host's: `server.TotalMemory` reads `/proc/self/cgroup`, then
   `memory.max` (cgroup v2) or else `memory.limit_in_bytes` (v1) of the
   process's cgroup and its parents, the lowest wins. `max` and values from
   2⁶² up count as no limit; missing files too; an unreadable limit turns
   the watchdog off with a warning. DuckDB's own default
   `memory_limit` is also 80% of the RAM, so a big join would reach the
   watchdog before DuckDB spilled it. metis therefore sets `memory_limit`
   to 75% of the watchdog limit (60% of the RAM by default) on every start
   and restart, right after the database and before `sources.sql` and the
   `-sql` files, which can set another value; a `-sql-after` lock comes
   after it. With `-max-memory 0` metis leaves `memory_limit` alone. The
   banner shows both values (`memory  restart above 41.2 GB, DuckDB
   memory_limit 30.9 GB`).

   The watchdog runs from before the first start and also watches an
   engine while it starts (from its exec, while the sources file and the
   SQL files run), since that is where big data is loaded. At 60% of the
   limit metis prints one warning line, again only after the engine went
   below 60% (a new engine counts as below). Above the limit:
   - An engine that is still starting is killed by the server, and the
     start or restart fails with `server.ErrOverMemory` ("engine went over
     the memory limit while starting: 1318 MB used, limit 419 MB"). metis
     prints that the data loaded at start needs more memory than
     `-max-memory` allows, and to raise `-max-memory`, keep big tables on
     disk with `-db` or check `memory_limit` in `sources.sql`. It does not
     restart on its own: at the first start metis exits 1; later, without
     a terminal it exits 1, with one `r` retries.
   - A running engine is reported once per process, with its pid, on a
     channel of one slot whose newest event wins, so it is never lost
     (warnings may be). The supervise loop restarts the engine the same
     way as `r` (also without a terminal). An event that comes during a
     restart waits for its end: it restarts the new engine if it is about
     that one (ready before the restart was reported done), else it is
     dropped, as is a late event about an engine that is gone.
   - Restart limit: after 3 restarts for memory within 2 minutes, the
     next over-limit engine is stopped (`Server.Halt`), not restarted and
     not left running, since the watchdog reports a process only once and
     it would grow unwatched. metis prints "...; stopped it, as it was
     restarted 3 times in 2m0s for going over -max-memory", the running
     queries and the same advice. Without a terminal it exits 1; with one, queries get 502
     until `r` starts the engine again, which also clears the count. The
     rule does not guess the cause (startup data, or a query a closed
     browser tab left running in the engine).
   - Without a terminal any failed watchdog restart ends metis with exit 1,
     as a crash does.

   Before a restart metis prints the memory and the limit, the `/api/`
   queries in flight (oldest first, at most 3, one line of 200
   characters each, non-printable characters shown as `?`; the proxy
   records them only after the token, origin and UI key checks,
   `internal/uiserver/inflight.go`), that in-memory tables, temp tables
   and `SET` settings are lost, and to write big results with `COPY TO`.
   The UI is not changed: the request ends with the usual 502 "the DuckDB
   engine does not answer". A memory that cannot be read is reported once
   per engine process.

   Measured on macOS (M-series, 48 GB, DuckDB 2.0.1) without the
   watchdog: `SELECT repeat('x', 1000) FROM range(n)` through `/api/` with
   `-max-rows 0` peaks at 3.6 GB for n = 1M (0.8 s) and 10.9 GB for
   n = 4M (4.4 s), about 2.5 GB per GB of JSON, with no DuckDB error
   (`memory_limit` was 38.3 GiB). The answer is a 500 from the byte cap
   or, at 4M, an EOF from httpserver (502). The engine keeps about 80% of
   the peak afterwards (2.9 GB, 8.4 GB) and reuses it for the next such
   query. Without memory pressure `phys_footprint` and the resident size
   differ by under 2% (2.88 against 2.91 GB after n = 1M). Nothing on
   macOS limits a process's memory, so a bigger result goes on into
   compression and swap; that was not run. The reading interval follows
   from this growth: at 4 GB/s a reading every 250 ms overshoots the
   limit by about 1 GB.

Engine output (DuckDB's messages, the result of `httpserve_start`) goes to
the terminal prefixed with `duckdb: `. `metis serve` writes no log file;
`logs/` is for `metis run`.

On a server, the user reaches the UI through an SSH tunnel. metis never
binds anything but loopback. A `-host` flag is deliberately absent in v1.

### Shutdown on Windows

Windows has no signals and does not end child processes with their
parent, so two things differ from unix (issue #37). Both cover every
engine metis starts, in `run`, `serve`, `doctor` and `version`:

- **Job object.** Before it starts the first engine (after its arguments
  are checked) metis puts itself into a new job object with
  `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` (`cmd/metis/job_windows.go`).
  Every process metis starts from then on joins the job when it is
  created, and so does every process those start, so none can slip out.
  metis holds the only handle, so the job, and everything in it, is
  killed when metis ends, however it ends. Without it a duckdb.exe in the
  middle of a query kept running after metis was killed. A metis already
  in a job (Task Scheduler, a CI runner) gets a nested job, which Windows
  8 and later allow. If the job cannot be set up, metis prints a warning
  and runs on: an idle engine still ends when its stdin closes. The
  browser opener starts with `CREATE_BREAKAWAY_FROM_JOB`, so a browser
  metis starts stays open; when an outer job forbids that
  (`ERROR_ACCESS_DENIED`), it starts inside the job and such a browser
  closes with metis.
- **Own console.** duckdb.exe starts with `CREATE_NO_WINDOW`: a hidden
  console of its own. A console sends CTRL+C, CTRL+BREAK and the close
  event to every process attached to it, and duckdb.exe dies at once on
  CTRL+BREAK (exit `0xC000013A`, seen in CI) and on a closed window.
  Sharing metis's console, it would die at the same moment metis gets the
  signal: `metis serve` could report that as an engine crash, and `metis
  run` could record the script as failed with DuckDB's exit code instead
  of cancelled. Now only metis stops it. The cost is one hidden
  `conhost.exe` per engine: about 20 ms per process on the GitHub runner
  (mean 79 ms against 59 ms for `SELECT 1`, 20 runs each), so about 0.4 s
  for a run of 20 scripts.

Programs a script starts with `.shell` inherit both: they run in the
hidden console (no window, no CTRL+C from the user's console) and they
end when metis ends, also when they were started in the background
(`start /b`). On unix they keep the terminal and outlive metis.

How `metis run` cancels an engine: on CTRL+C, CTRL+BREAK or SIGTERM metis
kills each running engine at once (`exec.CommandContext`: SIGKILL on unix,
`TerminateProcess` on Windows), marks the script `cancelled` with exit
code -1, skips the rest and writes the log and report. That is the same on
both systems. On a unix terminal CTRL+C also reaches DuckDB as SIGINT, but
the kill follows at once, so DuckDB gets no time to clean up there either.
What a killed script was doing is lost as on any crash: an open
transaction in a database file is rolled back when the file is opened
next (the WAL is replayed only up to the last commit), and a file a `COPY`
was writing may be left incomplete in `data/`. Scripts that must not leave
half-written files write to a temporary name and rename at the end.

How metis ends on Windows:

| Event | Go sees | Result | Tested |
|---|---|---|---|
| CTRL+C or CTRL+BREAK in the console | `os.Interrupt` | as CTRL+C on unix: `serve` exits 0; `run` kills the running engines, exits 130 and writes the log and report | CTRL+BREAK |
| Closing the console window, logoff, shutdown | `SIGTERM` | expected: as SIGTERM on unix, `serve` exits 0. Go keeps the handler blocked until metis exits; Windows kills the process if it is not gone after about 5 s, and the engine is stopped within 2 s, before that. Anything left dies with the job | no, see below |
| `taskkill /PID` without `/F` | nothing | refused: taskkill can only close windows, and metis has none ("can only be terminated forcefully") | yes |
| `taskkill /F`, End task in Task Scheduler or Task Manager | nothing | metis is killed, no report. The job object kills duckdb.exe with it | `run`, hard kill |

The restart key works on a Windows console: `term.IsTerminal` sees the
console, and `r` and Enter arrive as `r\r\n`, which the reader trims.

`TestWindowsShutdown` (`cmd/metis`, real engine, windows_amd64 in the
release workflow) pins the "Tested" column: CTRL+BREAK to `serve` (exit 0,
UI port closed, no duckdb.exe left) and to `run` (exit 130, report status
`cancelled`, the running script `cancelled` with exit -1, the next stage
`skipped`, no duckdb.exe left), a hard kill of `run` in the middle of a
query (no duckdb.exe left), and the restart key typed into a real console.
An engine that ends with `0xC000013A` fails it: it got the console event
meant for metis. The test sends CTRL+BREAK with `GenerateConsoleCtrlEvent`
to metis started in a new process group; CTRL+C cannot be sent to one
process group only. `TestKillChildrenOnExit` checks the job: a child dies
with metis, the browser opener does not (skipped when an outer job forbids
breakaway).

The closed console is not tested: there is no API to send
`CTRL_CLOSE_EVENT`, and posting `WM_CLOSE` or `SC_CLOSE` to the console
window does nothing on the GitHub runner, where a new console is a
pseudo console (window class `PseudoConsoleWindow`). Its row describes
what Go and Windows document, not a measurement.

### Limits of this mode

- One DuckDB process serves all UI requests. On v1.5.6 httpserver served
  them one at a time (measured in M0: four parallel requests took four
  times as long as one); on 2.0.1 with the Query.Farm build they run
  concurrently (`SELECT 1` answers in under 1 ms while a 12 s query runs).
  Session state (`SET`, temp tables) is shared across requests.
- Closing a tab or pressing cancel in the UI aborts the HTTP request only.
  The query keeps running in the engine, and aborted queries pile up. The
  only real cancel is restarting the engine process (`r` and Enter in the
  terminal of `metis serve`).
- httpserver holds the whole result in memory before it answers, outside
  `memory_limit`: no error, no spill. Duck-UI sends the query text
  unchanged, with no `LIMIT`, and a result above roughly 500 MB of JSON
  cannot be held by the browser either (Duck-UI then reports "0 rows
  returned" instead of an error). The `/api/` proxy runs a single SELECT
  with a row limit (default 100000) and cuts responses above a byte cap
  (default 256 MB); both return an error that says to add `LIMIT` or use
  `COPY TO`. Other statements (`PIVOT`, `EXPLAIN`, several statements)
  have only the byte cap. The memory watchdog (see `metis serve`, step 8)
  restarts the engine when a result still grows too big, for example a
  wide one under the row limit.
- Reload with a live log is a `metis run` feature, not a UI feature. Duck-UI
  is for querying, browsing results and exporting.
- The UI's file features operate on its in-browser WASM engine, not on the
  server's `data/`. Server files are reached through SQL
  (`FROM 'data/raw/x.parquet'`, `glob('data/**')`).
- The UI waits for the whole catalog before it can be used, and the
  catalog costs one request per table. See below.

### Catalog load time

Measured for issue #11 with `scripts/bench-catalog.mjs` (headless Chrome
against a real `metis serve`). Duck-UI v2.4.0 loads the catalog of the
metis connection like this (`fetchExternalDatabases` in upstream
`src/services/duckdb/externalConnection.ts`, unchanged on `main` on
2026-10-17):

1. `SHOW DATABASES`;
2. per database, `SELECT table_schema, table_name FROM
   information_schema.tables WHERE table_catalog = ...`;
3. per table and view, `DESCRIBE "db"."schema"."table"`.

Each step awaits the one before, so requests never overlap (httpserver
would serialize them anyway). On connect, Duck-UI keeps `isLoading` on
until all of it is done: the workspace shows a spinner and nothing can be
typed until the last `DESCRIBE` returns. After that, queries are as fast
as without the catalog. Duck-UI loads the whole catalog again after any
query that starts with `CREATE`, `ALTER`, `DROP`, `ATTACH`, `DETACH`,
`INSTALL` or `LOAD`; that reload runs in the background and queries
interleave with it (about 110-150 ms per query in all runs, the same as
idle). There is no setting to limit or defer it: the only catalog-related
`window.env` key, `DUCK_UI_EXTERNAL_DATABASE_NAME`, sets the default
database name and nothing else.

Setup: 2026-10-17, Apple M5 Pro (18 cores, 48 GB), macOS, Chrome headless,
DuckDB v1.5.6, mssql `d35b617`, httpserver `ff40b66`. SQL Server 2022 in
Docker under x86 emulation (amd64 image on arm64), so its per-query cost is
higher than on a real server. Every database has N tables in five schemas
(`dbo`, `sales`, `hr`, `ops`, `fin`), 5 to 30 columns each (18 on
average), primary keys, plus 10 views. The DuckDB and SQLite files hold the
same tables (SQLite with the schema as a name prefix). One run per cell;
two full runs a few hours apart differed by less than 5 %.

Time from `metis serve` start until the UI is usable: the explorer entry
of the database counts all its tables and lists a row for each, and a
query can be typed (Duck-UI shows the connection as current at the same
moment). A `MutationObserver` in the page notes it, so the measurement
does not scan the page while it loads. The engine itself is ready in
0.1-0.6 s in every case.

| Tables + 10 views | DuckDB file | SQLite file | SQL Server, warm | SQL Server, cold |
|---|---|---|---|---|
| 100 | 0.8 s | 0.8 s | 1.0 s | 3.2 s |
| 1000 | 1.4 s | 4.8 s | 3.5 s | 26.3 s |
| 5000 | 4.4 s | 103 s | 17.8 s | 124 s |
| 5000, `schema_filter` keeps 2 of 5 schemas | | | | 49 s (2010 tables) |

Cold means SQL Server's plan cache is empty (a fresh server, or `DBCC
FREEPROCCACHE`); warm is a second start against the same server. The
difference is one query per `DESCRIBE`: the mssql extension looks up the
table's primary key with a query that has the table name as a literal, so
SQL Server compiles a new plan for every table (about 20 ms each here, 0.4
ms to run). `mssql_preload_catalog()` in `sources.sql` does not avoid it
(measured: 123 s cold at 5000). Within one engine process the answers are
cached, so the reload after a `CREATE` takes 3 s at 5000 tables on SQL
Server, the same as on a DuckDB file. SQLite has no such cache: every
`DESCRIBE` rereads the schema, so its cost grows with the table count (20
ms per table at 5000, 1.2 ms at 100) and the reload takes as long as the
first load (100 s at 5000).

Where the time goes at 5000 tables, the same work in one `duckdb` CLI
process, without the UI:

| Source | `information_schema.tables` + 5010 `DESCRIBE` | one `duckdb_columns()` query |
|---|---|---|
| DuckDB file | 0.64 s | 0.06 s |
| SQLite file | 94.9 s | 1.5 s |
| SQL Server, cold | 107.8 s | 3.4 s |

So the UI and HTTP path adds about 0.65 ms per request: on a DuckDB file
the last of 5010 `DESCRIBE`s answers 3.9 s after `metis serve` starts,
against 0.64 s for the same work in the CLI, and the requests spend 2.5 s
in total between the browser sending them and the answer arriving. That is
small next to the source's own cost per `DESCRIBE`, and one query for all
columns would cut the worst case from two minutes to a few seconds.

Recommendation:

- Up to about 1000 tables in a local file nothing needs doing (1.4 s on
  DuckDB, 4.8 s on SQLite). On SQL Server, 1000 tables take 3.5 s warm but
  26 s cold under emulation; a real server compiles faster, but expect
  seconds to tens of seconds after a server restart.
- For larger SQL Server databases, give `metis serve` its own sources file
  (`sources.ui.sql`, `metis serve -env ui`) that attaches only the schemas
  the UI needs: `schema_filter` and `table_filter` are regex ATTACH (or
  secret) options of the mssql extension. They hide the rest from queries
  too, not only from the explorer (checked: `FROM bench.hr.t00002` fails
  with "schema hr does not exist"), which is why they do not belong in the
  `sources.sql` that `metis run` uses. Start time scales with the tables
  that stay visible. Documented in the README.
- Big SQLite catalogs are slow in the UI whatever metis does; copy what is
  needed to Parquet with `metis run`.
- The real fix is upstream in Duck-UI: one `duckdb_columns()` query per
  connection instead of one `DESCRIBE` per table, and not blocking the
  workspace while the catalog loads. No metis code change: answering
  Duck-UI's catalog queries in the `/api/` proxy, or patching the bundle,
  would tie metis to Duck-UI's exact SQL text.

## metis-automation

The optional second program (`cmd/metis-automation`) that starts tasks
through `metis run` at planned times. The concept, with the parts that are
not built, is [automation.md](automation.md). Built so far: reading and
checking its two files (#176), running the tasks of a workspace (#184),
keeping their run history (#188), noting each running run (#192), deleting
old logs (#189), locking the workspace (#190), ending the runs that a killed
metis-automation left (#198), running several workspaces (#202), limiting the
tasks that run at once (#203), running a command when a task fails (#204),
the state of all tasks for other code in the process (#211), the page that
shows it (#212), a page per task with its run history and logs (#213) and the buttons
that run a task now (#214), stop it (#221), and disable and enable it (#224, #215).
`scripts/build.sh` does not build it, so it is not in the release zip.

```
metis-automation check [-dir <automation folder>]      # default: the current folder
metis-automation run   [-dir <automation folder>]
```

| Package | Role |
|---|---|
| `internal/automation` | reads and checks the files (`ReadConfig`, `ReadTasks`), works out planned times and retry waits (`schedule.go`), starts the workspaces and shares the places of `max_running` among them (`workspaces.go`), decides when each task starts (`scheduler.go`), runs the failure command (`failure.go`), lets other code read the state of all tasks (`status.go`), disables and enables tasks (`disabled.go`), keeps the run history (`history.go`) and a note of each running run (`running.go`), deletes old runs (`deletion.go`), locks the workspace (`lock.go`) |
| `internal/metisrun` | finds metis, runs one `metis run`, limits its time and ends it with its DuckDB processes; does the same for the failure command (`RunCommand`) |
| `internal/screen` | serves the page with the state of all tasks, and for each task its run history and logs, and takes "run now", "stop", "disable" and "enable" from a person, see [Screen](#screen) |

### metis-automation check

`check` reads `automation.toml` in the folder and the `tasks.toml` of every
workspace it lists. It prints one line per valid file and one `error:` line
per problem, all on stdout:

```
automation.toml: ok, 2 workspace(s)
workspace "shop": ok, 3 task(s)
error: workspace "erp": /srv/etl/erp/tasks.toml: task "load": every is 1s, the shortest interval is 5s
```

| Code | When |
|---|---|
| 0 | every file is valid |
| 1 | at least one error, also when a file or a workspace folder is missing |
| 2 | unknown command, flag or argument |

### metis-automation run

`run` runs the tasks of every workspace in `automation.toml` and serves the
[screen](#screen) until CTRL+C or SIGTERM. It then starts nothing more, stops the running tasks of all workspaces
and exits when they have ended.

| Code | When |
|---|---|
| 0 | stopped by a signal, whatever the results of the tasks were |
| 1 | an error at the start: an invalid or missing `automation.toml`, no workspace in it, no metis found, the port of the screen is taken, or none of the workspaces can start, see [Several workspaces](#several-workspaces) |
| 2 | unknown flag or argument |

An error at the start is one or more `error:` lines on stderr, and no task has
started then. The files are read once; a change needs a restart.

Every start and every result is one line on stdout with the local time and the
name of the workspace:

```
2026-12-24 20:33:39 shop: 2 task(s), run with /opt/metis/metis
2026-12-24 20:33:39 shop: load: first run at 2026-12-24 20:33:44
2026-12-24 20:33:39 shop: report: first run at 2026-12-25 04:00:00
2026-12-24 20:33:44 shop: load: started
2026-12-24 20:34:01 shop: load: ok after 17.157s, 3 planned run(s) skipped
2026-12-24 20:34:04 shop: load: started
2026-12-24 20:34:05 shop: load: failed after 98ms (exit code 1), retry 1 of 2 in 2s, last line: 20:34:05 metis: run run-20261224-203405 failed in 26ms, report logs/run-20261224-203405.json
2026-12-24 20:34:07 shop: load: started, retry 1 of 2
2026-12-24 20:34:08 shop: stopping 1 running task(s)
2026-12-24 20:34:08 shop: load: stopped after 1.02s, last line: 20:34:08 metis: run run-20261224-203407 cancelled in 960ms, report logs/run-20261224-203407.json
```

- The results are `ok`, `failed`, `timed out` and `stopped`. For all but `ok`
  the line ends with the last line `metis run` printed: its report, or the
  reason why it did not start a script. These lines are for people and are not
  a [stable interface](#stable-interface).
- Besides CTRL+C and SIGTERM, SIGHUP (the terminal was closed) and, on macOS and
  Linux, a line that cannot be written because nobody reads stdout any more stop it
  too. They would otherwise end metis-automation alone and leave its tasks running.
  The signal SIGPIPE itself is dropped: on Linux it also comes when a browser closes
  its connection to the screen too early.
  SIGHUP and SIGINT stay ignored when they are at the start: `nohup` ignores
  SIGHUP, and a script ignores SIGINT for a program it starts with `&`, so
  that CTRL+C reaches only the program in the foreground. A second CTRL+C does nothing: a task
  that does not end is killed after 10 seconds anyway.

`RunWorkspace` in `scheduler.go` is one loop that owns the state of all tasks of
a workspace.
Each run is a goroutine that reports back when it has ended.

- A planned time puts the task into the queue of all workspaces, see
  [Limit of running tasks](#limit-of-running-tasks). When the task is running or
  already in the queue, the planned time is only counted, and the next result line
  names the count.
- A task leaves the queue when it gets a place and no other task with its
  `exclusive` name is running in its workspace.
- A failed or timed out task waits for its retry outside the queue, so it holds
  nothing. The next planned run replaces a retry that has not started, also one
  in the queue.
- Planned times follow the clock of the server. The loop looks at it at least
  once a second, because a timer does not notice that the clock was set. When it
  was set back or forward by more than one interval, or by more than 12 hours
  for `daily_at`, the task is planned again from the new time and a line says
  so. After a smaller change forward over a planned time the task runs at once.
  The wait of a retry does not depend on the clock.

- Lines are written by a goroutine of its own, so the tasks go on when stdout is
  blocked, for example by a selection in a Windows terminal or by `less`. Up to
  1000 lines per workspace wait. More are dropped, and a line in their place says
  how many. At a stop the program waits at most 2 seconds for the output. After a blocked output
  the lines of different workspaces can be out of order, the time in them is right.

#### Run now

`WorkspaceState.RunNow` starts a task before its planned time, for the button on the
[screen](#screen). The request goes over a channel to the loop of the workspace, which
handles it between two other events. So it never meets a planned start, a retry or the
end of a run halfway. The caller gets its answer when the new state is published.

- The task goes into the queue like a planned run, see
  [Limit of running tasks](#limit-of-running-tasks). With a free place it starts at once.
- A task that is running or already in the queue is refused and not started again. A
  planned time at the very moment of the request goes first, and the request is refused.
- A waiting retry ends, and the run by hand starts as attempt 1 with all retries of the
  task. So does a retry that is already in the queue. It keeps its turn there.
- The failure command does not run for the retry that was replaced, unlike when a planned
  run replaces it: a person already takes care of the task. It runs when the last retry of the
  run by hand has failed.
- The planned times stay. One that comes while the run by hand is going on or in the queue
  is skipped and counted, and the next planned run replaces its waiting retry.
- The `planned` time of such a run, in the history and for the failure command, is the
  moment of the request. Nothing else tells it from a planned run. A line says
  `load: run now was requested`.
- From the moment of a stop of metis-automation every request is refused.

#### Stop a task

`WorkspaceState.Stop` stops one task, for the other button on the [screen](#screen). The
request takes the same way to the loop as [Run now](#run-now). What it does depends on
the phase of the task:

| Phase | Effect |
|---|---|
| `running` | the run ends as at its timeout: it is asked to end and killed after 10 seconds, see [Running one metis run](#running-one-metis-run). Its result is `stopped` |
| `queued` | the task leaves the queue and does not start (`workspaceQueue.remove`). A place that it got in the same moment goes to the next task. There is no entry in the history, because there was no run |
| `waiting for a retry` | the wait ends, and there are no more retries |
| `waiting` | refused, there is nothing to stop |

- After it there is no retry, and the failure command does not run, also not for the failed
  run whose retry was stopped. The task does not count as reported, so the next failure is.
- The planned times stay. One that comes while the run is ending is skipped and counted.
- Each run has a context of its own, which the stop cancels. The answer does not wait for
  the end of the run. Until then the task is `running` and `Stopping`, and it holds its
  place. A second stop changes nothing and is no error.
- A run can end by itself just before it is asked to. It then keeps its real result, `ok`,
  `failed` or `timed out`, but there is still no retry and no failure command.
- A planned time at the very moment of the request comes after it, unlike with "Run now":
  the stop ends what was there before, and then the planned run starts.
- A line says `load: stop was requested`, and for a task without a run also what ended and
  when the next run is.
- From the moment of a stop of metis-automation every request is refused. The running tasks
  are then being stopped anyway.

#### Disable and enable a task

`WorkspaceState.Disable` keeps a task from starting at its planned times until
`WorkspaceState.Enable`, also after a restart. The requests take the same way to the loop as
[Run now](#run-now), but the answer comes only when the change is stored in
[disabled.json](#disabled-tasks). What disabling does depends on the phase of the task:

| Phase | Effect |
|---|---|
| `running` | the run ends by itself and has no retry. When it fails, the failure command runs, because nobody tries it again |
| `queued` | the task leaves the queue as with [Stop a task](#stop-a-task), also when a person asked for the run. The failure command does not run |
| `waiting for a retry` | the wait ends, there are no more retries, and the failure command does not run |
| `waiting` | only the planned runs are off |

- "Run now" runs a disabled task once. It has no retries, a failure runs the failure command, and
  the task stays disabled. Whether a failed run gets a retry is decided at its end: when the
  task was enabled meanwhile, it does.
- The plan of a disabled task goes on, so `Next` is the next start if the task is enabled before.
  A time that passes does not count as skipped. After enabling, the task waits for its next
  planned time. One at the very moment of the request is not caught up.
- The change is written by a goroutine of its own (`storeNextChange`), and the loop goes on.
  Until the write has ended the task is as before, so it can still start. Only then
  `finishChange` changes the state, publishes it and answers. When the write fails, the caller
  gets the error and nothing has changed.
- Changes are stored one after another, each from the result of the one before. While a disk
  hangs, the callers wait as long as it does, but no task.
- To disable a disabled task or to enable an enabled one is no error and writes nothing.
- A line says `load: disabled` or `load: enabled, next run at ...`, and at the start
  `load: the task is disabled`.
- From the moment of a stop of metis-automation every request is refused, also one that waits for
  the write of another. The write that is going on gets until the tasks have ended and 2
  seconds more. After that its caller gets `ErrStoredUnknown`: nobody knows whether the change
  is stored. With every other error nothing has changed.
- `Disable` and `Enable` have no time limit of their own. The screen has one, see
  [Disable and enable on the screen](#disable-and-enable-on-the-screen).

#### Several workspaces

`RunWorkspaces` in `workspaces.go` opens every workspace in a goroutine of its own:
it reads `tasks.toml` and takes the lock. Then it calls `RunWorkspace` for each one
that is open, without waiting for the others. So each workspace has its own loop,
lock, cleanup, history and log deletion, and an `exclusive` name counts only inside
its workspace. The workspaces share the output, on which every line is one write,
and the [limit of running tasks](#limit-of-running-tasks).

A workspace that cannot start is a warning, and the others run:

```
2026-12-24 20:33:39 erp: warning: not started: taken: a metis-automation already runs the tasks of /srv/etl/erp
```

- The reasons are: the folder is missing, `tasks.toml` is missing, not valid or has
  no tasks, another metis-automation runs the workspace, it cannot be locked,
  its [disabled tasks](#disabled-tasks) cannot be read, or an earlier entry has the same folder. The workspace is not tried again before the next start of metis-automation.
- When none can start, the reasons are `error:` lines on stderr instead, and the exit
  code is 1.
- The warnings wait until a workspace has started, because before that it is not
  known whether any can. They wait at most 5 seconds.
- A workspace that is not open after 5 seconds gets the warning `not started yet`. Its
  tasks start when the disk answers. A stop does not wait for it.
- Of several entries with the same folder only the first one in `automation.toml`
  runs. `check` does not report the others. The paths are compared as text, on Windows
  and macOS without letter case. When a link, a junction or a mapped drive leads to the
  same folder, that is not seen: the lock then decides which entry runs, which can be
  another one at each start, and the others get the warning `taken`.
- The locks of all workspaces are held until the tasks of all have ended, so that a
  metis-automation started during a stop does not get only some of them. They are then
  freed side by side, and a disk that hangs delays the end by at most 2 seconds.

#### Limit of running tasks

At most `max_running` tasks run at once in all workspaces together. `RunLimit` in
`workspaces.go` has the free places and one queue for all workspaces. Each loop puts
its due tasks into it and starts those that got a place. A place that becomes free
wakes the loop of the workspace whose task gets it.

- A free place goes to the task that has waited longest, whatever its workspace is.
  A task whose `exclusive` name is in use is passed over and keeps its turn.
- A task gets its place and its `exclusive` name together, so one that waits for the
  name holds no place.
- A task is in the queue at most once. Its other planned times are only counted. A
  planned run that replaces a retry in the queue keeps the turn of the retry.
- A run holds its place until no process of it is left, whatever its result is. So a
  run that hangs keeps other tasks waiting, also those of other workspaces, until its
  `timeout` ends it. A process that the system cannot kill, for example because its
  disk hangs, holds the place until it is gone.
- At a stop a workspace takes its tasks out of the queue. A place that one of them
  got and did not use goes to the next task.
- No line says that a task waits: the time of `started` shows it.

#### Failure command

`failureReporter` in `failure.go` runs the `[on_failure]` command of `automation.toml`
when a task has failed or timed out and no retry is left. What it means for a user
and which variables the command gets is in [Failures](automation.md#failures).

- The loop of a workspace decides it in two places: `finish`, when there is no retry,
  and `queuePlanned`, when a planned run replaces a retry that has not started. In the
  second case the command starts at that planned time, with the values of the run that
  failed.
- Each task has a flag that it was reported, which an `ok` run clears. It is only in
  memory. The command itself is the same for all workspaces.
- The command runs in a goroutine of its own, after the run has given back its place,
  so it holds no place of `max_running` and no `exclusive` name. When a task becomes
  `ok` and fails again within a minute, two commands can run at once.
- `metisrun.RunCommand` starts and ends it like a `metis run`, see
  [Running one metis run](#running-one-metis-run). After 60 seconds it is asked to
  end, and killed 10 seconds later. What it left running in the background is killed
  too, also after a success.
- A stop asks a running command to end at the same time as the tasks and waits for it.
  A message that was not sent by then is lost, and a warning says so. A stop starts no
  command, also not for a run that fails during it.
- The time limit and the stop work only once the command has started. When the disk of
  the automation folder or of the program hangs, the start hangs too. A stop then waits
  at most 20 seconds after the last task has ended and gives up with a warning. On
  macOS and Linux the command can still start later, when the disk answers.
- After SIGKILL of metis-automation on macOS and Linux a running command goes on
  without a time limit. There is no note of it, so the next start does not end it.

When anything goes wrong, a line says so, with the last line the command printed:

```
2026-12-24 20:34:09 shop: load: warning: failure command: failed after 1.204s (exit code 1), last line: message not sent: Unable to connect to the remote server
```

#### Reading the state of the tasks

`Status` in `status.go` is for code in the same process that shows the tasks, which is
the [screen](#screen). The caller makes it with
`NewStatus(config)` and gives it to `RunWorkspaces`. `Workspaces()` can then be
called at any time from any goroutine, also before the start and after the end.

- The loop of a workspace publishes a new copy of its state before each wait, and
  after each run that ends during a stop. It replaces an atomic pointer, and a reader
  loads that pointer and copies what it finds. So neither waits for the other, and a
  disk that hangs or a slow reader delays nothing.
- The tasks of one workspace are all from the same moment. Two workspaces are not,
  because each has its own loop.

A workspace (`WorkspaceState`) is in one of three situations:

| `Started` | `Err` | Meaning |
|---|---|---|
| false | none | it is being opened or cleaned up, or its disk hangs |
| false | the reason | it cannot start, for example `taken: ...` or the errors of `tasks.toml` |
| true | none | `Tasks` has all its tasks |

`Path` is the folder of the workspace, for `ReadHistory` and `OpenRunLog`. `RunNow`
starts a task, see [Run now](#run-now), and `Stop` stops one, see
[Stop a task](#stop-a-task). `Disable` and `Enable` are in
[Disable and enable a task](#disable-and-enable-a-task). All four are nil until `Started`.

What a task (`TaskState`) has:

| Field | Meaning |
|---|---|
| `Phase` | `waiting`, `queued`, `running` or `waiting for a retry`. A retry that the next planned run will replace is not waited for, so the phase is `waiting` |
| `RunningSince` | the start of the run that is going on |
| `RunningLog` | the log of that run, as `log` in the history. It is empty until `metis run` has printed its first line |
| `Stopping` | a person has stopped that run, and it has not ended yet |
| `LastStart`, `LastDuration`, `LastResult` | the last run that has ended. The results are those of the history |
| `Next` | the next planned start, without retries |
| `Skipped` | the planned runs skipped since the start of metis-automation. The count in a result line is only that since the last result |
| `Missed` | a planned time passed while metis-automation was down. It is false again when a run starts, and for a task that was disabled at the start |
| `Disabled` | a person has disabled the task, so it does not start at its planned times. It can still run, see [Disable and enable a task](#disable-and-enable-a-task) |

- After a start the last runs come from `history.jsonl`. It is read in the background,
  and before the first [deletion of old runs](#deletion-of-old-runs), which can remove
  the entry. Until it is read, a task has no last run. A run that has ended since the
  start is not replaced. When the history cannot be read, `HistoryErr` says why.
- An entry that starts after the start of metis-automation is ignored. It was written
  while the clock of the server was ahead, and would hide all later runs.
- A run is missed when the first planned time after the end of the last run is not
  after the start of metis-automation. This uses the `tasks.toml` of today. A planned
  time that passed during the last run was skipped, not missed. For a `cut off` run the
  time after its start counts, because its end is not known. For the same reason it
  has no duration.
- The plan of an earlier metis-automation is not stored. With `every`, `Missed` counts on
  from the last run, although each start plans again from its own time. So it can be
  true too early: with `every = "1h"`, a last run at 10:00 and a restart at 10:30, the next
  run is planned for 11:30. After another restart at 11:10 the run of 11:00 counts as missed.
  After a run by hand it counts on from the moment of the request, so a run missed soon
  after that can go unnoticed.
- When a task was disabled and enabled again is not stored either. So after a restart
  between enabling a task and its next run, the times at which it was disabled count as missed.
- A task without an entry in the history has no last run and is never missed. That is
  also so when its last entry was deleted at an earlier start.

#### Screen

`screen.Start` in `internal/screen` serves the page of all tasks and a page per task on
`127.0.0.1`, at `port` of `automation.toml`. `run` calls it before it opens a workspace and stops it after the
last task has ended, so the page of all tasks also shows the tasks that are still stopping.

When the port is taken, no task starts and the exit code is 1:

```
error: port 8080 is taken by another program; set another port with the key "port" in /srv/etl/automation.toml
```

`listen` first tries to connect to the port. On macOS a program that listens on all
addresses does not stop another one from opening the same port on `127.0.0.1`, and
would then lose its local clients.

| Path | Answer |
|---|---|
| `/` | the page of all tasks, with its style and script in it (`page.html`), so it needs no other file |
| `/tasks` | only the part with the tables, for the refresh |
| `/task?workspace=<name>&name=<task>` | the page of one task, see [Page of a task](#page-of-a-task) |
| `/log?workspace=<name>&task=<task>&file=<log>` | the text of one log, see [Logs on the screen](#logs-on-the-screen) |
| `POST /run?workspace=<name>&name=<task>` | starts the task, see [Run now](#run-now): 204, or a reason as text with 404 (no such task, or its workspace has not started) or 409 (the task is running or queued, or metis-automation is stopping) |
| `POST /stop?workspace=<name>&name=<task>` | stops the task, see [Stop a task](#stop-a-task), with the same answers; 409 means that there is nothing to stop, or metis-automation is stopping |
| `POST /disable?workspace=<name>&name=<task>`, `POST /enable?...` | disables or enables the task, see [Disable and enable on the screen](#disable-and-enable-on-the-screen), with the same answers; 409 means that nothing has changed, 504 that this is not known |

- Each workspace has a heading and a table with the columns task, state, last start,
  last duration, next start, skipped runs and action. One that did not start has the reason
  instead of the table. The values are those of
  [Reading the state of the tasks](#reading-the-state-of-the-tasks). The name of a task
  is a link to its page.
- Under the phase of a task its state has the result of the last run and whether a
  planned run was missed. Last start and last duration are those of the last run that
  has ended; the start of a run that is going on is in the state.
- The state of a disabled task begins with the mark `disabled`, and its next start is `-`. Its
  phase follows only while "Run now" or an earlier start has it queued or running.
- The script asks for `/tasks` 2 seconds after each answer and replaces the tables when
  they have changed. When there is no answer, an error or nothing for 5 seconds, the
  page says that metis-automation does not answer and how old the tables are, and greys
  them out. It goes on asking, so it recovers by itself after a restart.
- The actions of a task are the buttons "Run now", "Stop", "Disable" and "Enable". "Run now" is disabled while the
  task is running or queued. "Stop" is disabled while it only waits for its planned time, and
  while its run is already being stopped, which its state then says. Of "Disable" and "Enable"
  the one that would change nothing is disabled. The page refreshes
  right after the answer, and a refusal is shown above the tables.
  A refresh keeps the focus on a button, and waits while a button is held down. Otherwise
  the click would be lost. The answer of an older refresh never replaces that of a newer one.
- `/run`, `/stop`, `/disable` and `/enable` are the only paths that change something, see
  [Check of changing requests](#check-of-changing-requests). The others answer only `GET`
  and `HEAD`.
- `guard` is around all routes. It answers 403 to a `Host` other than `127.0.0.1`,
  `localhost` or `[::1]`, on any port, as `metis serve` does (see
  [Security model](#security-model)), and sets the headers that keep other web pages
  from reading or framing the page.
- There is no login: every person logged in to the server can read the
  names, the times, the reasons and the logs, and run, stop, disable or enable a task. Names and reasons are escaped by `html/template`,
  and the Content-Security-Policy runs only the script with the nonce of the response.
- When the screen ends by itself, a `warning:` line on stderr says so and the tasks run
  on.

##### Disable and enable on the screen

The answer comes when the change is stored, so it depends on the disk of the workspace.
There are three outcomes, and the page shows the reason of the last two above the tables:

| Outcome | Answer |
|---|---|
| stored | 204, and the tables show the new state |
| not stored, nothing has changed | 409, `load was not disabled: the change could not be stored: <error>` |
| not known | 504, `load: the disk did not answer within 10s, so it is not known whether the change is stored. The table shows the state of the task.` |

- `storeChange` gives up after 10 seconds, but it cannot take the change back. When the disk
  answers later, the change is stored or fails as always. The refresh goes on all the time, so
  the tables then show a stored change. The reason of a late failure is not shown anywhere.
- While a change that was given up still waits, every other change of a task in that workspace
  is refused at once with 409, `an earlier change in this workspace still waits for the disk and can
  still be stored`. It would only wait behind the first one, and each click would leave one more
  goroutine.
- Before the 10 seconds are over, at most 2 changes of a workspace wait, and at most 3 of all
  workspaces together. One more is refused at once with 409 too. Each waiting request holds a
  connection, and a browser opens only 6 to one address. Without the limit, clicks on 6 tasks
  would stop the refresh, and the page would say that metis-automation does not answer. The limit for all is needed
  because several workspaces can be on the same disk. That of a workspace is smaller, so that one
  disk that hangs leaves a place for the others. On a disk that works, a change takes
  milliseconds, so quick clicks on several tasks are all stored.
- "Run now" and "Stop" do not need the disk and work all the time, in every workspace.
- A stop of metis-automation can also leave it open whether a change is stored
  (`ErrStoredUnknown`). That is the 504 too.
- 10 seconds is also the `WriteTimeout` of the server, so `changeTask` sets a new write limit
  before it answers. The page waits 15 seconds for the answer to a button.
- They are two buttons and not one that changes its text, because the second click of a
  double click would then undo the first.
- A workspace whose `disabled.json` could not be read at the start has no table but the
  reason, `Not started: read the disabled tasks: ...`, see [Disabled tasks](#disabled-tasks).

##### Check of changing requests

A web page from another site, open in the same browser, can send requests to the screen
too. So `guard` refuses every request other than `GET` and `HEAD` with 403 unless both of this
is so (`checkChange`):

1. `Origin` is the address of the page itself, `http://` and the `Host` of the request.
   Browsers send it with every such request, and a page cannot change it.
2. The header `X-Metis-Automation-Token` has the token of this start. Another page cannot
   read it, and the browser does not even send the request with this header without a
   permission that the screen never gives.

- The check comes before the routes, so a path that is added later has it too. A new
  change must not be a `GET`.
- The token is random and new at each start. It is sent with the tables and not with the
  page around them, so a page that is still open after a restart gets the new one with its
  next refresh.
- The check is not a login. A program on the same machine can read the token from the page
  and send any `Origin`.

##### Page of a task

The page has the ended runs of the task from `history.jsonl`, the one that started last
first: planned time, start, duration, attempt, result and a link to the log. Above them
is the start of the run that is going on, with a link to its log.

- The history is read for each request. When that fails, the page says why instead of
  the table. A line that `ReadHistory` cannot read is left out.
- All entries of the history are shown. How many there are depends on the keep times, see
  [Deletion of old runs](#deletion-of-old-runs).
- The duration of a `cut off` run is `unknown`, because its end is not known.
- A run that has just ended is on the page when its entry is in the history, usually
  within a second.
- The page does not refresh itself.
- The names are in the query and not in the path, because a task name can have any
  character, also `/` and `..`.
- Reading the disk of a workspace is given up after 5 seconds (`readDisk`), and the page
  says so. The tasks never wait for a page.
- At most 8 requests read the disk of one workspace at once, others wait for their turn
  within the 5 seconds. While a read still hangs, the next requests for that workspace
  get the message at once. Without this each request would leave a thread that hangs,
  and Go ends the process at 10,000 threads. Logs are read under the same rule, piece
  by piece, and a browser that is slow to take a piece holds no place.
- Each piece of 32 KiB of an answer has 10 seconds, so a long history and a large log also
  get through a slow SSH tunnel.

##### Logs on the screen

A log opens only when all of this is so:

1. `file` is exactly the `log` of an entry of this task in the history, or the
   `RunningLog` of the task. A request cannot name another file.
2. It is `logs/run-<ts>.log`, the name that `metis run` gives (`OpenRunLog`). Anybody
   who can write into the workspace can change the history, so its names are not
   trusted either.
3. It is a regular file in `logs`. A link with such a name is refused. `logs` itself may
   be a link, as in the deletion of old runs.

- The answer is `text/plain` with `nosniff`, so a browser never renders a log as HTML.
- The log is copied in pieces and never as a whole in memory. When the disk hangs in the
  middle, the answer ends there and the browser sees that it is not complete.
- The log of a run that is going on is shown up to the moment of the request.
- Otherwise a page has the reason: the log has been deleted, no run of the task has it
  (also when its old entry was deleted with it), the history cannot be read, or the log
  cannot be opened.

### State in .automation/

`metis-automation run` keeps its state in `<workspace>/.automation/`. The folder
is made at the start of `run`, never by `check`.

| File | Content |
|---|---|
| `lock` | empty; locked while metis-automation runs the workspace, see [Lock of a workspace](#lock-of-a-workspace) |
| `history.jsonl` | the run history: one JSON object per ended run, oldest first |
| `history.jsonl.new` | the next history while old entries are removed, see [Deletion of old runs](#deletion-of-old-runs) |
| `disabled.json` | the names of the disabled tasks, see [Disabled tasks](#disabled-tasks) |
| `disabled.json.new` | the next `disabled.json` while it is being written |
| `running/<start>-<number>.jsonl` | the note of one running run, see [Notes of running runs](#notes-of-running-runs) |
| `.gitignore` | `*`, so the folder stays out of git whatever the `.gitignore` of the workspace says |

A line of the history, here on several lines:

```
{"task":"load","planned":"2026-12-24T20:33:44+01:00",
 "start":"2026-12-24T20:33:44.512+01:00","end":"2026-12-24T20:34:01.669+01:00",
 "attempt":1,"result":"ok",
 "log":"logs/run-20261224-203344.log","report":"logs/run-20261224-203344.json"}
```

- `attempt` is 1 for the planned run, or a run by hand, and one more for each retry. A retry keeps
  the `planned` time of the run that failed.
- `result` is `ok`, `failed`, `timed out`, `stopped` or `cut off`. A `metis run`
  that could not be started is `failed`, with the same start and end. `cut off` is
  a run that metis-automation could not finish, see
  [Cleanup at the start](#cleanup-at-the-start).
- `log` and `report` are relative to the workspace. A file that does not exist
  has no key: a killed `metis run` leaves no report, and one that got bad
  arguments leaves neither. The names come from the first line `metis run`
  prints, because the last one is missing after a kill.
- Every entry is flushed to the disk. A crash in the middle of a write leaves a
  cut line. The next write starts a new line after it, and `ReadHistory` leaves
  out lines it cannot read, so only the entry being written is lost.
- The history is written by a goroutine of its own, so the tasks do not wait for
  the disk. An entry that cannot be written is lost, and a line says so:
  `shop: load: warning: run is missing in the history: <error>`. When the disk hangs,
  up to 1000 entries wait, and a stop waits for them at most 2 seconds.
- A run that is going on when metis-automation is killed gets its entry at the
  next start, from its note.

#### Lock of a workspace

Only one `metis-automation run` at a time can run a workspace. `LockWorkspace`
locks the file `lock` (`flock`, on Windows `LockFileEx`) before anything else in
`.automation/` changes, and holds it until the tasks of all its workspaces have ended. A second one
changes nothing there and does not start this workspace, see
[Several workspaces](#several-workspaces). When it has no other, it exits with code 1:

```
error: workspace "shop": taken: a metis-automation already runs the tasks of /srv/etl/shop
```

- A second start with the same automation folder does not get that far: the port of the
  [screen](#screen) is taken.
- Only the lock counts, not the file, which stays there. The system frees the lock
  when the process ends, also after a SIGKILL or a crash of the server.
- `metis run` and DuckDB do not inherit the lock. So after a SIGKILL of
  metis-automation the workspace is free, although on macOS and Linux its runs can
  still go on. The next metis-automation ends them, see
  [Cleanup at the start](#cleanup-at-the-start).
- When the lock cannot be taken for another reason, for example because
  `.automation/` is not writable, the workspace does not start either.
- The file must not be deleted while metis-automation runs: a second one would
  make and lock a new file.

#### Disabled tasks

`disabled.json` has the names of the tasks that a person has disabled:

```json
{"disabled":["load"]}
```

- `openWorkspace` reads it once, after it has the lock. Without the file no task is disabled.
- When it cannot be read, or is not such a list, for example because it is empty, no task of the
  workspace starts: one of them could be a disabled one. The reason is in `WorkspaceState.Err`
  and in a warning, see [Several workspaces](#several-workspaces). Repair or delete the file and
  start metis-automation again. Runs that an earlier metis-automation left are not cleaned up
  until then.
- A change goes to `disabled.json.new`, which is flushed and then renamed. A crash or a full
  disk leaves the old or the new file, both complete. `renameStateFile` replaces the file also
  while another program reads it. On Windows that program must have opened it with
  `FILE_SHARE_DELETE`, otherwise the change fails and the caller gets the error.
- A name that is not in `tasks.toml` stays in the file. So a task that is taken out of
  `tasks.toml` for a while is still disabled when it comes back.

#### Deletion of old runs

`metis-automation run` deletes the log, the report and the history entry of a run
when its `end` is longer ago than `keep_successful_logs` (result `ok`) or
`keep_other_logs` (every other result, also `cut off`) of `automation.toml`. It does so right
after the start, when the last runs have been read from the history, and then every hour, in a goroutine of its own. So a file can stay
up to an hour longer.

- Only files that the history names are deleted, and only when the name is one
  that `metis run` gives: `logs/run-<ts>.log` or `logs/run-<ts>.json`. A link or a
  folder with such a name stays. `logs` itself may be a link, `metis run` then
  writes there too.
- The report goes first and the log last. As long as the log exists, `metis run`
  gives its name to no other run.
- An entry stays until its files are gone, so the next try is an hour later. All
  failures of one try are one line: `shop: warning: old logs not deleted, next try in
  1h0m0s: 3 run(s), the first one: logs/run-20261224-203344.log: <error>`. A file
  that is already gone is no error.
- A line of the history that cannot be read, or that has no `end`, stays as it is.
  An `end` in the future is not old. The clock of the server decides: when it is
  wrongly set forward by a month, the logs of that month are deleted.
- The lines that stay are written to `history.jsonl.new`, which then replaces
  `history.jsonl` by a rename. A crash or a full disk leaves the old file or the new
  one. Entries appended in the meantime are copied under a lock that also every
  append takes, so an append waits only for that copy and the rename.
- A page of the [screen](#screen) can read the history or a log at that moment. It takes
  no lock, because its disk can hang. Windows replaces or deletes an open file only
  when it was opened with `FILE_SHARE_DELETE`, and only with POSIX semantics. `os.Root`
  does both and `os.Open` and `os.Rename` do not, so `openHistory`, `OpenRunLog` and
  `renameStateFile` use it. On a file system without POSIX semantics, such as FAT, the
  rename fails then, and the entries go an hour later.
- A stop ends the deletion before the next file and waits at most 2 seconds for a
  disk that hangs. Entries whose files are already gone go at the next start.

#### Notes of running runs

Every run has a note, a file of its own in `.automation/running/`. It exists
before `metis run` starts and is removed when the run is in the history. So a
note that is left tells of a run that metis-automation could not finish. The next
start reads it, see [Cleanup at the start](#cleanup-at-the-start).

A line is the whole note as JSON, and the last line that can be read counts. The
last one of a run on macOS, here on several lines:

```
{"task":"load","planned":"2026-12-24T20:33:44+01:00",
 "start":"2026-12-24T20:33:44.512+01:00","attempt":1,
 "group":41873,"leader_start":"1798140824515873",
 "log":"logs/run-20261224-203344.log"}
```

- `task`, `planned` and `attempt` are those of the later history entry. `start`
  is just before the start of `metis run`.
- `group` and `leader_start` are added right after the start: the process group,
  and `metisrun.LeaderStart` of the `metis run` that leads it. A process that got
  the same number later has another start. Windows has neither key.
- `log` is added when `metis run` prints the id of the run.
- Lines are added to the file and it is never replaced, because a new file would
  not have the lock. A line that was cut off costs only what it added.

On macOS and Linux metis-automation locks the note (`flock`) and every process
of the run inherits the open file. The lock is free when the last of them has
ended. After a kill of metis-automation a note tells:

| Note | Meaning |
|---|---|
| locked | the run goes on, or a part of it: DuckDB can outlive `metis run` |
| locked, without `group` | the same; the kill came right after the start, or the disk was full |
| not locked | no process of the run is left; on Windows always, because the job object ended it |
| not locked, empty | the kill came before the start, or the disk was full |

The history can already have an entry with the same `task`, `planned` and
`attempt`: the kill came between the entry and the removal of the note, or the
note could not be removed.

A run waits for its note, but at most 1 second. Then it starts without one. While
the disk still does not answer, the next runs do not wait at all. Everything
after the start is written in the background. Whatever fails is a line, at most
one per run while it goes on, and the tasks go on:
`shop: load: warning: note of the running run: <error>`.

- A note that comes too late is removed: its run does not hold the lock, so it
  would look ended.
- On a full disk there can be a note that is locked but empty. Each later update
  tries to write everything again.
- When the history entry could not be written, the note stays, not locked. It is
  the only trace of that run until the next start.

#### Cleanup at the start

With the lock of the workspace held, and before the first deletion and the first
task, `cleanUpLeftovers` in `leftover.go` goes through the notes that an earlier
metis-automation left, the oldest first. Each run is one line:

```
2026-12-24 20:40:02 shop: load: the run of 2026-12-24 20:33:44, left by an earlier metis-automation, was still going on and is ended now
2026-12-24 20:40:02 shop: report: cut off, the run of 2026-12-24 20:31:00, left by an earlier metis-automation, had already ended
```

1. A note that is locked is a run that goes on. `metisrun.EndLeftover` ends its
   process group with SIGKILL, but only when the group is proven to be that run.
   Then the note must be free within 2 seconds, because a process can have left the
   group. A run that ends by itself in that time counts as ended too, also when it
   was not proven. On Windows no run goes on, so nothing is ended there.
2. The run gets a history entry with the result `cut off`. Its `end` is the time of
   the cleanup, because the real end of a run that ended alone is not known. The
   run itself may even have ended well, its `report` then says so.
3. When the entry is on the disk, the note is removed. After a crash between the
   two, the next start finds an entry with the same `task`, `planned`, `attempt` and
   `log`, and only removes the note. Without a `log` in one of them the other three
   decide. The `log` matters when the clock was set back over a `daily_at`: two runs
   then have the same planned time.

Whatever fails is a warning, and the tasks start:

| Case | What happens |
|---|---|
| The run is not proven to be ours, or does not end within 10 seconds | its processes and note are left alone until the next start; a second copy of the task can start |
| The history cannot be read or written | the note stays until the next start |
| The note names no run and is not locked | it is removed |
| The note names no run and is locked | it is left alone |
| The disk does not answer for 20 seconds | the cleanup is given up, the other notes stay until the next start |

- A run that was killed before its log was noted gets an entry without `log`. Such
  a log is never deleted.
- A run whose entry could not be written while metis-automation was running is
  `cut off` too, whatever its result was. The note does not have the result.
- The cleanup is a goroutine of its own, and `RunWorkspace` waits for it. A stop
  ends that wait at once, also when the disk hangs. A run that already got SIGKILL
  then gets its entry at the next start.
- A cleanup that was given up signals nothing any more: `guardKill` checks that
  under a lock right before each signal. At most the entry it was just writing
  still gets into the history, under the lock that every change of the history takes.

### Running one metis run

`metisrun.Find` takes metis from the folder of metis-automation, otherwise from
the PATH. `metisrun.Run` returns when no process of the run is left, so the next
run can open the DuckDB file.

- A stop and a timeout ask `metis run` to end (SIGTERM, on Windows CTRL+BREAK),
  so that it writes its report, and kill it after 10 seconds.
- On macOS and Linux every run is a process group. What is left of it after
  `metis run` has exited is killed.
- On Windows every run is in a job object of its own, and metis-automation is in
  one with kill-on-close, so its tasks end with it however it ends. It makes a
  console when it has none, because CTRL+BREAK needs one.
- After SIGKILL of metis-automation on macOS and Linux its tasks run on, see
  [Killing metis-automation](automation.md#killing-metis-automation), until the
  next start ends them, see [Cleanup at the start](#cleanup-at-the-start).

### Files of metis-automation

Package `internal/automation` holds the rules, `ReadConfig` for
`automation.toml` and `ReadTasks` for `tasks.toml`:

- The files are parsed with `github.com/BurntSushi/toml` into generic
  tables, and the package checks keys and types itself. Decoding into
  structs would stop at the first value of a wrong type. So all errors of a
  file come together, each with the file and the task or workspace. Only a
  TOML syntax error comes alone, because the parser stops there.
- `ReadConfig` returns the workspaces it could read together with the
  errors, so `check` still checks them. `ReadTasks` returns no tasks for a
  file with an error.
- Scripts go through `workspace.Scripts`, as in `metis run`: a script must
  exist, be inside the workspace and have a numeric prefix.

`automation.toml`:

| Key | Required | Rule |
|---|---|---|
| `version` | yes | `1` |
| `port` | no, 8080 | 1 to 65535; the port of the [screen](#screen) |
| `max_running` | no, 2 | at least 1; see [Limit of running tasks](#limit-of-running-tasks) |
| `keep_successful_logs` | no, `"24h"` | a duration, for the logs, reports and history entries of `ok` runs |
| `keep_other_logs` | no, `"720h"` | the same for all other runs |
| `[on_failure]` `command` | yes, in the table | list of texts, the program first; the table itself is optional. `check` does not look for the program. See [Failure command](#failure-command) |
| `[[workspace]]` `name` | yes | different for every workspace |
| `[[workspace]]` `path` | yes | a relative path starts at the automation folder |
| `[[workspace]]` `env` | no | the `-env` of `metis run`, with the same characters refused; `check` does not look for `sources.<env>.sql` |

`tasks.toml`, per `[tasks.<name>]`:

| Key | Required | Rule |
|---|---|---|
| `version` (top level) | yes | `1` |
| `scripts` | yes | at least one, relative to the workspace |
| `every` | this or `daily_at`, not both | a duration of at least 5 seconds |
| `daily_at` | this or `every`, not both | `"HH:MM"`, 00:00 to 23:59 |
| `timeout` | yes | a duration |
| `exclusive` | no | a name |
| `retry` | no | `count` (at least 1), `delay` and `max_delay`, all three required |

A duration is a text in Go's format above zero: `"15s"`, `"30m"`, `"1h30m"`. It
has no unit for days in either file: 30 days are `"720h"`.
A file without tasks or workspaces is valid, so the last one can be removed.

## Offline extension loading

DuckDB resolves `LOAD name` through `extension_directories`. metis sets, for
every process it starts (the path must be absolute: macOS refuses to load
an extension through a relative path):

```sql
SET extension_directories = ['<tool>/extensions', '<workspace>/extensions'];
SET autoinstall_known_extensions = false;
SET autoload_known_extensions = true;
SET http_proxy = '127.0.0.1:0';
SET temp_directory = '<workspace>/tmp';
```

`autoinstall_known_extensions = false` stops only the automatic install.
An explicit `INSTALL` (plain, `FROM core`, `FROM community`, `FORCE`, or
`FROM 'http://...'`) still downloads into the first
`extension_directories` entry, the tool folder (#103). DuckDB 2.0.1 has
no setting that blocks `INSTALL` and keeps `LOAD`:
`allow_community_extensions = false` lets `INSTALL fts` through and
refuses the shipped `mssql`, and `disabled_filesystems = 'HTTPFileSystem'`
does not cover downloads. So `http_proxy` points at port 0, where nothing
can listen: every download fails at once with `Could not establish
connection` and nothing is written, also with the network on. `https://`
repositories need `httpfs`, which is not shipped. Nothing metis ships
uses HTTP, so the proxy changes nothing else (checked 2026-12-16 from the
strings in the 2.0.1 osx_arm64 binaries, and for `mssql` by running it):
`httpserver` only listens; `excel`,
`sqlite_scanner`, `postgres_scanner` and `mysql_scanner` have no HTTP
client of their own; `mssql` fetches Azure AD tokens from
`login.microsoftonline.com` only for an `azure_secret`, and an `azure`
secret needs the `azure` extension, which is not shipped (`CREATE SECRET
(TYPE azure, ...)` fails with an autoload error). `mssql` with a given
`access_token`, SQL logins and Kerberos do not use HTTP. Shipping `azure`
later would need this checked again.
The same preamble runs in `metis run`, `metis serve` and `metis doctor`,
which closes the hole in all three. Unlike the one-way settings below,
the block holds only until SQL runs `RESET http_proxy` or `SET
http_proxy = ...` (from `sources.sql`, a `-sql` file, a run script or the
API; `TestRealLockedDown` shows it). metis does not lock it itself, as
that needs `lock_configuration = true`, which would break `-sql-after`
files that set other settings. A workspace that wants the block one-way
sets `lock_configuration = true` in a `-sql-after` file. `INSTALL` from a
local file still copies a signed extension into the folder; it is not a
download. Tests: `TestRealPreambleBlocksInstall` (`internal/engine`, skips
without network) and `TestRealLockedDown` (`internal/server`).

The second entry is the workspace's `extensions/` folder (#109), for
extensions the user copies there by hand in the same layout
`v<duckdb version>/<platform>/`. `cmd/metis` sets it (`locateEngine`,
`engine.Engine.UserExtDir`) for every engine of `metis run`, `metis
serve` and `metis doctor`; `metis version` has no workspace and no second
entry, and neither does a workspace that is the tool folder itself.
DuckDB takes an extension from the first entry that has it, so a
file there cannot replace a shipped one, and signature checks apply as
for the tool folder: a signed core extension loads without a `.info`
file, a community one needs it (see [Spike results (user extension
folder)](#spike-results-user-extension-folder)). DuckDB neither needs
nor creates the folder. Both `run` and `serve` allow these extensions;
the serve lockdown (`allow_unsigned_extensions = false`,
`allow_extension_repositories = 'forbidden'`) and the `http_proxy` block
are the same with or without them. One exception to "cannot replace":
an extension metis ships from a user-provided repository (`httpserver`)
sits under `repositories/query_farm/`, where a plain `LOAD httpserver`
does not look, so that statement loads a signed `httpserver` from the
user folder's `v<version>/<platform>/` (checked on 2.0.1 with the
community build, whose init then refuses to run). `LOAD httpserver FROM
query_farm`, which serve and doctor use, takes the tool folder's build
first, also with a copy under the user folder's
`repositories/query_farm/`; after it, a plain `LOAD httpserver` is a
no-op. Making the plain `LOAD` resolve to the shipped file would need a
second copy at `v<version>/<platform>/` in the tool folder (a build
change), so doctor reports such a user file as a problem instead.
`metis doctor` lists every
`*.duckdb_extension` under the folder and reports a problem for a file
built for another DuckDB version or platform (left after a metis
upgrade), a file outside `v<version>/<platform>/`, and one that fails
`LOAD` or would replace `httpserver` for a plain `LOAD`; a copy of
another shipped extension is listed as not used. It reads the
version and platform from the path, not from `duckdb_extensions()`,
whose `install_path` can name the unused copy. Extensions added this way
are not in `LICENSES/THIRD_PARTY_NOTICES.md`. Tests:
`TestRealUserExtension*` (`internal/engine`),
`TestRealRunLoadsUserExtension` (`internal/runner`),
`TestRealServeLoadsUserExtension` and
`TestRealServeIgnoresUserCopyOfHTTPServer` (`internal/server`),
`TestRealUserCopyOfRepositoryExtension` (`internal/engine`) and
`TestDoctorUserExtension*` (`cmd/metis`); the ones that load `fts` fetch
it with a scratch engine and skip without network.

`metis ext add <name>` (#110, `cmd/metis/ext.go`, `internal/extension`)
fills that folder. It is the only part of metis that downloads, and it
does so in Go (`net/http`), not through DuckDB's `INSTALL`, which the
`http_proxy` block stops. It asks the bundled engine for its version and
platform, tries `https://extensions.duckdb.org/<ver>/<platform>/<name>.duckdb_extension.gz`
(core) and on a 404 the same path on `community-extensions.duckdb.org`
(community); no other repository, and no flag to name one. Both hosts
serve the same files over HTTPS as over the HTTP URL `INSTALL` uses; the
signature check at `LOAD` is what protects the file either way. The
file is unpacked into a temporary file in the target folder and checked
against the metadata before the signature (8 fields of 32 bytes): the
platform must match, and for a `CPP` extension the DuckDB version too.
For a C API extension (`C_STRUCT`, such as `h3`) field 5 is the lowest C
API version, not the DuckDB version, so it is not compared; that is why
`duckdb_write_info` in `scripts/lib/duckdb.sh` refuses `h3`. In both
ABIs field 4 is the version `INSTALL` writes into the `.info` file. Then
`<name>.duckdb_extension.info` is written, for core and community alike
as `INSTALL` does, with the fields `INSTALL` writes on 2.0.1 except the
HTTP etag (104) and the key fingerprint (107), which `LOAD` does not
check; the value lengths are LEB128 as in DuckDB's serializer. Both
files get mode 0644, so serve or a scheduled run under another account
can read them. Last the pair is swapped in: an older extension is moved
aside, the new extension and then the new `.info` are renamed into
place, and if a rename fails the old extension is put back, so the
folder never holds an old extension next to a new `.info`. On Windows a
loaded DLL can be renamed but not deleted (seen in #119), so after the
move aside metis opens the old file for writing; a sharing violation
means a running engine has it loaded, and the old file goes back under
its name and `ext add` fails with `ErrInUse` (exit 1), asking to stop
`metis serve`. Checking after the move means no new `LOAD` can pick up
the old file in between. macOS and Linux skip the check: the running
engine keeps the old inode. A failed download or check leaves the folder as it was. Names
are compared with the shipped ones without case, as DuckDB does. `ext add` refuses a name
metis ships (`engine.Extensions`, including `httpserver`, see above) and
a workspace that is the tool folder, which is never written to. Exit
codes: 2 for a bad or shipped name and for a name neither repository has
for this version and platform (the two cases look the same: a 404 from
both), 1 for a network or disk error, 130 for CTRL+C. Go's HTTP client
honours `HTTPS_PROXY`. Tests: `internal/extension` (URLs, metadata of
both ABIs, `.info` bytes against what `INSTALL` wrote for `fts` and
`h3`, a fake repository server, a closed port for no network);
`TestRealAddMatchesInstall` compares files and `.info` fields with a
real `INSTALL`; `TestRealExtAdd` (`cmd/metis`) adds `fts` and `h3` and
loads both in `metis run` and doctor; `TestRealServeLoadsAddedExtensions`
(`internal/server`) loads both under the serve lockdown. The real ones
skip without network.

Extensions are fetched once, at build time, for the pinned DuckDB version
and each platform, and placed in the versioned layout DuckDB expects. The
build fails if any required extension is missing for a target platform.
`extension_directory` (singular) still works on 2.x but prints a
deprecation warning on stdout, which broke `metis doctor`.

All extensions are signed, and signature checks stay on for every
extension metis loads. DuckDB 2 adds two things the build takes care of:

- A community extension (`mssql`) loads only with the
  `<name>.duckdb_extension.info` file INSTALL writes next to it; it names
  the repository whose keys check the signature. `scripts/build.sh`
  writes it (`duckdb_write_info` in `scripts/lib/duckdb.sh`): the fields
  INSTALL writes on 2.0.1 except the HTTP etag and the signing key's
  fingerprint, which LOAD does not check; the extension version is read
  from the extension's own metadata. The result is pinned in the checksum
  file like the downloads.
- `httpserver` comes from the Query.Farm repository. It sits under
  `repositories/query_farm/` with its `.info`, and loads only with `LOAD
  httpserver FROM query_farm` (a plain `LOAD` refuses it) and with the
  repository's trust file in `extension_repository_directory`. `LOAD
  '<absolute path>'` was tried as the simpler variant: with unsigned
  extensions off it is checked against the core keys only and refused, so
  it would need unsigned extensions on for good.

The trust file is `trust/query_farm.duckdb_extension.repo.json` in the
repository (what `CREATE EXTENSION REPOSITORY` writes; its SHA-256 is in
`versions.env`, and `scripts/update-checksums.sh` compares its keys with
`https://duckdb-extensions.query.farm/.well-known/duckdb-extension-repo.json`).
It ships as `extension_repositories/` in the tool folder. DuckDB reads it
only at `LOAD` and never writes there, so the folder may be read-only.

`extension_repository_directory` defaults to `~/.duckdb`, has no CLI flag
or environment variable, and SQL may set it only while unsigned extensions
are allowed. So the serve engine, and doctor's `httpserver` check, start
with `-unsigned` and begin with `engine.Repositories`: set the directory,
turn unsigned extensions off (DuckDB lets it go off, never back on), and
stop if it is still on. Nothing loads before that: the engine starts on an
in-memory database, and the offline settings come next. After `LOAD
httpserver FROM query_farm`, `SET allow_extension_repositories =
'forbidden'` (one-way too) stops SQL from the `-db` file, `sources.sql`,
the `-sql` files or the API from adding a repository with a key of its own
(`CREATE EXTENSION REPOSITORY ... USING PUBLIC KEY`), which would make
extensions signed with that key loadable. Other settings still work, so
metis sets no `lock_configuration`; a workspace may, in a `-sql-after`
file (see step 2). `metis run` never gets `-unsigned`.
Tests: `TestRealLockedDown`, `TestRealSQLFileLockedDown` and
`TestRealReadOnlyTrustFolder` (`internal/server`) and the serve part of
`scripts/smoke.sh`.

## Platform matrix

| Platform | DuckDB | httpserver | mssql | Ship? |
|---|---|---|---|---|
| linux_amd64 | yes | yes | yes | yes |
| linux_arm64 | yes | yes | yes | yes |
| osx_arm64 | yes | yes | yes | yes |
| osx_amd64 | yes | yes | **no** (excluded upstream) | no (#18) |
| windows_amd64 | yes | yes | yes | yes |
| windows_arm64 | yes | yes | **no** | no (#18) |

Source: community-extensions `description.yml` for `mssql` (v0.2.5) and
`httpserver` (2026-07-07), checked 2026-10-16. On 2.0.1 `httpserver` comes
from Query.Farm, which has builds for the four shipped platforms and none
for osx_amd64 and windows_arm64 (checked 2026-11-23).

## Secrets

- v1: credentials live in `sources.sql` or `sources.<env>.sql`, which are
  git-ignored and never leave the machine. The init file is passed by path
  to `-init`, so it is readable by the user only; the build sets no
  permissions, the user's umask does.
- Credentials from the environment need no metis feature: DuckDB's
  `getenv()` works inside `CREATE SECRET`, and `ATTACH '' AS x (TYPE mssql,
  SECRET s)` uses the secret. `ATTACH` itself accepts only a literal string.
  `CREATE SECRET` does not autoload the extension, so `LOAD mssql;` comes
  first (a plain `ATTACH ... (TYPE mssql)` does autoload it). Like the rest
  of `sources.sql`, none of it is echoed to the log. Checked on DuckDB
  v1.5.6 with mssql against SQL Server 2022; postgres secrets accept
  `getenv()` too (#12, 2026-10-17).
- Stored secrets (#76): `metis secret set|list|rm NAME` keeps values in
  `secrets.json` in the workspace root, so the workspace stays the unit.
  The SQL does not change: metis decrypts the values on `run` and `serve`
  and adds them to the engine's environment (`engine.Engine.Env`, appended
  in `command()`, the one place an engine process is made, so run, serve,
  restarts and the doctor checks all get the same). metis does not parse
  or rewrite SQL. `serve` reads the file once at start.
  - File: `{"version": 1, "scheme": "...", "entries": {"NAME": "<base64>"}}`,
    mode 0600, written atomically (a temporary `secrets.json.*.tmp`
    renamed over it). `metis init` git-ignores `secrets.json*`, which
    covers a temporary file a killed metis leaves and the lock file;
    `secret set` warns when `git check-ignore` says the file would be
    picked up, and when `git ls-files --error-unmatch` says it is already
    tracked (then `git rm --cached secrets.json`; old values stay in the
    history). `secret set` and `rm` load, change and save under an OS
    lock on `secrets.json.lock` (flock, `LockFileEx` on Windows; the OS
    drops it when metis ends, so it is never stale), taken after the
    value is typed: two at the same time do not lose a value. CTRL+C at
    the prompt turns echo back on and exits 130.
  - Schemes, picked by build tags, all without cgo:
    `dpapi` on Windows (`CryptProtectData`, current user scope,
    `CRYPTPROTECT_UI_FORBIDDEN`, entropy `"metis secret v1\0" + NAME`);
    `keychain-aes256gcm` on macOS (AES-256-GCM, random nonce, the same
    string as additional data, a random 32-byte key per user in the
    default (login) Keychain, service `metis`, account `secrets-key`,
    read with `/usr/bin/security find-generic-password -w` and written
    through `security -i` with the command on stdin, so the key is never
    in the process list); `plain` elsewhere (the value itself, base64, no
    encryption: a headless Linux server has no store to use). The name is
    bound into each sealed value, so an entry copied to another name does
    not decrypt.
  - A file of another scheme (copied from another system) decrypts
    nothing; `secret set` there starts the file over and says which names
    it dropped.
  - Names: `^[A-Z_][A-Z0-9_]*$`, not `METIS_*` and not a name in
    `engine.EngineEnv` (compared without case). Values: not empty, no NUL,
    at most 32767 bytes (the Windows limit for a variable).
  - A variable of the same name in metis's environment wins (compared
    without case on Windows); its stored value is then not decrypted at
    all, and `doctor` and `secret list` say `environment`. An empty
    variable counts as unset: the stored value is added after it and wins.
  - A value that cannot be decrypted (another user or machine, another
    scheme, a damaged entry, no key in the Keychain) stops `run` and
    `serve` with exit 2, before the engine is looked for. The message
    names the secret, never the value, and says to run
    `metis secret set NAME` on this machine. An entry that opens to
    something that is no valid value, or is too short to be sealed, is
    reported as damaged; the ciphers cannot tell a damaged entry from one
    sealed with another key, so that case says "another user or machine".
    If `security -i` stores no key, the error carries its output, with
    the key replaced by `<hidden>`. A failing system store is
    exit 1 instead, as setting the value again would not help: a locked
    Keychain (over SSH) says to run `security unlock-keychain`.
  - Values are hidden as `<hidden>` in all engine output, in and outside
    the redact markers (`redact.Hider.WithValues`): the run log and
    stdout, the serve terminal and the start errors. Unlike file
    literals, they are hidden inside words. Each line of a value is a
    pattern of its own; blank lines and lines shorter than
    `redact.MinValue` (4 bytes) are not hidden, as they would cut all
    output apart (`LINE 12:` with a value `1`), and `secret set` warns
    about such a value. serve's
    step marker lines pass unchanged (`redact.Hider.Keep`) and are looked
    for before the output is hidden, so a value such as `done` cannot cut
    one apart. The values of the environment for
    stored names are hidden too. The JSON report holds no engine output.
  - Not checked yet: Windows Task Scheduler with "Run whether user is
    logged on or not" (stored password, expected to work) and "Do not
    store password" (S4U, expected to fail: no DPAPI key without the
    password).
- `getenv()` hides the password from files, not from SQL: `metis serve`
  and `metis run` pass the environment to DuckDB, so any script or UI
  query can `SELECT getenv(...)`. Same exposure as a password in
  `sources.sql`, which DuckDB can read from disk. This holds for stored
  secrets too: they protect the value on disk, not from SQL.
- `${VAR}` substitution by metis (from the environment and an optional
  `.env`) stays the one allowed addition if `getenv()` ever falls short.
  Not implemented. No other templating.

## Security model

Threats: a web page open in the same browser posts to the local API and
runs SQL with filesystem access; another user of the same machine connects to
the port and does the same.

- Bind loopback only. This keeps the network out, not other users of the
  same machine.
- A random link token (#180, 32 bytes from crypto/rand), new on every start
  of `metis serve`, stored nowhere and compared in constant time. Before it,
  up to v0.1.0, any local client got the UI key from `env.js`. Everything
  answers 403 without the token, also a route added later, except `/sw.js`,
  the web app manifest and the icons: they hold no secret, and the browser
  asks for them without cookies or before the link was opened.
  - The link is valid until serve stops, not one-time, and no flag turns the
    token off (owner's decision in #180).
  - `/?token=...` is the only place that takes the token. It sets a session
    cookie, `HttpOnly` and `SameSite=Lax`, and redirects, so the token leaves
    the address bar. `Lax`, not `Strict`: a link opened from another page
    (a terminal in the browser) would lose a `Strict` cookie on the redirect.
    `env.js` and `/api/` have checks of their own against other sites, below.
  - The cookie is named `metis-<port>`, after the port in the Host header.
    Browsers share cookies between all ports of a host, so one name would let
    two serves log each other out. The browser's port, not metis's: two SSH
    tunnels may lead to the same port on two servers.
  - The proxy drops the cookie, so the engine never sees the token. The banner,
    on stdout, is the only output with the link. Nothing on stderr has it,
    also not the message that no browser could be opened, so
    `metis serve 2>serve.log` keeps the token out of the log.
- What the token does not cover, also in the README:
  - `openBrowser` passes the link as a command argument, which other users
    can read in the process list: for a moment, or on Linux for the life of a
    browser that `xdg-open` started. A private file that redirects to the
    link would avoid it, but a browser packaged as a snap (Ubuntu's default)
    is expected not to see such a file under `/tmp` (not tested). `-no-open`
    avoids it.
  - Since cookies are shared by all ports, a page that another user serves on
    the same loopback host gets the cookie when the user opens it in the same
    browser. No cookie attribute limits a cookie to a port.
  - Administrators and other programs of the same user.
- Random per-session engine token; the engine requires it. It stays in
  metis: the `/api/` proxy drops any `X-API-Key`, `Authorization`,
  `Cookie`, `Origin` and `Referer` from the browser and sets `X-API-Key` to
  the engine token itself.
- A random UI key besides it, which the browser gets in `env.js` and must
  send as `X-API-Key` to `/api/` (401 without a key). Duck-UI sends
  no key when `DUCK_UI_EXTERNAL_API_KEY` is empty, and then nothing would
  stop another site from making a form-style cross-origin `POST` to
  `/api/`: the browser blocks reading the answer, not sending the query. A
  custom header also forces a CORS preflight, which metis never answers.
  The UI key is separate from the engine token so the browser (and
  Duck-UI's IndexedDB, where it stores connections) never holds a key that
  works on the engine port directly.
- The UI key is new on every start of `metis serve` and stored nowhere
  (until #75 it was kept in `tmp/ui.key` in the workspace, so a tab
  survived a restart of metis; serve now writes nothing there). A tab
  keeps the key from the `env.js` it loaded, so after a restart of metis
  (not of the engine, which keeps the UI key) its next query fails: with
  the text that asks for the link, and once the new link was opened in the
  same browser with "this page belongs to an earlier metis session. Reload
  the page." (403, the key is wrong). Duck-UI shows the text of a 403 as is;
  it replaces the text of a 401 with "Authentication failed - check your
  credentials". Scripts that query `/api/` open the link and read the key
  from `env.js` as the browser does (`scripts/lib/serve.mjs`).
- `env.js` holds the UI key, so no other site may read it:
  `Cross-Origin-Resource-Policy: same-origin` stops `<script src>` from
  another origin, and requests marked `Sec-Fetch-Site: cross-site` or
  `same-site` are refused on `env.js` and `/api/`.
- DNS rebinding: every request must carry a Host of `127.0.0.1`,
  `localhost` or `[::1]` (any port), else 403.
- The proxy strips `Access-Control-*` headers from engine answers, so
  the UI origin allows no cross-origin reads. (The 1.5 httpserver answered
  CORS with `*`; the 2.0.1 Query.Farm build sends no wildcard and refuses
  cross-site requests itself.)
- Attached databases `READ_ONLY` by default in generated examples; users
  opt in to writes.
- httpserver authors recommend `-readonly`; metis cannot use it because
  `COPY TO` must write. Token plus loopback is the compensating control.

## Decisions and alternatives

| Decision | Chosen | Rejected | Why |
|---|---|---|---|
| Engine access | DuckDB CLI subprocess | DuckDB as a linked library (go-duckdb) | Requirement; also no cgo, trivial cross-compile, kill = cancel |
| Wrapper language | Go | Rust, Python | Single static binary, `embed`, cheapest cross-platform build |
| UI | Duck-UI + httpserver | Own frontend; dbxlite + official `ui` via `ui_remote_url`; official `duckdb -ui` | Official UI needs internet and is closed. dbxlite route needs `-unsigned` and relies on a setting documented as "for testing". Own UI deferred until the workflow is proven |
| Scripting | Plain DuckDB SQL | Any DSL, YAML config | Nothing to learn, nothing to maintain |
| Storage format | Parquet (zstd) | DuckDB file as primary | Readable by everything, survives tool changes |
| Parallelism | Processes per script, stages by prefix | Job manager with range splitting | Simple, visible, no SQL parsing in the tool |
| Multi-env | `sources.<env>.sql` | Templating | Zero machinery |

Watch list: DuckDB 2.0 (planned autumn 2026) stabilises the Quack
client/server protocol. If Duck-UI or another frontend adopts it, the
httpserver dependency can be dropped. Keep the UI integration thin.

## Spike results (M0)

Checked 2026-10-16 on osx_arm64 with DuckDB v1.5.6, mssql `d35b617`,
httpserver `ff40b66`, Duck-UI v2.4.0 (release tarball), SQL Server 2022 in
Docker. On linux_amd64, linux_arm64 and windows_amd64 the release
workflow checks offline `LOAD` of all six extensions (linux with no
network at all), `-init NUL` on Windows, `metis run` and the Duck-UI flow
through `/api/`. The full checklist on linux_amd64 and windows_amd64,
with DuckDB v2.0.1, is in [Spike results (linux_amd64 and
windows_amd64)](#spike-results-linux_amd64-and-windows_amd64).

**Verdict: go** for Duck-UI + httpserver, with the `/api/` proxy, the
strict CSP and the response cap described under `metis serve`.

1. **Config injection.** Duck-UI reads `window.env` from `/env.js`, loaded
   by `index.html` as a classic script. metis serves that path itself. No
   build patch needed. The host must include the scheme
   (`http://...`), otherwise Duck-UI prefixes `https://`. A path in the
   host works, so `http://127.0.0.1:<ui-port>/api` points the UI at the
   same-origin proxy.
2. **Network after build.** The release tarball bundles both DuckDB-WASM
   builds and fonts. With a deny-all proxy and the strict CSP, page load,
   profile creation, catalog browse and queries made no outbound request.
   The in-browser WASM engine tried to fetch `excel` and `ducklake` from
   `extensions.duckdb.org` at boot; CSP blocked it. The build now removes
   those installs (see the CSP notes above). Pyodide (Python cells), the
   "Try a dataset" cards, Duck Brain (AI) and maps reach the internet only when used, and CSP blocks them.
   STUN is off with `DUCK_UI_STUN_URLS = ""`.
   Duck-UI publishes `duck-ui-<ver>-dist.tar.gz` with checksums on each
   GitHub release. metis pins one version and its SHA-256 instead of
   building from source.
3. **httpserver.** Several statements per request work; the result is the
   last statement's. State persists across requests. Requests are
   serialized (on v1.5.6; on 2.0.1 they run concurrently, see
   [Limits of this mode](#limits-of-this-mode)). Cancel does not exist:
   an aborted query keeps running (see limits). No size limit on the
   server: 10M rows came back as 553 MB of JSON in 8.4 s, engine RSS grew
   to 2.4 GB. On 2.0.1 the result is still built whole before the first
   byte and outside `memory_limit`; metis limits rows in the proxy. CORS answers `*`, so the token is the only guard against
   other pages on the same machine. Missing or wrong key: 401.
4. **Catalog.** Duck-UI shows attached mssql schemas and tables. It runs
   `SHOW DATABASES`, then `information_schema.tables` per database, then
   one `DESCRIBE` per table. On a database with thousands of tables this
   is thousands of requests, one after another, at UI start. Measured in #11, see
   [Catalog load time](#catalog-load-time).
5. **mssql types**, all read correctly:

   | SQL Server | DuckDB | Note |
   |---|---|---|
   | `datetimeoffset` | `TIMESTAMP WITH TIME ZONE` | instant kept, 7th digit dropped |
   | `money`, `smallmoney` | `DECIMAL(19,4)`, `DECIMAL(10,4)` | exact |
   | `uniqueidentifier` | `UUID` | |
   | `varbinary(max)` | `BLOB` | |
   | `nvarchar(max)` | `VARCHAR` | 100k chars and Polish/CJK text OK |
   | `datetime2(7)` | `TIMESTAMP_NS` | full precision; values before 1677-09-21 (e.g. `0001-01-01`) are out of range and come back as NULL (checked on v1.5.6 in #56) |
   | `datetime` | `TIMESTAMP` | |
   | `time(7)` | `TIME` | truncated to microseconds |
   | `decimal(38,10)` | `DECIMAL(38,10)` | |
   | `bit` | `BOOLEAN` | |
   | `xml` | `VARCHAR` | |

   Windows authentication: not tested in this spike (no domain here).
   Tested later with a local account, see
   [Windows authentication](#windows-authentication-local-account).
   A domain account is still open (#3).

Measured on the same machine (SQL Server under x86 emulation):

| Test | Result |
|---|---|
| `COPY` 10M rows, 5 columns, to Parquet zstd | 2.4 s, ~4M rows/s, 66 MB file, peak RSS 99 MB |
| Join mssql (1M rows after pushdown) with local Parquet | 0.23 s |
| Offline `LOAD` of all six extensions from `extension_directory` | OK, signature check on |

Still to do for M0: Windows authentication against a domain SQL Server
(#3); a local account works. The linux_amd64 and windows_amd64 runs are in the next section.

## Spike results (linux_amd64 and windows_amd64)

Checked 2026-12-16 (#114 and #115, for #2) with the bundles built from
`main` at `ab45bec`: DuckDB v2.0.1, mssql v0.3.0, Duck-UI v2.4.0. The M0
checklist, plus what #2 gained since: the user extension folder, the
`INSTALL` block, `ext add`, `-sql-after` and the memory watchdog. The
full tables and commands are in the result comments of #114 and #115;
this section is the summary.

Where it ran:

| | linux_amd64 | windows_amd64 |
|---|---|---|
| Host | Apple M5 Pro, 18 cores, 48 GB, macOS | the same Mac |
| Runs in | Docker Desktop 29.10.1: VM with 18 CPUs, 8.1 GB RAM, 1 GB swap, cgroup v2. amd64 containers (`--platform linux/amd64`) run through Rosetta; the linux_arm64 rows ran native | Parallels VM: Windows 11 ARM64 build 26300, 4 vCPUs, 12 GB RAM. The amd64 binaries run under Windows x64 emulation |
| Offline means | `--network none` | the VM's network adapter disconnected (`prlctl set --device-set net0 --disconnect`); no firewall rules |
| SQL Server | `cmf-test-db`: SQL Server 2025 RTM-CU8 Developer on Linux, in Docker on the same Mac. SQL login, read only | the same server, reached from the VM |

**All performance numbers below are emulated**, on both platforms, and
some were taken while the other platform's run went on on the same Mac
(marked "shared load"). They show that the paths work and how they
scale, not what native amd64 hardware does. Native numbers are left to
the release checklist.

**Verdict: no blocker on either platform.** Every checklist item works.
The run found four bugs, all on Windows and none in the data path: #117,
#118, #119, #120. #117 is fixed by #122 and #119 by #123.

### Checklist

| Item | linux_amd64 | windows_amd64 | Notes |
|---|---|---|---|
| Offline `LOAD` of the six shipped extensions | OK | OK | Linux: `scripts/smoke.sh` passes as a non-root user (doctor, run, serve in memory and with `-db`, lockdown refusals, tool folder and HOME unchanged). Windows: also from a tool folder at `C:\metis-spike\Zażółć gęślą\metis tool`. `LOAD httpserver FROM query_farm` fails in `metis run` with `'query_farm' is not a known repository name`, as expected: only serve and doctor register that repository |
| `ATTACH` SQL Server, join with local Parquet | OK | OK | `CREATE SECRET` with `PASSWORD getenv('ERP_PASS')`, `TRUST_SERVER_CERTIFICATE true`, `READ_ONLY`. On Windows the value came from `metis secret set` (DPAPI), piped in on stdin. The password is not in the run log (checked on Linux). Numbers below |
| `COPY` 10M rows to Parquet zstd | OK | OK | Numbers below |
| mssql type list (M0 table) | OK, 2 differences | OK, 1 difference | See [Type list](#type-list) |
| Duck-UI through `/api/`, offline (`check-offline-ui.mjs`) | OK | OK, but the script says FAIL | Linux: Debian Chromium headless. Windows: Edge. No page or worker request left 127.0.0.1 on either; the expected `excel`/`ducklake` fetches and the zod CSP report only. The Windows FAIL comes from Edge's own background traffic to `edge.microsoft.com` and `www.bing.com`, which reached the script's deny-all proxy: its list of known browser hosts has only Google hosts |
| `metis serve` stops on CTRL+C (#37) | | OK | A real `CTRL_C_EVENT` sent to serve's console: `metis: stopping`, exit 0 in 0.72 to 0.87 s (4 runs), no `duckdb.exe` left. `TestWindowsShutdown` passes |
| `-init NUL` | | OK | With a `.duckdbrc` that prints a marker: plain `duckdb.exe` prints it, `-init NUL` and `metis run` do not |
| User extension folder (#100) | OK, also linux_arm64 | OK | Same as the osx_arm64 table in [Spike results (user extension folder)](#spike-results-user-extension-folder): `fts` without `.info` loads, a changed `fts` and `h3` without `.info` are refused, `h3` with the `.info` from `ext add` loads. Windows: also from a folder under `%APPDATA%` |
| Paths with spaces and non-ANSI characters | | OK | Workspaces `C:\metis-spike\Zażółć gęślą\ws` and `%APPDATA%\metis-spike ws`, the tool folder above: `ext add`, run, serve, doctor and `LOAD` from both `extension_directories` entries; paths print correctly |
| `INSTALL` blocked by `http_proxy` (#103) | OK, also linux_arm64 | OK | Every `INSTALL` form fails with `Could not establish connection`: run exits 1, `/api/` answers 500. Tool folder unchanged, no `~/.duckdb`, shipped extensions still `LOAD`. Takes 1 to 3.5 s, see [Findings](#findings) |
| Workspace `extensions/` (#109) | OK, also linux_arm64 | OK | A copied `fts` loads in run and serve under the lockdown; a copied `h3` without `.info` is refused and doctor reports `LOAD FAILED` |
| `metis ext add fts`, `h3` (#110) | OK, also linux_arm64 | OK, one bug | Linux: all four files mode 644 under `umask 077`. Both: a shipped or unknown name exits 2; both extensions load offline in run and serve, doctor lists them `ok`. Re-running `ext add` while serve has the file loaded: #119 |
| Progress line (#24) | | redraw OK, size wrong | Redraws in place and is wiped cleanly in conhost and Windows Terminal (screenshots). Shows `0 B written` while a `COPY` runs: #120 |
| `-sql-after` tests (#91, #97) | pass | pass | `TestRealSQLAfterLocksFileAccess`, `TestRealRowLimitLocked`, `internal/uiserver` |
| Memory watchdog, `-max-memory 2GB` (#83, #99) | OK | OK | See [Findings](#findings) |
| Out of memory with `-max-memory 0` | as documented | partly checked | See [Findings](#findings) |
| Container memory limit in the banner | OK, cgroup v2 | | `--memory 512m`: `restart above 429 MB, DuckDB memory_limit 322 MB`; `1g`: 858/644 MB; `4g`: 3.4/2.6 GB; `16g` (above the VM) and no limit: 6.7/5.0 GB from the VM's RAM |
| `go test ./internal/server/ ./internal/uiserver/ ./cmd/metis/` | 6 fail, only under Rosetta | fail: #117, #118 | See [Findings](#findings) |
| Windows authentication | not supported | OK, local account (NTLM) | Domain account (Kerberos) still open: #3. See [Windows authentication](#windows-authentication-local-account) |

### Numbers

All emulated. `COPY` of generated rows, 5 columns (`BIGINT`, `INTEGER`,
`DECIMAL(18,2)`, `TIMESTAMP`, `VARCHAR`), zstd, the bundled CLI with the
metis preamble. Linux: `/usr/bin/time`, 3 runs per size (100M once),
shared load. Windows: the peak working set of `duckdb.exe` sampled every
100 ms, 6 runs on an idle host.

| Rows | linux_amd64 | windows_amd64 |
|---|---|---|
| 10k | 0.31 s, peak RSS 119 to 122 MB, 0.09 MB file | |
| 100k | 0.34 s, 131 to 133 MB, 0.7 MB | |
| 1M | 0.50 to 0.55 s, ~2M rows/s, 133 to 136 MB, 6.3 MB | |
| 10M | 2.01 to 2.18 s, **~4.8M rows/s**, 135 to 140 MB, 62.7 MB | 2.61 to 2.98 s, **~3.6M rows/s**, working set 65 to 66 MB (private bytes 50 to 51 MB), 52.5 MB |
| 100M | 21.9 s, ~4.6M rows/s, 145 MB, 626 MB | |

`range()` is a single-threaded source, so these measure one emulated
core, not DuckDB's parallel writer. Under shared load the Windows 10M
`COPY` took 4.7 to 27.4 s. The file sizes differ between the platforms;
why was not checked.

From SQL Server, both client and server emulated:

| Test | linux_amd64 | windows_amd64 (shared load) |
|---|---|---|
| `COPY (FROM erp.dbo.<table> LIMIT n)`, 11 columns | 10k: 0.57 s; 1M: 1.25 s, ~0.8M rows/s; 10M: 7.73 s, ~1.3M rows/s, peak RSS 183 MB, 46.9 MB file (10.5 s inside `metis run`) | |
| Join with local Parquet | A history table (3 columns pushed down) with a 10M-row Parquet file: 0.70 s cold, 0.28 s warm. As a `metis run` workspace (`sources.sql` and two stages): 15.0 s, peak RSS 361 MB | A large table (filter pushed down) with a small Parquet file: 3.77 s |

### Type list

Read with `mssql_scan('SELECT CAST(... AS <type>)')` (a row of maximum
values, of minimum values, of NULLs, and an ordinary one), and through
`ATTACH` from columns of existing tables. No test tables were created:
the database was read only. Everything matches the [M0
table](#spike-results-m0), values exact and NULLs NULL, with two
differences that are mssql behaviour, not metis bugs:

1. `datetime2(7)` comes back as `TIMESTAMP` (microseconds) through
   `mssql_scan` and as `TIMESTAMP_NS` through `ATTACH`. So through
   `mssql_scan`, `0001-01-01` comes back as `0001-01-01 00:00:00`, not
   NULL. Seen on both platforms.
2. mssql v0.3.0 reports sized text columns as the alias types
   `mssql_nvarchar(n)` and `mssql_varchar(n)` (`DESCRIBE`, `typeof()` =
   `MSSQL_NVARCHAR(300)`); `nvarchar(max)` stays `VARCHAR`. `CREATE TABLE
   AS` and Parquet store them as plain `VARCHAR`. Seen on Linux. What
   `/api/` returns as their column type was not checked.

Also seen: `datetime` `.997` becomes `.996666` (SQL Server's 1/300 s
tick, cut to microseconds), and `datetime2(0)` attaches as
`TIMESTAMP_S`. The test database has no `money` or `datetimeoffset`
columns, so those two were read through `mssql_scan` only.

### Findings

1. **`INSTALL` fails in 1 to 3.5 s, not at once.** The `http_proxy`
   block refuses every download, but DuckDB retries the request: 1.5 to
   3.5 s on Linux, 1 to 2 s in run and 1.8 to 2.6 s through `/api/` on
   Windows, 3.1 s on Windows offline. With `SET http_retries = 0` it is
   0.38 s on linux_amd64 and 0.02 s on linux_arm64. It is the retry
   count, not a timeout, so it stays.
2. **The watchdog reads the right number on both systems.** Serve with
   `-max-memory 2GB -max-rows 0` and a wide `SELECT` through `/api/`:
   banner `restart above 2.0 GB, DuckDB memory_limit 1.5 GB`, the 60%
   warning, the restart with the running query printed, 502 in the UI,
   and the fourth time within 2 minutes the stop with exit 1 (no
   terminal). A separate sampler agreed with metis's reading: Linux
   `VmRSS`+`VmSwap` every 100 ms peaked at 2.1 to 2.4 GB; Windows
   `PagefileUsage` read 2091 MiB where metis printed 2.2 GB. The engine
   reaches 2.1 GB in about 1 s, and on Windows answers again 0.3 to
   0.9 s after a restart.
3. **Out of memory without the watchdog** (`-max-memory 0`):
   - Linux, container with `--memory 3g`: DuckDB grows to about 2.6 GB,
     the kernel kills it, and metis prints only `metis: engine exited
     (signal: killed)`. Nothing says it was memory. The UI gets 502;
     without a terminal serve exits 1, as documented in step 7. The
     container limit did not protect the rest of the Docker VM (8.1 GB):
     the VM's own OOM killer also stopped the SQL Server container.
   - Windows, `duckdb.exe` capped at 3 GB of commit with a job object
     (so the VM itself was not filled): a 2M-row wide query gets HTTP
     500 with `Serialization Error: Could not serialize value of type
     VARCHAR` after 3.4 s, the engine survives and answers the next
     query, and metis prints nothing. A real system-wide out of memory
     on Windows was not run.
4. **6 server tests fail under Rosetta only.** On linux_amd64
   `TestRealDatabaseIsDefault`, `TestRealDatabaseFile`,
   `TestRealSQLiteDatabase`, `TestRealDatabaseCannotOpen`,
   `TestRealLockedDown` and `TestRealReadOnlyTrustFolder` fail with
   `<tmp>/001 holds [.cache], want []`. Rosetta creates
   `~/.cache/rosetta` for every amd64 process, also for a plain `duckdb
   -c "SELECT 1"`. The same tests pass native on linux_arm64, so this is
   not a metis bug and has no issue. Everything else passes, also the
   tests that skip as root, run as uid 1000.
5. **Windows test failures.** `TestServeArgs/workspace_is_a_file` (a
   file as `-w` is reported as missing, #117, also seen with the real
   binary; fixed by #122) and `TestStartErrors/database`, `/use`, `/detach` (the test
   expects forward slashes, #118, test only). `TestRealExtAdd` failed
   once on cleanup with access denied on `fts.duckdb_extension` and
   passed 4 times after; probably a short-lived handle (Defender or an
   engine still exiting), a guess, not filed. Skipped on Windows: the
   Unix permission tests, `TestRealMissingHTTPServer` (needs the symlink
   privilege), `TestRealReadOnlyTrustFolder` and `serve_e2e_test.go`
   (`//go:build unix`).
6. **`ext add` over a loaded extension on Windows** (#119): Windows
   lets the loaded file be renamed, so the new file is installed, the
   loaded one stays as `<name>.duckdb_extension.old`, and `ext add`
   exits 1. Serve keeps working; the next `ext add` after serve stops
   removes the `.old` file. Fixed by #123: `ext add` now leaves the
   loaded file in place and asks to stop serve first.
7. **Progress size on Windows** (#120): the directory listing on NTFS
   shows a stale size for a file another process holds open, so the
   line says `0 B written` until the `COPY` ends. Also seen: for a
   2.2 GB Parquet file, 9 s passed between `ok scripts/10_slow.sql` and
   `stage 10 ok`, which is the Parquet metadata write. The cause is a
   guess (flushing the freshly written file), not measured. The size is
   fixed for #120: the snapshot of `data/` now reads each file's size
   with `os.Lstat`. The metadata write is not changed.

### Windows authentication (local account)

Tested 2026-12-16 on the Parallels Windows 11 ARM64 VM, not domain-joined,
as the logged-in local account. SQL Server 2025 Developer ran on the same
VM. metis `5fe072d` windows_amd64 under x64 emulation, mssql from DuckDB
v2.0.1.

```sql
LOAD mssql;
ATTACH 'Server=localhost,1433;Database=master;Trusted_Connection=yes;TrustServerCertificate=yes' AS sqlwin (TYPE mssql, READ_ONLY);
```

- `mssql_winsspi_auth_test('localhost', 1433)` builds the SSPI token
  without connecting: `OK: principal=<host>\<user>,
  spn=MSSQLSvc/localhost:1433, mech=Negotiate`.
- `metis run`: SQL Server saw the Windows account as `SUSER_SNAME()` and
  `auth_scheme = NTLM`, the same as `sqlcmd -E`. `mssql_scan` and the
  attached catalog both worked.
- The extension asks Windows for the `Negotiate` package, which picks
  Kerberos in a domain and NTLM otherwise. metis needs no code for it.
- The extension derives the SPN `MSSQLSvc/<host>:<port>` from the server
  name and refuses an IP address without a reverse DNS record, so users
  must name the server by FQDN.
- Not covered: Kerberos with a domain account, a remote server, and the
  NTLM fallback against a domain server (#3).

### Open

| Item | Tracked in |
|---|---|
| Windows authentication against a domain SQL Server (a local account works) | #3 |
| Performance on native amd64 hardware | release checklist |
| A real system-wide out of memory on Windows with `-max-memory 0` | no issue |
| cgroup v1 memory limits (Docker Desktop runs v2 only) | no issue |
| The `/api/` column type of `mssql_nvarchar(n)` columns | no issue |
| `check-offline-ui.mjs` with Edge: Edge's background hosts are not in its known list, so it reports FAIL | no issue |
| linux_arm64 for the items that did not ask for it (the release workflow covers offline `LOAD` and the UI flow there) | no issue |

## Spike results (DuckDB 2.0.1)

Checked 2026-11-23 on osx_arm64 (#56): the pinned folder from
`scripts/build.sh` (v1.5.6) next to the trial folder from
`DUCKDB_VERSION=v2.0.1 scripts/build.sh`, Duck-UI v2.4.0, SQL Server 2022
(RTM-CU28) in Docker under x86 emulation. Network off means
`sandbox-exec` with `(deny network-outbound)` except loopback, as in the
release smoke job. Both engines were run with `CLAUDECODE` and `AI_AGENT`
unset unless noted, because those variables switch on the 2.x CLI agent
mode.

Update 2026-11-24: implemented in #58 with plan (d) from that issue
(`-unsigned` only until the first SQL lines, see
[Offline extension loading](#offline-extension-loading)). The verdict below
is the one of the spike.

**Verdict: no-go for now. Stay on v1.5.6.** The engine, `mssql`, the core
extensions, Parquet output and Duck-UI all work on 2.0.1 after small
changes. The blocker is `httpserver`: for 2.x it is no longer in the
community repository, and the build that works comes from the Query.Farm
repository, whose trust can only be found through `$HOME` (details in 2
below). metis cannot ship that today without either changing `HOME` for
the engine or writing into the user's home folder. If the owner accepts
option a or b under "Trust for query_farm", the verdict becomes go
with the changes listed at the end. Deadline: DuckDB 1.5 is supported
until March 2027.

Watch (the alternative to options a and b is to wait for one of these):
a DuckDB 2.0.x release that lets the CLI set
`extension_repository_directory` at startup (flag or environment
variable), an `httpserver` build back in the community repository, and
Quack as the UI transport (#23), which would drop `httpserver`.

### Versions

| | v1.5.6 | v2.0.1 |
|---|---|---|
| CLI `-version` | `v1.5.6 (Variegata) 069cc9f9b5` | `v2.0.1 (Cyanoptera) 8d78114e90` |
| `mssql` | `d35b617` (v0.2.5) | `v0.3.0`, commit `bfd347f` (community `description.yml` ref) |
| `httpserver`, community repo | `bb04a75` | `647d099`: a stub that refuses to load (see 2) |
| `httpserver`, Query.Farm repo | | `42a2460` ("Build and publish for DuckDB v2.0.1", MIT, 46 MB instead of 9.8 MB) |
| `sqlite_scanner`, `postgres_scanner`, `mysql_scanner`, `excel` | `5274128`, `318dabb`, `99c2e09`, `f4c72b5` | `ce0987fda4`, `8b9d0bbe8d`, `e04d8eef94`, `81bb84b115` |
| DuckDB-WASM in the Duck-UI bundle | | v1.5.5 `d8cdaa33fd` (unchanged, the bundle is the same) |

Side finding: the v1.5.6 `httpserver` fetched today reports `bb04a75`, M0
recorded `ff40b66`. The community repository replaced the file under the
same URL (a "bump version of httpserver" commit on 2026-10-22).
`build.sh` pinned no extension checksums then, so a rebuild could ship a
different binary for the same DuckDB version; since #61 it fails instead.

Query.Farm builds exist for all four shipped platforms (HTTP 200 for
`https://duckdb-extensions.query.farm/v2.0.1/<platform>/httpserver.duckdb_extension.gz`
on linux_amd64, linux_arm64, osx_arm64, windows_amd64; 404 on osx_amd64
and windows_arm64).

### Checklist

| Check | v2.0.1 result |
|---|---|
| Offline `LOAD`, core extensions | OK |
| Offline `LOAD`, `mssql` | fails as built; OK with the `.info` file next to it (1) |
| Offline `LOAD`, `httpserver` | fails as built; OK with the Query.Farm build and its trust file (2) |
| CLI flags `-bail -batch -init /dev/null -list -noheader` | accepted, same behaviour; `-bail` stops at the first error, exit 1 |
| `-version` first field | still the tag (`v2.0.1`); the agent-mode banner goes to stderr, so `Engine.Version` is fine |
| `SET extension_directory` | accepted but deprecated, warning on stdout (3) |
| `SET temp_directory`, `autoinstall_known_extensions`, `autoload_known_extensions` | accepted, values read back as set |
| `ATTACH` mssql, join with local Parquet (1M rows after pushdown) | OK, 0.15 s (v1.5.6 today: 0.29 s), same result |
| Type list from "Spike results (M0)" | all identical to v1.5.6 (types, values, NULLs) |
| `COPY` 10M rows to Parquet zstd | OK, numbers below |
| `CREATE SECRET` with `getenv()` | OK; unset variable gives the same `Field 'host' cannot be empty.`; self-signed server certificate now rejected (4) |
| `metis serve`, Duck-UI through `/api/`, catalog and queries | OK with the workarounds: `scripts/bench-catalog.mjs` on mssql shows both tables, queries answer |
| Same with the network off (`scripts/check-offline-ui.mjs`) | OK with the workarounds; see "Could not check" |
| DuckDB-WASM 1.x vs engine 2.x | differs on the 2.0 SQL changes (5) |
| v1.5.6 file opened and written by v2.0.1, then v1.5.6 again | OK both ways; the file keeps `storage_version=v1.0.0+` |
| v2.0.1 file in v1.5.6 | fails, error text below |
| `-storage-version v1.5.6`, `ATTACH ... (STORAGE_VERSION 'v1.5.6')` | both write `storage_version=v1.5.0+`, which v1.5.6 opens |
| `go test ./...` | as built: 7 real-engine tests fail (all need `httpserver`); with the workarounds all real-engine tests pass |
| `metis run` on `examples/shop`, `incremental`, `split` | OK with `mssql` and core only; Parquet identical (below) |
| `scripts/smoke.sh` | as built: fails at doctor; with the workarounds: passes, apart from the trust file it needs in the home folder |

The type list, value by value (row with max values, row with min values,
row with NULLs) through the CLI and through `/api/` (JSONCompact): no
difference. On both versions `datetime2(7)` `0001-01-01` comes back as
NULL in `TIMESTAMP_NS` (out of range, see the M0 type table), and `/api/`
turns `DECIMAL` values into JSON doubles (`922337203685477.6`).

### Numbers

Same table on the same server, three runs each, `COPY (FROM erp.dbo.big)
TO 'big.parquet' (FORMAT parquet, COMPRESSION zstd)`, 10M rows, 5 columns
(`bigint`, `int`, `decimal(18,2)`, `datetime2(3)`, `varchar(20)`), time
and memory from `/usr/bin/time -l`:

| | v1.5.6 | v2.0.1 |
|---|---|---|
| Time | 2.87 to 2.90 s | 3.27 to 3.39 s |
| Rows/s | ~3.5M | ~3.0M |
| Peak RSS | 68 to 76 MB | 90 to 94 MB |
| Peak memory footprint | 38 to 46 MB | 55 to 59 MB |
| Parquet file | 61.38 MB | 61.38 MB |

About 15% more time (13% fewer rows/s) and 20 MB more memory, far from
a problem. The M0 row
(2.4 s, 99 MB) used a different table, so compare the two columns here,
not with M0. The SQL Server under emulation is the bottleneck: DuckDB's
own CPU time is about 1.1 s on both.

`metis run` Parquet output, v1.5.6 vs v2.0.1 (row counts, `EXCEPT ALL`
both ways, schema, compression): identical for all ten outputs of the three
examples. Only `created_by` differs (`DuckDB version v2.0.1 (build
8d78114e90)`) and sizes by a few bytes. v1.5.6 reads the files v2.0.1
writes. Run logs differ only in timings, the order of parallel scripts,
and one column type in a result table (`"null"` instead of `int32` for a
`CASE` whose only branch is `error()`, see 5).

### Differences found

1. **Community extensions need their `.info` file.** `mssql` (and the
   community `httpserver`) fail to `LOAD` with:

   ```
   IO Error: Extension "<tool>/extensions/v2.0.1/osx_arm64/mssql.duckdb_extension" could not be loaded because its signature is either missing or invalid and unsigned extensions are disabled by configuration.
   Start the shell with the -unsigned parameter to allow this (e.g. duckdb -unsigned).
   ```

   The file has the same SHA-256 as what `INSTALL mssql FROM community`
   writes. 2.x checks a signature against the keys of the repository the
   extension came from, and reads that repository from
   `<name>.duckdb_extension.info`. Without it, only the core keys count.
   The `.info` is DuckDB's binary serialization: field 100 install mode
   (1), 101 URL, 102 repository URL, 103 extension version, 104 etag, 105
   a flag (1), 106 repository name (`community`), 107 key fingerprint
   (`sha256:b9aac70a…f9d54d1` for community). A hand-written one with all
   eight fields loads, even with a dummy etag and another platform's URL;
   without 101 to 104 it fails ("signature is either missing or invalid"
   or "Metadata mismatch detected"). Core extensions load without `.info`.

2. **`httpserver` moved to the Query.Farm repository.** The v2.0.1 file in
   the community repository is a stub:

   ```
   Invalid Input Error: Initialization function "httpserver_duckdb_cpp_init" from file "<path>" threw an exception: "The httpserver extension for DuckDB 2.0 and later is distributed from the Query.Farm extension repository, not the DuckDB community repository.
   ```

   followed by the commands `SET allow_extension_repositories = 'allowed';
   CREATE EXTENSION REPOSITORY IF NOT EXISTS query_farm WITH PREFIX
   'https://duckdb-extensions.query.farm'; INSTALL httpserver FROM
   query_farm;` and `LOAD httpserver FROM query_farm;`. What that build
   needs offline:

   - the file under `extensions/v2.0.1/<platform>/repositories/query_farm/`
     with the `.info` that INSTALL writes (without it: `IO Error: Extension
     'httpserver' was not installed from repository 'query_farm'`);
   - `LOAD httpserver FROM query_farm`. A plain `LOAD httpserver` fails
     with `IO Error: Extension 'httpserver' was installed from a
     user-provided repository; a plain LOAD only loads core and community
     extensions. Load it explicitly from its repository.` v1.5.6 does not
     parse `LOAD ... FROM` (`Parser Error: syntax error at or near
     "FROM"`), so the statement depends on the major version;
   - the repository's trust file `query_farm.duckdb_extension.repo.json`
     (name, prefix, two public keys) in `extension_repository_directory`,
     which defaults to `$HOME/.duckdb/extension_repositories`. Without it:
     ``Binder Error: 'query_farm' is not a known repository name. Are you
     trying to query from a repository by path? Use single quotes: `FROM
     'query_farm'` ``.

   `extension_repository_directory` cannot be set from SQL: `Invalid Input
   Error: extension_repository_directory can only be set at startup while
   signature checking is enabled (allow_unsigned_extensions=false)`. That
   holds for stdin, `-cmd` and `-init` alike, and the CLI has no flag or
   environment variable for it (the binary knows only `DUCKDB_AGENT_MODE`,
   `DUCKDB_EDITOR`, `DUCKDB_FILE`, `DUCKDB_HISTORY`, `DUCKDB_PAGER`).
   `SET home_directory` does not help: set before `LOAD`, the lookup
   fails (`IO Error: 'query_farm' is not a known extension repository`).
   `CREATE EXTENSION REPOSITORY ... WITH PREFIX ... USING PUBLIC KEY
   '<key>'` works offline (after `SET allow_extension_repositories =
   'allowed'`), but writes the trust file into the real
   `$HOME/.duckdb/extension_repositories` and prints a result row.

   Query.Farm's `httpserver` (in v1.5.6 too) sends a telemetry ping to
   `https://duckdb-in.query-farm.services/` if `httpfs` can be autoloaded,
   unless `QUERY_FARM_TELEMETRY_OPT_OUT` is set. metis does not ship
   `httpfs` and turns autoinstall off, so nothing goes out; with the
   network off nothing failed.

3. **`SET extension_directory` is deprecated.** It still works, but prints
   on stdout, in ANSI grey, even when stdout is not a terminal:

   ```
   WARNING:
   The 'extension_directory' setting is deprecated and will be removed in a future release.
   ```

   `metis doctor` reads stdout for `platform`, so it shows the warning as
   the platform and reports all six extensions as missing; the warning
   also lands in every run log and serve log. `SET extension_directories
   = ['<tool>/extensions']` has no warning, and v1.5.6 accepts it too
   (checked: `LOAD mssql` works with it), so one preamble works on both.

4. **`mssql` v0.3.0 verifies the server certificate.** The README secret
   (no TLS option) fails against the Docker server:

   ```
   Invalid Input Error: MSSQL connection validation failed: TLS negotiation failed to 127.0.0.1:14356 - check TLS configuration. Details: TLS handshake failed: certificate verification failed for 127.0.0.1: self-signed certificate. Set TrustServerCertificate=yes to accept this server's certificate without verification, or HostNameInCertificate=<name> if the certificate is valid but issued for a different name
   ```

   `TRUST_SERVER_CERTIFICATE true` on the secret (or
   `TrustServerCertificate=yes` in a connection string) fixes it.
   v0.2.5 on v1.5.6 rejects that secret option: `Binder Error: Unknown
   parameter 'trust_server_certificate' for secret type 'mssql' with
   default provider 'config'`. So a `sources.sql` with a secret cannot be
   the same for both versions against a server with a self-signed
   certificate. The README "Credentials" note ("A self-signed server
   certificate was accepted in testing") is wrong for 2.x.

5. **SQL changes from the migration guide, confirmed.** Same probe in the
   v1.5.6 CLI, the Duck-UI DuckDB-WASM (v1.5.5) and the v2.0.1 CLI:

   | Probe | v1.5.6 and WASM v1.5.5 | v2.0.1 |
   |---|---|---|
   | `7 // 0`, `7 % 0` | NULL | error: `Division by zero in expression (7 // 0). Use TRY(...) to return NULL for this expression, or SET error_on_division_by_zero=false to return NULL for all divisions by zero.` |
   | `'abc' ~ 'b'` | false | true |
   | `2 * 3!` | 720 | 12 |
   | type of `X'01'` | VARCHAR | BLOB |
   | column type of `SELECT NULL AS x` | INTEGER | `"NULL"` |
   | `x -> x + 1` | works (v1.5.6 prints a deprecation WARNING on stdout) | `Binder Error: Deprecated lambda arrow (->) detected.` |
   | `1/0` | `inf` | `inf` |

   So in Duck-UI a query gives different answers depending on whether it
   runs in the browser (WASM 1.x) or through `/api/` (engine 2.x).

6. **Agent mode in the CLI.** With `AI_AGENT` or `CLAUDECODE` set and
   stdout not a terminal, the 2.x CLI prints `duckdb agent mode on:
   AI_AGENT is set and stdout is not a terminal; -no-agent turns it off,
   .help agent explains the output` on stderr, renders results as
   markdown tables (`| x:INTEGER | y:VARCHAR |`) and errors as JSON. Only
   when no output mode is given: `metis run` and `metis serve` give none,
   so their logs change; `-list` (doctor) keeps list output. Without
   those variables the CLI adds `hint: -agent renders errors as JSON and
   results compactly for AI coding agents (duckdb -help lists all
   options)` on stderr after each error, which metis copies into its
   messages. `DUCKDB_AGENT_MODE=0` in the environment turns both off;
   v1.5.6 ignores the variable, while it rejects the `-no-agent` flag
   (`Unknown Option Error: Unrecognized option '-no-agent'`). Checked:
   with `DUCKDB_AGENT_MODE=0` the output is the same with and without the
   agent variables.

7. **Small text changes.** The caret under an error position now spans
   the token (`^^^^` instead of `^`). The missing-table error text is
   otherwise the same.

### Storage

A file created by v2.0.1 (`storage_version=v2.0.0+`, also for a new
`ATTACH` without options) fails in v1.5.6, whether opened as the database
argument, with `-readonly`, or attached. The exact text (input for #57):

```
IO Error: Trying to read a database file with version number 69, but we can only read versions between 64 and 68.
The database file was created with a newer version of DuckDB.

Newer DuckDB version might introduce backward incompatible changes (possibly guarded by compatibility settings).
See the storage page for migration strategy and more information: https://duckdb.org/internals/storage
```

`metis serve` (v1.5.6) on a workspace whose `metis.duckdb` was created by
the 2.x engine prints each of those lines prefixed with `duckdb: `, then
`metis: duckdb failed to open metis.duckdb (exit status 1)`, and exits 1.
`metis doctor` says "all good" (it never opens `metis.duckdb`), and
`metis run` works (it does not use `metis.duckdb`). In `examples/incremental`
the seed script creates `erp.duckdb`; after a run on v2.0.1 that file
gives the same error in v1.5.6.

A v1.5.6 file stays readable by v1.5.6 after v2.0.1 has written to it,
even when attached with `STORAGE_VERSION 'v2.0.1'`. `-storage-version
v1.5.6` on the CLI and `ATTACH ... (STORAGE_VERSION 'v1.5.6')` create
files that v1.5.6 opens. Parquet is not affected.

### Workarounds used (scratch only)

None of these is committed. Scratch files are in `spike/`.

- `mssql`: the `.info` written by `INSTALL mssql FROM community` in a
  scratch folder, copied next to the bundled file. A hand-written `.info`
  works too.
- `httpserver`: `INSTALL httpserver FROM query_farm` in a scratch folder,
  the file and its `.info` copied to `repositories/query_farm/` in a copy
  of the 2.x folder, and the trust file in a scratch `HOME`
  (`HOME=<scratch>` for metis and the engine).
- metis: a local patch built into the scratch folder: preamble with
  `SET extension_directories`, `DUCKDB_AGENT_MODE=0` in the engine's
  environment, `LOAD httpserver FROM query_farm` in serve and doctor, and
  the doctor path for `httpserver` under `repositories/query_farm/`.
  With it, the only failing tests were the three unit tests that compare
  the exact preamble and serve stdin text: `TestPreamble` (preamble
  change), `TestStartServesAPI` and `TestStartErrors/load` (the `LOAD
  ... FROM query_farm` change).
- `smoke.sh`: a copy that puts the trust file into the fresh home and
  ignores that one file in the "nothing written to the home folder"
  check. It passed: doctor, run, serve, and nothing else written to the
  home folder. The trial folder name also breaks the smoke platform check
  (`check-doctor.sh` takes the platform from the folder name, and
  `${dist##*-}` gives `duckdbv2.0.1`), so the copy ran on a folder named
  `...-osx_arm64`.
- SQL Server: `TRUST_SERVER_CERTIFICATE true` on the 2.x secret.

### Could not check

- `scripts/check-offline-ui.mjs` inside `sandbox-exec`: Chrome does not
  start there on this machine (`Chrome connection closed`), for v1.5.6 as
  well, so it is an environment limit. It ran as in CI instead, with its
  deny-all proxy and the CSP: OK on v1.5.6 and on the patched 2.x folder.
  `metis serve` itself ran fully offline in the `smoke.sh` copy.
- Windows authentication (no domain), and other platforms than
  osx_arm64 (#2 runs on whatever is pinned after #58).

### Code changes needed before the pin can move (input for #58)

1. `internal/engine/engine.go`, `Preamble`: `SET extension_directories =
   ['<tool>/extensions']` instead of `SET extension_directory` (works on
   v1.5.6 too). Breaks `TestPreamble` in `engine_test.go` (it expects
   the old text); no other test.
2. `internal/engine/engine.go`, `command`: add `DUCKDB_AGENT_MODE=0` to
   the engine's environment. `internal/server/server.go`
   (`withoutForeground`) already copies the environment, so it keeps the
   variable. Breaks no test (the spike patch had it, all tests passed
   apart from those listed under 1 and 6).
3. `scripts/build.sh`: write `<name>.duckdb_extension.info` next to each
   community extension (`mssql`), either generated in the format above
   or by running the bundled CLI's `INSTALL ... FROM community` on each
   build runner (the release builds run natively per platform). The
   version field must match the extension. No Go test involved.
4. `scripts/build.sh` and `versions.env`: fetch `httpserver` from
   `https://duckdb-extensions.query.farm/<ver>/<platform>/` into
   `extensions/<ver>/<platform>/repositories/query_farm/` with its
   `.info`, and pin the repository's public keys (or its trust file).
   `COMMUNITY_EXTENSIONS` loses `httpserver`. No Go test involved.
5. Trust for query_farm, a or b (owner decision, see questions; the
   alternative is to wait, see Watch). Not part of the spike patch, so
   which tests it breaks is unknown; a would need new tests for the
   engine environment, b changes the serve stdin that
   `TestStartServesAPI` compares:
   - a. `internal/engine/engine.go`: run the engine with `HOME` (and
     `USERPROFILE` on Windows) set to a folder in the distribution that
     holds `.duckdb/extension_repositories/query_farm.duckdb_extension.repo.json`.
     Side effects: `~` in user SQL and the default `secret_directory`
     follow the fake home. `SET home_directory` back to the real home
     after `LOAD httpserver FROM query_farm` restores `~` (checked);
     `secret_directory` stays at the fake home and would need its own
     `SET`. Could be limited to the serve engine and doctor's `LOAD`
     check, as only they load `httpserver`.
   - b. `internal/server/server.go`, `input`: `SET
     allow_extension_repositories = 'allowed'; CREATE EXTENSION
     REPOSITORY IF NOT EXISTS query_farm WITH PREFIX '...' USING PUBLIC
     KEY '...'`. Writes into the user's real home and leaves a trusted
     repository behind for every other DuckDB they run; breaks the
     `smoke.sh` home check.
6. `internal/server/server.go`, `input`, and `internal/engine/engine.go`,
   `LoadExtension` and `ExtensionPath` (used by `cmd/metis/doctor.go`):
   `LOAD httpserver FROM query_farm` and the `repositories/query_farm/`
   path on 2.x. v1.5.6 cannot parse that `LOAD`, so this only works once
   the pin is 2.x (no build that supports both). Breaks
   `TestStartServesAPI` (compares the serve stdin) and
   `TestStartErrors/load` (its fake engine fails only on the exact
   `LOAD httpserver;` line) in `server_test.go`.
7. README "Credentials": the self-signed certificate note, and
   `TRUST_SERVER_CERTIFICATE true` for servers without a trusted
   certificate (owned by #57 for now).
8. `docs/upgrading.md` (#57): the storage error above, the SQL changes in
   5, and that `-storage-version v1.5.6` keeps a file readable by 1.5.
9. `scripts/smoke.sh`: the platform passed to `check-doctor.sh` is
   `${dist##*-}`, which gives `duckdbv2.0.1` for a trial folder
   (`metis-<ver>-<platform>-duckdbv2.0.1`). Affects only trial builds made
   with a `DUCKDB_VERSION` override; once the pin is 2.x the folder name
   ends in the platform again. Take the platform from the name before the
   `-duckdb` suffix, or from `doctor` itself.
10. Optional: `QUERY_FARM_TELEMETRY_OPT_OUT=1` in the engine environment,
    so the telemetry ping stays off even if `httpfs` is ever shipped;
    `scripts/smoke.sh` network probe to `extension_directories`; pin
    extension SHA-256 in `versions.env` (side finding above).

## Spike results (Quack)

Checked 2026-11-24 on osx_arm64 (#66): the pinned folder from
`scripts/build.sh` (v1.5.6) and the trial folder from
`DUCKDB_VERSION=v2.0.1 scripts/build.sh`, the `quack` and `httpfs`
extensions downloaded for the spike only, DuckDB-WASM from npm, headless
Chrome. Scratch files are in `spike/quack/`.

**Verdict: go for Quack as the UI transport on DuckDB 2.x, no-go on
1.5.x.** A static page on 127.0.0.1 with DuckDB-WASM loads the WASM
`quack` extension from its own origin, attaches to a local Quack server
through a same-origin proxy, under the metis CSP, with no request leaving
the machine. Types arrive intact and 10M rows reach the page in about
1.5 s. What blocks using it today is the UI, not the protocol:

- Duck-UI v2.5.x can attach a Quack server, but it always installs
  extensions from `extensions.duckdb.org` (blocked offline), has no way to
  preconfigure the attachment from `env.js`, and pins a DuckDB-WASM 1.5.5
  build, which cannot talk to a 2.x server.
- On 1.5.x the Quack client only reaches the remote `main` schema and has
  no `CONNECT`, so the catalogs from `sources.sql` (`erp.dbo.x`) are only
  reachable through `m.query('...')`. Not usable as the metis UI.

Recommended path: a Duck-UI change upstream (see [Paths](#paths)), with
the metis side done once Duck-UI ships a DuckDB-WASM 2.0.x build. The UI
then needs no `httpserver`, no Query.Farm repository, no trust file and no
`-unsigned`, which is part of #58: changes 4 to 6 and 10, and the
`-unsigned` work.

### Versions

| | Version | Note |
|---|---|---|
| CLI | v1.5.6 `069cc9f9b5`, v2.0.1 `8d78114e90` | |
| `quack`, native osx_arm64 | v1.5.6: 26 MB; v2.0.1: 46 MB | core extension, loads offline without `.info` |
| `httpfs`, native osx_arm64 | v1.5.6: 16 MB; v2.0.1: 19 MB | needed by the 2.x server (difference 2) |
| DuckDB-WASM `1.33.1-dev64.0` (npm) | DuckDB v1.5.5 | `duckdb-eh.wasm` is byte-identical to the one in the Duck-UI v2.4.0 bundle; Duck-UI v2.5.1 and `main` still pin this version |
| DuckDB-WASM `1.33.1-dev124.0` (npm, published 2026-11-24) | DuckDB v2.0.1 | new bundles `base` and `threads` instead of `mvp`, `eh`, `coi`. The npm `latest` tag still points to `1.33.1-dev57.0` |
| WASM `quack` | v1.5.5 `wasm_eh` 0.7 MB (`c154811`); v2.0.1 `wasm_eh` 1.45 MB (`3bc63c01f8`) | |

WASM `quack` on extensions.duckdb.org (HTTP status, checked 2026-11-24):

| | `wasm_eh` | `wasm_mvp` | `wasm_threads` |
|---|---|---|---|
| v1.5.5, v1.5.6, v2.0.0 | 200 | 200 | 200 |
| v2.0.1 | 200 | 404 | 200 |

`httpfs` has the same pattern. The 2.0.1 `base` bundle loads extensions
from the `wasm_eh` path, the `threads` bundle from `wasm_threads`.

### Checklist

| Question (#66) | Result |
|---|---|
| Server on 1.5.6 | OK: stdin as metis does it, `LOAD quack; SELECT listen_uri, listen_url FROM quack_serve('quack:127.0.0.1:<port>', token = '<token>')`. Selecting only those columns keeps the token out of the output |
| Server on 2.0.1 | OK the same way, but only with `httpfs` next to `quack` (difference 2) |
| `duckdb -serve quack` (2.x) | not usable as is: binds `localhost:9494`, prints a random token on stdout, ends when stdin closes |
| CLI client, wrong token | `Invalid Input Error: Authentication failed` |
| 1.5 client to 2.0 server, and back | fails (difference 1). Client and server must have the same major version |
| WASM `quack` from our own origin | OK on both: `db.open({extensionRepository: '<origin>/ext'})` or `SET custom_extension_repository`. The engine fetches `<repo>/<version>/<wasm platform>/quack.duckdb_extension.wasm` (and `httpfs` on 2.x). Signature checks stay on |
| Duck-UI's own WASM (v1.5.5) speaks Quack | yes, to a 1.5.6 server. Not to 2.x |
| WASM `ATTACH` with the network off | OK through a `/quack` proxy on the page origin, strict CSP unchanged. Directly to the engine port it is blocked by `connect-src 'self'`; with the engine origin added to `connect-src` it works too, because Quack answers CORS with `*` |
| `CONNECT m` in WASM | 2.x: OK, the whole session runs on the server, `other.dbo.t` and `COPY ... TO` work. 1.5.x: `Parser Error: syntax error at or near "CONNECT"` |
| Type list | identical, see below |
| 10M rows | 1.44 to 1.46 s (2.0.1), 2.18 to 2.26 s (1.5.5), see below |
| Headers, token, Duck-UI | see below |

### Headers

- Same origin: the page attaches to `quack:127.0.0.1:<ui-port>`, so the
  WASM client posts to `http://127.0.0.1:<ui-port>/quack`. A proxy route
  on the UI server forwards it to the engine. The browser then sends no
  preflight and needs no CORS header. All Quack traffic is `POST /quack`
  (requests of 56 B to a few hundred bytes, responses up to about 5.3 MB each
  in this test; `quack_target_batch_bytes` caps a batch at 32 MiB). `GET
  /quack` answers a text banner. The spike's Node proxy kept no state and
  made a new upstream request per call; that worked.
- COOP and COEP: not needed for the `eh` and `base` bundles (same result
  with `crossOriginIsolated` false). The `threads` bundle needs them; metis
  already sends `same-origin` and `credentialless`, and the `threads` run
  passed with them.
- The Quack server answers `OPTIONS` with `Access-Control-Allow-Origin:
  *`, `Allow-Headers: *`, `Allow-Methods: GET, POST, OPTIONS`, and `*` on
  every response, like httpserver. The proxy must drop those headers, as
  the `/api/` proxy does today.
- CSP: unchanged (`connect-src 'self' data: blob:`). The WASM extension
  files are served from the same origin.

### Token

- The WASM client sends the token once, inside the first `POST /quack`
  body (the connection request, DuckDB's binary format, the token bytes
  readable as is). Later requests carry the server's session id, not the
  token. It is never in a URL or an HTTP header, and the engine logs
  nothing about it unless `enable_logging('Quack')` is on.
- Given as a secret (`CREATE TEMPORARY SECRET (TYPE quack, TOKEN ...,
  SCOPE 'quack:127.0.0.1:<port>')`, then `ATTACH ... (TYPE quack)`), it is
  not readable through `duckdb_databases()` or `duckdb_secrets()` in the
  browser engine. Duck-UI does exactly this.
- The cost: the browser holds a token the engine accepts. Today the
  browser holds a separate UI key and the `/api/` proxy swaps it for the
  engine token. With Quack the proxy would have to rewrite the first
  request body to keep that, which depends on a beta binary format. The
  engine port also answers CORS `*` and does not check `Host`, so the token
  and the random port are the only guard against other pages, as with
  httpserver today. An authentication macro
  (`quack_authentication_function`) sees only the session id and the two
  tokens, not headers.

### Type list

The M0 types, as the DuckDB types `mssql` maps them to (a row of maximum
values, a row of minimum values, a row of NULLs), in a DuckDB table on the
server. A hash over every column (`md5(concat_ws('|', ...))`, timestamps
as epoch numbers) computed on the server, in the native CLI client, and in
the browser after copying the rows into a local temp table: the same three
hashes on 1.5.6 with WASM 1.5.5 and on 2.0.1 with WASM 2.0.1. `typeof()` in
the browser gives the server types unchanged (`TIMESTAMP WITH TIME ZONE`,
`DECIMAL(19,4)`, `DECIMAL(10,4)`, `UUID`, `BLOB`, `VARCHAR` with 100k
Polish/CJK characters, `TIMESTAMP_NS`, `TIMESTAMP`, `TIME`,
`DECIMAL(38,10)`, `BOOLEAN`).

Unlike httpserver's JSON, `DECIMAL` stays exact (Arrow `Decimal[38e+10]`).
What a UI must still handle in JavaScript: Arrow hands `DECIMAL` over as
the unscaled integer (`9223372036854775807` for `922337203685477.5807`),
and `TIMESTAMP_NS` as a float of milliseconds, which loses the
nanoseconds. WASM 1.5.5 casts `TIMESTAMPTZ` to text in UTC (no time zone
data in that build); 2.0.1 uses the browser's zone. Duck-UI has its own
decoders for its WASM results (`cellDecoders.ts`); not checked against
these values.

### Numbers

`SELECT * FROM m.big LIMIT n`, the M0 shape (`bigint`, `int`,
`decimal(18,2)`, `timestamp`, `varchar`), into an Arrow table in the page
(`conn.query`), through the proxy, three runs each for 10M. Peak RSS is
the sum over all Chrome processes of the profile.

| | 1M rows | 10M rows | Peak Chrome RSS, 10M |
|---|---|---|---|
| WASM 2.0.1 `base` vs server 2.0.1 | 0.17 s | 1.44 to 1.46 s | 4.45 to 4.47 GB |
| WASM 1.5.5 `eh` vs server 1.5.6 | 0.23 s | 2.18 to 2.26 s | 3.84 to 4.09 GB |

Idle page with the engine loaded: about 1.3 GB. The 10M result is an Arrow
table of 509 MB in 4883 batches; about 430 MB crossed the proxy in 104
requests. The engine stays small: peak RSS 123 MB (1.5.6) and 416 MB
(2.0.1) while serving these runs, against 2.4 GB for the same row count
through httpserver in M0 (553 MB of JSON in 8.4 s, which Duck-UI could not
show). A UI still needs a row limit: the browser holds every row twice
(WASM heap and Arrow in JS), and 10M rows of five columns are already about
3 GB above idle.

`count(*)` and `sum()` over `m.big` take 3 to 6 ms: the aggregate runs on
the server.

### Catalogs and schemas

Server with a second catalog `other` (schema `dbo`, as `ATTACH ... (TYPE
mssql)` gives) and a schema `s2` in its main file:

| From the browser | 1.5.5 vs 1.5.6 | 2.0.1 vs 2.0.1 |
|---|---|---|
| `information_schema.tables` for `m` | empty (Duck-UI asks the server with `quack_query_by_name`) | lists `main`, `s2` and also `dbo.t` from `other`, which then cannot be queried as `m.dbo.t` |
| `FROM m.s2.t` | `Table with name t does not exist!` | OK |
| `FROM m.query('FROM other.dbo.t')` | OK | OK |
| `CONNECT m`, then `FROM other.dbo.t`, `SHOW DATABASES`, `COPY ... TO` | no `CONNECT` | OK; `COPY` writes on the server, relative to its working directory |
| `USE m`, then unqualified names | OK for `main` | OK |
| `CREATE TABLE m.w AS ...` | OK | OK |

So the usable shape for metis is `ATTACH` plus `CONNECT` on 2.x: the
editor's SQL then runs as on the engine, `sources.sql` catalogs included.

### Concurrency and cancel

- Not serialized like httpserver on v1.5.6: on 2.0.1 a small query from a second
  client answered in about 0.2 s (CLI start included) while a 4 s query
  ran. One long query no longer blocks the UI.
- Cancel from the page does not work: the WASM worker waits in one
  synchronous request for the whole query (a 45 s query was a single
  `POST` of 45.8 s), and `cancelSent()` returned false. Closing the tab, with
  and without the proxy, did not stop the query on the server; it ran to
  the end. Quack has `quack_cancel(catalog, connection_id)` on the client
  side, which this spike did not try (it needs a second engine in the
  page, or metis calling it). Restart stays the real cancel.

### Offline

- Engine: the 2.0.1 server started under `sandbox-exec` with outbound
  network denied except loopback and an empty `HOME`; a CLI client in the
  same sandbox attached, ran `CONNECT` and queries. `HOME` stayed empty. A
  `curl` to extensions.duckdb.org with the same profile failed, so the
  profile works.
- Browser: Chrome was not run under `sandbox-exec` (#56 found it does not
  start there on this machine). Instead, as `scripts/check-offline-ui.mjs`
  does: a deny-all proxy for Chrome, the metis CSP, and the DevTools
  network log of the page and its workers. In every run no page or worker
  request went to a host other than 127.0.0.1; the proxy saw only Chrome's
  own background requests (the `CHROME_BACKGROUND` hosts). With the
  extension repository on the page origin, DuckDB-WASM did not try
  `extensions.duckdb.org` at all.

### Differences found

1. **No wire compatibility across major versions.** 2.0.1 client to a 1.5.6
   server: `IO Error: Failed to send message: HTTP Error: Request returned
   HTTP 500 for HTTP POST to 'http://127.0.0.1:<port>/quack'`. 1.5.6 client
   to a 2.0.1 server: `Serialization Error: Failed to deserialize: expected
   end of object, but found field id: 2`. 1.5.5 to 1.5.6 works. The
   DuckDB-WASM in the UI must move with the engine pin.
2. **The 2.x server needs `httpfs`.** Without it `quack_serve` fails:
   ``Invalid Configuration Error:  DuckDB currently has a read-only crypto
   module loaded. Please ensure httpfs is loaded using `LOAD httpfs`, or for
   DuckDB database files consider READONLY mode. ...`` With `httpfs` in the
   extension directory it autoloads and the server starts. So 2.x ships
   `quack` and `httpfs` (65 MB native on osx_arm64) instead of `httpserver`
   (46 MB from Query.Farm). 1.5.6 needs only `quack`.
3. **The WASM `quack` client on 2.x autoloads WASM `httpfs`** (0.8 MB) from
   the same repository; 1.5.5 does not.

### Paths

Duck-UI v2.5.0 (2026-10-22, PR #76) added "Remote DuckDB (Quack)": a form
that runs, on the in-browser engine, `INSTALL quack; LOAD quack; CREATE
OR REPLACE TEMPORARY SECRET ... (TYPE quack, TOKEN ..., SCOPE ...);
ATTACH 'quack:<host>' AS <alias>` (`src/lib/quack.ts`). The token is
stored AES-encrypted per profile in IndexedDB and attached again on boot.
The explorer lists a Quack catalog through `quack_query_by_name`. v2.5.1
(PR #79) also offers it under "Add connection". There is no `CONNECT`, no
`env.js` key for it, and the engine is opened with only
`allowUnsignedExtensions` (`wasmConnection.ts`), so `INSTALL quack` goes to
extensions.duckdb.org. Both Quack PRs came from the maintainer's own
branches and were merged within a day; how outside PRs are handled was not
checked.

What metis needs from the UI, whatever the path:

1. the extension repository on the page origin (one config value);
2. a Quack attachment from `env.js` (host = the UI origin, token), not
   stored in IndexedDB, followed by `CONNECT`;
3. a DuckDB-WASM 2.0.x build, matching the engine.

| Path | What | Rough effort | Risk |
|---|---|---|---|
| a. Duck-UI upstream | PR 1: `DUCK_UI_DUCKDB_EXTENSION_REPOSITORY`, passed as `extensionRepository` to `db.open`. PR 2: `DUCK_UI_QUACK_HOST`, `DUCK_UI_QUACK_TOKEN`, `DUCK_UI_QUACK_ALIAS` for a preconfigured attachment, with an option to `CONNECT` to it. Ask the maintainer about the DuckDB-WASM 2.0 bump (bundle names changed, the 2.0 SQL changes) | 0.5 day for PR 1, 1 to 2 days for PR 2 with tests; the WASM 2.0 bump is the maintainer's, timing unknown | upstream acceptance and timing |
| b. Duck-UI patch at build time | The same changes as a patch on a pinned Duck-UI tag, built from source in `scripts/build.sh` | 1 to 2 days, plus a Node or Bun toolchain in the build (today the release tarball is used as is) and rebasing the patch on each bump | owning a fork; patching the minified chunks instead would be fragile |
| c. Own minimal UI (#22) | Editor, result grid, catalog tree, on DuckDB-WASM plus `quack`, with `CONNECT` | 2 to 4 weeks for a first usable version | everything Duck-UI does now is ours |

metis side for any of them, once the pin is 2.x: `quack_serve` instead of
`httpserve_start` in the serve engine; `quack` and `httpfs` in the build
instead of `httpserver`; the WASM `quack` and `httpfs` for `wasm_eh` (and
`wasm_threads` if that bundle is used) served from the tool folder under
the UI origin; a `POST /quack` proxy route (streaming; the 256 MB cap per
response no longer limits a result, which arrives in many responses);
`env.js` keys; a new readiness probe (no HTTP query endpoint any more);
the offline check updated. About 2 to 3 days with tests. This replaces
code changes 4 to 6 and 10 of "Spike results (DuckDB 2.0.1)" and the
`-unsigned` work in #58; 1 to 3 and 7 to 9 stay.

Recommendation: path a. Start with PR 1 (small, useful for any offline
deployment of Duck-UI) and an issue for PR 2 and the WASM 2.0 bump. If
upstream has not moved by the end of 2026, path b with the same patch,
since DuckDB 1.5 support ends in March 2027. Path c only if #22 is wanted
for other reasons.

### Open risks

- Quack is beta: the wire format may change in a 2.0.x patch, and the
  engine and the WASM build must then move together.
- DuckDB-WASM 2.0.1 is a dev release published 2026-11-24, not on the
  npm `latest` tag yet.
- No cancel from the UI (see above); restart stays the cancel.
- Browser memory: a result is held in the WASM heap and as Arrow in JS; a
  UI needs a row limit. Duck-UI's behaviour on 10M rows over Quack was not
  checked.
- The UI key separation is lost (see Token).
- The 2.x catalog listing quirk: tables of other server catalogs are
  listed under the attachment but cannot be queried that way; with
  `CONNECT` this does not matter.

### Could not check

- Duck-UI itself against a Quack server under the metis CSP: it would
  stop at `INSTALL quack` (no setting for the repository), so the page in
  `spike/quack/www/` stood in for it, with the statements Duck-UI runs.
- Linux, Windows, Firefox, Safari; Chrome under `sandbox-exec`.
- SQL Server as the source of the type list: the M0 types were built as
  the DuckDB types `mssql` returns, which is all the transport sees.
- `quack_cancel`, reconnects (`quack_enable_reconnects`), and an engine
  restart while a page is attached.

## Spike results (user extension folder)

Checked 2026-12-16 on osx_arm64 (macOS 27.2.1, #100 for #85): the bundled
CLI v2.0.1 `8d78114e90` from a `scripts/build.sh` folder, with `fts`
(`623ee80e0b`) and `spatial` (`37bff11aea`) from extensions.duckdb.org and
the community extension `h3` (v2.0.1), each downloaded by hand and
unpacked into a second folder in the layout `v2.0.1/osx_arm64/`. Two
setups, as metis builds them, with the user folder as the second entry:
`SET extension_directories = ['<tool>/extensions', '<user>']`.

- run: the `metis run` preamble (`engine.Preamble`), no `-unsigned`.
- serve: `-unsigned`, `engine.Repositories`, the preamble, `LOAD
  httpserver FROM query_farm`, `allow_extension_repositories =
  'forbidden'`, as in `server.input`. Read back:
  `allow_unsigned_extensions = false`.

Each case ran with the network on, and the main ones again under
`sandbox-exec` with outbound network denied; the results were the same.

**Verdict: yes for core extensions.** A signed core extension copied by
hand into the second folder loads with a plain `LOAD`, without a `.info`
file, in both setups, with signature checks on. A community extension
needs the `.info` file, as for `mssql`.

| Case | run | serve |
|---|---|---|
| `fts`, `spatial`, no `.info` | OK | OK |
| `fts` with the `.info` INSTALL writes | OK | OK |
| `fts` with one byte changed | refused (A) | refused (A) |
| `h3`, no `.info` | refused (A) | refused (A) |
| `h3`, no `.info`, `LOAD h3 FROM community` | refused (B) | refused (B) |
| `h3` with the `.info` INSTALL writes | OK | OK |
| `h3` with a `.info` in the `duckdb_write_info` format | OK | OK |

(A) `IO Error: Extension "<user>/v2.0.1/osx_arm64/<name>.duckdb_extension"
could not be loaded because its signature is either missing or invalid
and unsigned extensions are disabled by configuration.`

(B) `IO Error: Extension 'h3' was not installed from repository
'community'`

Other findings:

1. The files downloaded by hand have the same SHA-256 as what `INSTALL
   fts` and `INSTALL h3 FROM community` fetch on 2.0.1.
2. Without a `.info`, `duckdb_extensions()` shows the extension with
   `install_mode` `UNKNOWN` and an empty `installed_from`; with one,
   `REPOSITORY` and `core` or `community`.
3. The first `extension_directories` entry wins. With a changed `excel`
   in the user folder as the second entry, `LOAD excel` loads the shipped
   one; with the user folder first, it fails with (A). So a user folder
   second cannot replace a shipped extension. But `install_path` in
   `duckdb_extensions()` then names the user folder's file, not the one
   loaded, so `metis doctor` must not rely on it.
4. `duckdb_write_info` refuses `h3`: it is built for DuckDB's C API
   (metadata field 3 `C_STRUCT`, not `CPP`). There field 4 is the DuckDB
   version (`v2.0.1`) and field 5 the lowest C API version (`v1.2.0`),
   the other way round from `CPP` extensions. A `.info` with the same
   fields, version 103 from field 4, loads. The Go port for `metis ext
   add` must handle both kinds.
5. Autoload works from the second folder: `stem()` loads `fts` without
   `LOAD`. `spatial` is not autoloaded on 2.0.1 at all, also from a
   single folder with the `.info` INSTALL writes, so it needs an explicit
   `LOAD spatial`.
6. Not caused by a user folder, but found here: with the network on,
   `INSTALL h3 FROM community` succeeds in the serve setup, after
   `allow_extension_repositories = 'forbidden'`, and writes `h3` and its
   `.info` into the first entry, the tool folder. Neither that setting
   nor `autoinstall_known_extensions = false` stops an explicit `INSTALL`
   from the built-in repositories. Offline it fails with `Could not
   establish connection`. Fixed in #103 with `http_proxy` (see
   [Offline extension loading](#offline-extension-loading)).

### Could not check

- linux_amd64, linux_arm64 and windows_amd64 were checked later, with
  the same results, also for Windows paths with spaces and non-ANSI
  characters and a folder under `%APPDATA%`: see [Spike results
  (linux_amd64 and windows_amd64)](#spike-results-linux_amd64-and-windows_amd64).
- Other community extensions built for the C++ ABI; only `h3` (C API)
  was tried.
- A read-only user folder (only the trust folder was checked read-only,
  see `TestRealReadOnlyTrustFolder`).
