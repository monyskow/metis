<img src="docs/logo/metis-logo.svg" alt="metis" height="48">

# metis

A portable, offline SQL workbench and ETL runner built on the DuckDB CLI.
Scripts are plain DuckDB SQL, the hand-off format is Parquet, and the whole
tool is one folder you unzip. See [docs/vision.md](docs/vision.md),
[docs/architecture.md](docs/architecture.md) and [docs/plan.md](docs/plan.md).

Status: M2. `metis serve` (the default command), `metis run`,
`metis doctor` and `metis init` work.

## Build

Needs Go, bash, curl, tar and unzip (on Windows: Git Bash). Downloads are cached in `build/cache`.
The DuckDB CLI and extensions are checked against the SHA-256 values in
[checksums/](checksums/); a mismatch or a missing value fails the build. After
changing the pin, refresh them with `scripts/update-checksums.sh <duckdb version>`.

```sh
scripts/build.sh            # host platform
scripts/build.sh linux_amd64
```

The result is `dist/metis-<version>-<platform>/`:

```
metis
bin/duckdb
extensions/<duckdb version>/<platform>/*.duckdb_extension
README.md                       (short user guide, from package/README.md)
```

metis blocks extension downloads by pointing DuckDB's `http_proxy` at a
port nothing listens on: `INSTALL` from DuckDB's repositories fails in
`metis run` and `metis serve`, also with the network on. The block holds
only until SQL runs `RESET http_proxy` or `SET http_proxy = ...`. To make
it one-way in `metis serve`, set `lock_configuration = true` in a
`-sql-after` file.

Pinned versions live in [versions.env](versions.env). To try another DuckDB
release without changing the pin, set `DUCKDB_VERSION`, e.g.
`DUCKDB_VERSION=v2.0.1 scripts/build.sh`. The extensions follow the same version.
Such a build goes to `dist/metis-<version>-<platform>-duckdb<duckdb version>/`,
next to the pinned one; scripts that look for `dist/metis-*-<platform>` ignore it.
Without a checksum file for that version, the build warns that the downloads
are not verified and goes on.

## Releases

The repository has no CI. Releases are built locally with
`scripts/build.sh` for linux_amd64, linux_arm64, osx_arm64 and
windows_amd64, and each zip is checked by hand on a clean VM:
[docs/release-checklist.md](docs/release-checklist.md).
[scripts/smoke.sh](scripts/smoke.sh) runs `metis doctor`, examples/shop
and `metis serve` from an unzipped folder. There is no build for Intel
Macs (osx_amd64) or Windows on Arm: the SQL Server extension has no
upstream build for them. The zips and `SHA256SUMS` are published as a
[GitHub release](https://github.com/monyskow/metis/releases).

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

Run `metis` in any folder (or double-click `metis.exe`): it opens the SQL
UI in the browser, on an in-memory database, with no setup. The folder is
the workspace: relative paths in SQL, such as `FROM 'data/x.parquet'`, start
there. See [SQL in the browser](#sql-in-the-browser).

```sh
cd my-data
metis                           # same as: metis serve
```

Don't run it from the tool folder itself: files you write there are lost
when you replace the tool with a new version. metis warns when you do.

For connections and scheduled scripts, a workspace holds `sources.sql`
(the connections, run first by every command; optional) and numbered
scripts in `scripts/` (what `metis run` runs). `metis init` creates both
with examples, but you can also write them by hand:

```sh
metis init my-workspace         # optional: sources.sql, scripts/, .gitignore
cd my-workspace
metis doctor
metis run                       # all stages
metis run -stage-filter 10,20   # some stages
metis run scripts/10_a.sql      # one script
metis run -env prod             # sources.prod.sql instead of sources.sql
```

Each run writes `logs/run-<timestamp>.log` and `logs/run-<timestamp>.json`.
Exit codes: 0 ok, 1 failed, 2 bad arguments, 130 interrupted. The exact
exit codes, log line format and report schema are frozen and described in
[docs/architecture.md, Stable interface](docs/architecture.md#stable-interface).

In a terminal, a stage that runs longer than about 2 seconds shows one
progress line on stderr, redrawn every 2 seconds, such as
`stage 10: 1.2 GB written, 0:42 elapsed`. The bytes are the sizes of the files
under `data/` that the stage created or changed, so a rerun that
overwrites its files counts them too. DuckDB cannot count rows while a
`COPY` runs. The line is wiped before any other output, and it never
reaches the log or the report. With stderr redirected (scheduled jobs,
pipes) it is not printed.

[examples/shop](examples/shop) is a four-stage workspace over SQLite and
Parquet that runs without network.

A metis release that bundles a new DuckDB can change how your scripts
and database files behave. What to check before and after such an
upgrade: [docs/upgrading.md](docs/upgrading.md).

### Where a Parquet file came from

After a stage ends `ok`, `metis run` writes key-value metadata into every
`.parquet` file under `data/` that the stage created or changed. There is
no flag; it is always on. Keys a script set with `KV_METADATA` stay, and
the `metis.*` keys of an earlier run are replaced:

| Key | Value |
|---|---|
| `metis.query` | The text of every script of the stage, each under a line `-- script: <path>`. String literals of `sources.sql` and the values of [stored secrets](#stored-secrets-metis-secret) show as `<hidden>` |
| `metis.version` | The metis version |
| `metis.duckdb_version` | The bundled DuckDB version |
| `metis.written_at` | When metis wrote the metadata, UTC, RFC 3339 (`2026-12-16T02:30:01Z`) |

`metis.query` lists every script of the stage because metis does not
parse SQL. Scripts in one stage may run at the same time, so metis cannot
tell which one wrote the file. Give a script a stage of its own to get its
text alone.

Only those two kinds of values are hidden. A password or token typed
straight into a script lands in `metis.query` as it is, and anyone who
gets the Parquet file can read it. Keep credentials in `sources.sql` or
in stored secrets.

```sql
SELECT decode(key) AS key, decode(value) AS value
FROM parquet_kv_metadata('data/raw/orders.parquet');
```

metis rewrites only the footer at the end of the file, in place, so this is
fast even for big files. When that write fails (a full disk), metis puts
the old footer back. If metis is killed during that short write, or the
old footer cannot be put back, the file can be left unreadable: run the
stage again. In the second case the stage fails. Files outside `data/`,
files of a failed or cancelled stage and encrypted Parquet files get no
metadata. After CTRL+C metis stops tagging. A file that cannot get it is
named in the log (`<path>: Parquet metadata not written: <error>`), and
the run still succeeds.

### Extensions metis does not ship

metis ships `mssql`, `httpserver`, `sqlite_scanner`, `postgres_scanner`,
`mysql_scanner` and `excel`, and never downloads extensions while it
runs. To use another DuckDB core or community extension, such as `fts`,
`spatial` or `h3`, fetch it once into the workspace on a machine with
network:

```sh
metis ext add fts          # current folder as the workspace
metis ext add -w ~/etl h3
```

`metis ext add <name>` downloads the extension for the DuckDB version and
platform of this metis (the ones `metis doctor` shows) from DuckDB's core
repository, or from the community repository when core does not have it,
and puts it into the workspace's `extensions/` folder:

```
<workspace>/extensions/v2.0.1/osx_arm64/fts.duckdb_extension
<workspace>/extensions/v2.0.1/osx_arm64/fts.duckdb_extension.info
```

No other repository is used. Then `LOAD fts;` works offline in `metis run`
scripts, `sources.sql` and `metis serve`, also when the workspace is
copied to a machine without network (of the same platform). Some
extensions, such as `spatial`, never load on their own and always need
the `LOAD`. Running `ext add` again replaces the file. On Windows it
cannot while a running `metis serve` (or another running metis) has the
extension loaded: `ext add` then leaves the old file as it is, exits 1
and asks you to stop `metis serve` and run `ext add` again. On macOS and
Linux the file is replaced, and the running serve keeps the copy it
loaded until it restarts. It exits 2 for a
name neither repository has for this version and platform (a typo, or an
extension not built for it) and for an extension metis ships, and 1 when
the download fails (no network). Some community extensions, such as
`crypto`, moved to the Query.Farm repository for DuckDB 2: their
community build downloads, but its `LOAD` fails with a message naming
that repository, which `ext add` does not use.

A core extension can also be copied by hand: download
`http://extensions.duckdb.org/v2.0.1/osx_arm64/fts.duckdb_extension.gz`
(the same version and platform), unpack it and put it into the folder
above. A community extension also needs the `.info` file that `ext add`
writes next to it.

- Signature checks stay on: a changed or unsigned file is refused.
- The tool folder is searched first, so a file in `extensions/` cannot
  replace an extension metis ships. One exception: `httpserver` ships
  from the Query.Farm repository and loads with `LOAD httpserver FROM
  query_farm`. A plain `LOAD httpserver` skips the shipped file and would
  load an `httpserver.duckdb_extension` from `extensions/` (still only a
  signed one). `metis serve` always loads its own. Don't put an
  `httpserver` file there; `metis doctor` reports one as a problem.
- After a metis upgrade with a new DuckDB version, run `metis ext add`
  again for each extension. `metis doctor` lists the extensions in the folder
  and flags the ones built for another DuckDB version or platform.
- Extensions you add are not part of the metis zip and not covered by
  `LICENSES/THIRD_PARTY_NOTICES.md`. Their licences are yours to check.

### Credentials

`sources.sql` and `sources.<env>.sql` are git-ignored, so a password can
sit in them. To keep it out of the file, read it from an environment
variable with DuckDB's `getenv()` inside a secret, and attach through the
secret. `ATTACH` itself only takes a literal string, so `getenv()` cannot
go there directly.

```sql
LOAD mssql;  -- CREATE SECRET does not autoload the extension, ATTACH does
CREATE SECRET erp_secret (
    TYPE mssql,
    HOST getenv('ERP_HOST'), PORT 1433, DATABASE 'erp',
    USER getenv('ERP_USER'), PASSWORD getenv('ERP_PASS')
);
ATTACH '' AS erp (TYPE mssql, SECRET erp_secret, READ_ONLY);
```

- `sources.sql` is not echoed to the run log, so neither the call nor the
  value shows up there.
- When a statement in `sources.sql` fails, `metis run` and `metis serve`
  hide what DuckDB quotes from it, in the terminal, the run log and the
  error: the `LINE n: ...` line and the `^^^` line under it become
  `LINE n: <sources.sql text hidden>`, and every quoted string of the file
  (`'...'`, `E'...'`, `$$...$$`, `"..."`; 4 bytes or longer, which is 4
  characters in plain ASCII) becomes `<hidden>`, for example a connection
  string in a failed `ATTACH`. A string that is one word (letters, digits,
  `_`) is hidden only as a whole word, so `'admin'` does not cut
  `administrator` apart. The error type, message and line number stay.
  Not hidden: an unquoted value or a quoted string shorter than 4 bytes
  that DuckDB repeats in its message (for example
  `Table with name x does not exist`), and anything a statement in
  `sources.sql` prints on purpose (`SELECT`, `.print`, `.shell`). Quote
  passwords, or better, use `getenv()` as above.
- An unset variable is an empty string. The run fails with
  `Field 'host' cannot be empty` (or `'user'`, `'password'`).
- The secret encrypts the connection by default (`USE_ENCRYPT true`) and
  checks the server's certificate. For a server with a self-signed
  certificate add `TRUST_SERVER_CERTIFICATE true` to the secret (see
  [docs/upgrading.md](docs/upgrading.md#sql-server-connections)).
- Postgres secrets (`TYPE postgres`) accept `getenv()` as well.
- This keeps the password out of files, not out of reach: anyone who can
  run SQL in that DuckDB (a script, or the browser UI of `metis serve`)
  can `SELECT getenv('ERP_PASS')`.

### Windows authentication

On Windows, metis can sign in to SQL Server as the Windows account that
runs it, with no user or password anywhere. Put `Trusted_Connection=yes`
in the connection string:

```sql
LOAD mssql;
ATTACH 'Server=sql01.corp.example.com,1433;Database=erp;Trusted_Connection=yes' AS erp (TYPE mssql, READ_ONLY);
```

- The login is the account of the `metis` process: the logged-in user for
  `metis serve`, the task's account for a scheduled `metis run`. SQL
  Server needs a login for that account (`CREATE LOGIN [CORP\etl] FROM
  WINDOWS`).
- Name the server by its full DNS name, not by an IP address. In a domain
  Windows signs in with Kerberos, which needs the server's name.
- Check the sign-in without connecting:
  `SELECT mssql_winsspi_auth_test('sql01.corp.example.com', 1433);`
  prints the account and `OK`, or the Windows error.
- For a server with a self-signed certificate add
  `TrustServerCertificate=yes` to the connection string.
- Windows only. On Linux use a SQL login as in [Credentials](#credentials).
- Tested with a local Windows account against SQL Server on the same
  machine (NTLM). A domain account with Kerberos is not tested yet (#3).

### Stored secrets: `metis secret`

Instead of setting the variable yourself, let metis keep the value. The
SQL stays the same (`PASSWORD getenv('ERP_PASS')`).

```sh
metis secret set ERP_PASS -w /srv/etl/shop    # asks twice, nothing echoed
metis secret list -w /srv/etl/shop            # names and status, never values
metis secret rm ERP_PASS -w /srv/etl/shop
printf '%s\n' "$PASS" | metis secret set ERP_PASS   # not a terminal: reads stdin
```

- The values live in `secrets.json` in the workspace. `metis init` adds
  `secrets.json*` to `.gitignore`; in a git repository that does not
  ignore it, `secret set` warns. If git already tracks it, run
  `git rm --cached secrets.json` and commit; values committed before stay
  in the history. How they are kept depends on the system:

  | System | Stored as |
  |---|---|
  | Windows | encrypted with DPAPI for the current Windows user |
  | macOS | encrypted (AES-256-GCM) with a random key kept in the login Keychain |
  | Linux and others | not encrypted, file mode 0600 (`secret set` says so) |

- `metis run` and `metis serve` decrypt them and give them to DuckDB as
  environment variables. `serve` reads them once at start: after a
  `secret set`, start `metis serve` again.
- A variable of the same name in the environment wins over the stored
  value. `secret set` warns about it, and `secret list` and `metis doctor`
  show `environment` for that name. An empty variable (`ERP_PASS=`) counts
  as unset: the stored value is used.
- The values are replaced by `<hidden>` in everything the engine prints:
  the terminal, the run log and error messages, also inside words. Query
  results in the browser UI are not touched. A value shorter than 4
  characters (or such a line of a multi-line value) is not hidden, as it
  would cut all output apart; `secret set` warns about it. Blank lines of
  a value are not hidden either.
- A value that cannot be decrypted stops `run` and `serve` with exit code
  2 and `secret NAME cannot be decrypted: ...`. That happens when another
  user runs metis on the workspace, or when the workspace was copied to
  another machine: run `metis secret set NAME` again there, as the user
  that runs the jobs. `metis doctor` lists such names as `CANNOT DECRYPT`.
- Names are upper case environment variable names (`A-Z`, `0-9`, `_`).
  `METIS_*` and the variables metis takes away from the engine
  (`DUCKDB_PAGER` and the like) are refused.
- Over SSH on macOS the login Keychain may be locked: run
  `security unlock-keychain` first. A locked Keychain is exit code 1, not
  2: setting the value again does not help.
- Windows Task Scheduler: set the secret while logged on as the account
  the task runs as. A task with "Run whether user is logged on or not"
  and a stored password should be able to decrypt. "Do not store
  password" (S4U) most likely cannot, as DPAPI then has no key for the
  user. Neither is tested yet.
- Same limit as above: SQL in that engine can still
  `SELECT getenv('ERP_PASS')`. This protects the value on disk, not from
  SQL.

## Scheduled runs

`metis run` is made for cron and the Windows Task Scheduler. What to know
first:

- **Where the results land.** In the workspace: `logs/run-<YYYYMMDD-HHMMSS>.log`
  and `logs/run-<YYYYMMDD-HHMMSS>.json`, local start time. The workspace is
  the `-w` folder, or the current folder without `-w`. Neither scheduler
  starts in your workspace, so always pass `-w` (or set the start folder).
- **What the exit code says.** 0 ok, 1 failed, 2 bad arguments, 130
  interrupted. Anything but 0 needs a look.
- **Errors before the run starts** (bad argument, engine missing) go to
  stderr and no log file is written. Redirect stderr somewhere, or you
  will not see them.
- **No environment needed.** metis finds DuckDB next to its own binary, so
  `PATH` does not matter. Call metis by its full path. Set `METIS_HOME`
  only if the `metis` binary does not sit in the tool folder.
- **Credentials from the environment.** If `sources.sql` or
  `sources.<env>.sql` reads passwords with `getenv()`
  ([Credentials](#credentials)), the scheduled job must see those
  variables. cron starts with almost no environment: keep them in a file
  only that user can read (`chmod 600`) and source it in the wrapper. Task
  Scheduler has no per-task variables: set them as user variables of the
  account the task runs as (`setx ERP_PASS ...` as that user, or System
  Properties, Environment Variables). Or store them with
  [`metis secret`](#stored-secrets-metis-secret) as that user: then the
  job needs no variables at all.
- **No overlap protection.** If a run is still going when the next one is
  due, both run. Space the schedule out, or use a lock (below).
- **No log cleanup.** Old logs stay in `logs/` until you delete them.

To read the newest report (with [jq](https://jqlang.org)):

```sh
r=$(ls -t /srv/etl/shop/logs/run-*.json | head -n 1)
jq -r '.status' "$r"
jq -r '.stages[].scripts[] | select(.status == "failed") | "\(.script) exit \(.exit_code)"' "$r"
```

### cron (Linux, macOS)

cron starts jobs in your home folder with a minimal environment.
`crontab -e`, then for example every night at 02:30:

```cron
30 2 * * *  /opt/metis/metis run -w /srv/etl/shop -env prod >>"$HOME/metis-shop.cron.log" 2>&1
```

The redirect keeps early errors that never reach `logs/`. Without it, cron
mails the output to the user (if mail is set up) or drops it.

To act on a failure, wrap the run in a small script and call that from
cron instead:

```sh
#!/bin/sh
# /srv/etl/shop-nightly.sh
cd /srv/etl/shop || exit 1
/opt/metis/metis run -env prod
code=$?
if [ "$code" -ne 0 ]; then
  report=$(ls -t logs/run-*.json 2>/dev/null | head -n 1)
  echo "metis run exited $code, report: ${report:-none}" | mail -s "ETL shop failed" ops@example.com
fi
exit "$code"
```

```cron
30 2 * * *  flock -n /tmp/metis-shop.lock /srv/etl/shop-nightly.sh >>"$HOME/metis-shop.cron.log" 2>&1
```

`flock -n` (Linux, util-linux) skips the run when the previous one still
holds the lock. Delete logs older than 30 days:

```cron
0 3 * * 0  find /srv/etl/shop/logs -name 'run-*' -mtime +30 -delete
```

### Windows Task Scheduler

From a command prompt, every night at 02:30:

```bat
schtasks /Create /TN "metis\shop nightly" /SC DAILY /ST 02:30 /TR "C:\metis\metis.exe run -w D:\etl\shop -env prod"
```

This runs only while you are logged on. To run whether you are logged on
or not, add `/RU <domain>\<user> /RP` (schtasks asks for the password).
Paths with spaces need escaped quotes inside `/TR`
(`/TR "\"C:\Program Files\metis\metis.exe\" run -w \"D:\etl\my shop\""`);
a wrapper script (below) is easier.

The same in the GUI (Task Scheduler, **Create Task**):

1. **General**: a name; pick **Run whether user is logged on or not** for
   a server.
2. **Triggers**: **New**, Daily, 02:30.
3. **Actions**: **New**, **Start a program**.
   - **Program/script**: `C:\metis\metis.exe`
   - **Add arguments**: `run -env prod`
   - **Start in**: `D:\etl\shop` (the workspace, no quotes). Without it the
     task starts in `C:\Windows\System32` and metis says it is not a
     workspace. `-w D:\etl\shop` in the arguments works too.
4. **Settings**: keep **Do not start a new instance** so runs never
   overlap.

The task's exit code shows as **Last Run Result** in hex: `(0x0)` ok,
`(0x1)` failed, `(0x2)` bad arguments, `(0x82)` interrupted (130).
`(0x41301)` means the task is still running. From the command line:

```bat
schtasks /Query /TN "metis\shop nightly" /V /FO LIST
```

prints it in decimal as **Last Result**.

A task has no console, so stdout and stderr are lost. The run's own log
is in `logs\` anyway; to keep early errors too, run a wrapper
`D:\etl\shop-nightly.cmd` as the task (Program/script: the `.cmd` file):

```bat
@echo off
cd /d D:\etl\shop
C:\metis\metis.exe run -env prod >> "%USERPROFILE%\metis-shop.log" 2>&1
exit /b %ERRORLEVEL%
```

`exit /b %ERRORLEVEL%` passes metis's exit code on, so Last Run Result
still shows it. Ending the task (**End**, or **Stop the task if it runs
longer than**) kills metis without a CTRL+C: the log stops mid-run and no
JSON report is written. Delete logs older than 30 days:

```bat
forfiles /p D:\etl\shop\logs /m run-* /d -30 /c "cmd /c del @path"
```

If Windows blocks `metis.exe` from a downloaded zip, unblock it first (see
[macOS and Windows block the download](#macos-and-windows-block-the-download)).

## SQL in the browser

```sh
metis                           # = metis serve: current folder, in-memory database
metis -db work.duckdb           # keep tables in a database file
metis -sql setup.sql -sql views.sql
metis -sql-after lock.sql       # lock file access once the UI's engine is up
metis serve -w my-workspace -env prod -port 8080 -no-open
```

`metis serve` (or `metis` alone, or `metis` with a flag first) starts one
DuckDB process, runs `sources.sql` (or `sources.<env>.sql` with `-env`)
when the workspace has one, serves
[Duck-UI](https://github.com/caioricciuti/duck-ui) on `127.0.0.1` and opens
the browser. Everything is offline: the UI is inside the `metis` binary.

The UI opens only with the link serve prints, which ends in a random token:

```
ui         http://127.0.0.1:8080/?token=3f9c...
```

The link works any number of times until serve stops, and the next start
prints a new one. The browser then keeps a cookie, so a reload, a second tab
and a restart of DuckDB with `r` work without the token in the address bar.
The address alone, for example an old bookmark, shows a text that asks for
the link.

| Flag | Meaning |
|---|---|
| `-w <dir>` | Workspace folder; default the current folder. It must exist. |
| `-env <name>` | Run `sources.<name>.sql` instead of `sources.sql`. A folder with only `sources.<name>.sql` files needs `-env`. |
| `-db <file>` | Open this DuckDB file instead of an in-memory database. Relative to the current folder, created when missing; its folder must exist. |
| `-sql <file>` | Run this file after the sources file, at every start and restart. Repeatable, run in the order given. Relative to the current folder. |
| `-sql-after <file>` | Run this file once DuckDB's HTTP server is up, before the UI may send a query, at every start and restart. Repeatable, in order, relative to the current folder. For settings the HTTP server cannot start with, see [Lock file access](#lock-file-access). |
| `-port <n>` | UI port; without it metis takes a free one. |
| `-max-rows <n>` | Most rows a UI query may return; default 100000, `0` = no limit. |
| `-max-memory <size>` | Restart DuckDB when it uses more memory than this, such as `8GB` or `512MB` (KB, MB, GB count in 1000s, KiB, MiB, GiB in 1024s; at least 100MB). Default 80% of the machine's RAM (on Linux the container's cgroup memory limit when lower), `0` = never. metis also sets DuckDB's `memory_limit` to 75% of it (60% of the RAM by default), so DuckDB spills big joins and sorts to disk first; `0` leaves `memory_limit` alone. |
| `-no-open` | Do not open the browser. |

- The database is in memory unless you pass `-db`: tables you create are
  gone when serve stops or restarts. Either way it is called `metis`, so
  the same SQL works with and without `-db`. Earlier versions opened
  `metis.duckdb` in the workspace by default; now metis says
  `found metis.duckdb, not opened; use -db metis.duckdb` when it sees one
  (with the path to pass from the current folder when you use `-w`).
- A failing statement in a `-sql` file stops the start (exit 1), like a
  failing `sources.sql`, and its text is hidden the same way
  ([Credentials](#credentials)). With `-db`, a `-sql` file runs again on
  every restart against the same file, so write `CREATE OR REPLACE`
  (or `CREATE ... IF NOT EXISTS`), not plain `CREATE`.
- Without `-db`, serve writes nothing into the workspace, and works in a
  read-only folder. DuckDB spills big sorts and joins to a folder of its
  own under the system temp folder, removed when serve stops; the banner
  shows it as `temp`. If metis is killed or crashes, the next `metis serve`
  removes the folder it left. If `/tmp` is in memory (tmpfs) or small, point
  `TMPDIR` (Windows: `TEMP`) at a disk with room.
- CTRL+C (or SIGTERM) stops the UI and DuckDB. A second CTRL+C exits at once.
- A UI query returns at most 100000 rows (`-max-rows`) and 256 MB of
  results. Above that it fails with a message instead of filling the
  memory: DuckDB's HTTP server holds the whole result in memory before it
  sends it. Add `LIMIT`, or write big results to a file on the server with
  `COPY (SELECT ...) TO 'data/out/x.parquet'`. To enforce the row limit,
  metis runs a query that DuckDB reads as one SELECT as
  `SELECT * FROM (<query>) LIMIT 100001`; duplicate column names then come
  back as `a`, `a_1`, and error messages give line numbers one higher
  (`LINE 2` for your line 1). `metis run` never changes your SQL.
- A query cannot be cancelled from the UI. Type `r` and Enter in the
  terminal to restart DuckDB: the running query ends, `sources.sql`, the
  `-sql` and the `-sql-after` files run again, an in-memory database starts empty, temp
  tables and `SET` settings are lost.
- After restarting metis (not only the engine), open the new link: tabs from
  before no longer work, and once the link was opened they need a reload.
- metis watches how much memory DuckDB uses, a few times a second. A
  query can make it grow by several GB per second (the HTTP server builds
  the whole result in memory, outside `memory_limit`), which on macOS
  ends in swap. At 60% of `-max-memory` metis prints one warning line.
  Above the limit it restarts DuckDB, as `r` does, and prints the query
  that was running and that in-memory tables are lost; the query in the
  UI fails with "the DuckDB engine does not answer". Write big results to
  a file with `COPY ... TO` instead. `-max-memory 0` turns this off.
  The banner's `memory` line shows the limit and the `memory_limit` metis
  set; `sources.sql` or a `-sql` file can set another `memory_limit`.
  If the data loaded at start (`sources.sql`, `-sql`, `-sql-after`, for
  example a big table in the in-memory database) is already over the
  limit, DuckDB does not start: metis says so. After 3 restarts for memory
  within 2 minutes, metis stops DuckDB instead of restarting it again.
  Either way it exits 1, or with a terminal waits for `r`. Raise
  `-max-memory`, keep big tables on disk with `-db`, or check
  `memory_limit` in `sources.sql`.
- If DuckDB dies, the UI shows an error until you restart it with `r`.
  Without a terminal (a service, `nohup`), `metis serve` exits with 1, also
  when a restart for memory fails.
- `-port` picks the UI port; without it metis takes a free one. DuckDB's own
  port is internal.
- Notebooks have SQL and Markdown cells only. Duck-UI's Python cells
  download the Pyodide runtime from a CDN, which an offline UI cannot do,
  so metis hides them. A notebook saved with a Python cell still opens;
  running that cell shows a message, and its type badge turns it into
  Markdown.
- The UI loads the whole catalog before you can type: one request per table
  and view. How long that takes depends on the source: 1.4 s for 1000
  tables in a DuckDB file, 3.5 to 26 s for 1000 tables on SQL Server (warm
  or cold), 18 s to 2 minutes for 5000
  ([numbers](docs/architecture.md#catalog-load-time)). For a big SQL Server
  database, give the UI its own sources file that attaches only the
  schemas you browse, with the mssql `schema_filter` option (a regex;
  `table_filter` does the same for table names):

  ```sql
  -- sources.ui.sql, used by: metis serve -env ui
  LOAD mssql;
  CREATE SECRET erp_secret (TYPE mssql, HOST 'host', PORT 1433,
      DATABASE 'erp', USER getenv('ERP_USER'), PASSWORD getenv('ERP_PASS'));
  ATTACH '' AS erp (TYPE mssql, SECRET erp_secret, READ_ONLY,
      schema_filter '^(dbo|sales)$');
  ```

  The filter hides the other schemas from queries too, not only from the
  explorer, so keep it out of `sources.sql`: `metis run` scripts read that
  file and may need every schema.

### Lock file access

By default SQL typed in the UI can read and write every file the user can.
To let it read only some files, lock DuckDB's file access in a
`-sql-after` file. It cannot go into `sources.sql` or a `-sql` file: those
run before DuckDB starts its HTTP server, which refuses to start once
external access is off.

```sql
-- lock.sql, used by: metis serve -sql-after lock.sql
SET memory_limit = '8GB';     -- any other setting goes first: see below
SET allowed_paths = ['/data/archive/2025.parquet', '/data/archive/2026.parquet'];
SET allowed_directories = ['/data/lookup/'];
SET enable_external_access = false;
SET lock_configuration = true;
```

The UI then reads the listed files and the files under the listed folders.
Every other file fails with `Permission Error: Cannot access file ... -
file system operations are disabled by configuration`, for reads,
`COPY ... TO` and `ATTACH` alike; `getenv()` fails too.
`lock_configuration` keeps the UI from turning access back on. The file
runs again on every restart, and a failing statement in it stops the
start (exit 1), with its text hidden as for a `-sql` file.

- `allowed_paths` compares whole paths: a glob such as
  `'/data/archive/*.parquet'` fails even if each file it matches is listed.
  Use `allowed_directories` for globs over a folder.
- Views from `sources.sql` read their files when you query them, so those
  files must be allowed too.
- No `SET` works from the UI after the lock, also `memory_limit` or
  `threads`. Put such settings into the same file, before the lock.
- No extension loads after the lock, also not on its own (autoload). Load
  what the UI needs in `sources.sql`, for example `LOAD excel;`.
- DuckDB still spills big sorts and joins into serve's temp folder: the
  lock does not cover it (checked on DuckDB 2.0.1).

What it does not cover:

- Databases already attached stay as they were: the `-db` file and what
  `sources.sql` attaches can still be read and written. Attach with
  `READ_ONLY` when the UI should only read them.
- `sources.sql`, the `-sql` files and the `-sql-after` file itself run
  with full access; only SQL from the UI is locked.
- `metis run` is not locked.
- It is not a sandbox for the user running metis: they can still read the
  files with any other program. It limits what SQL in the UI can reach.

### On a server: SSH tunnel

`metis serve` listens on `127.0.0.1` only and has no flag to change that:
DuckDB behind it can read every file and attached database the user can,
so it must not be reachable from the network. To use it on a server,
forward a local port over SSH:

```sh
ssh -L 8080:127.0.0.1:8080 server    # then, on the server:
metis serve -w my-workspace -no-open -port 8080
```

Open the link metis prints on the server in the browser on your machine. The
local port may differ from the server's: with `-L 9000:127.0.0.1:8080`,
change `8080` in the link to `9000`. The UI takes its address from the
browser's request.

### On a machine you share

Other users logged on to the same machine can reach the port, but without
the link they get neither the UI nor DuckDB behind it. The same holds for
the machine an SSH tunnel starts from. **Keep the link to yourself: whoever
has it can run SQL as you**, so read your files and query the databases you
attached. What the link does not cover:

- When metis opens the browser, it passes the link as a command argument.
  Other users can see it in the process list for a moment, and on Linux for
  as long as the browser runs if metis started it. With `-no-open` this does
  not happen: open the printed link yourself.
- Browsers send cookies to every port of a host. If you open a page that
  another user serves on `127.0.0.1` of the same machine, that user gets the
  cookie and can use your UI until serve stops.
- If you write serve's standard output to a file, the link is in it.
  Standard error does not have it.
- Administrators, and other programs that run as you, can read your files
  anyway.

Stop metis when you are done; `metis run` opens no port.

## Development

`metis` finds DuckDB next to its own binary. During development point it at
an assembled folder:

```sh
METIS_HOME=dist/metis-dev-osx_arm64 go run ./cmd/metis doctor
go test ./...
```

The real-engine tests skip without `METIS_HOME`. `scripts/build.sh` never
writes `dist/metis-dev-<platform>`: it writes `dist/metis-<git describe>-<platform>`.
So the dev folder goes stale when the DuckDB pin in `versions.env` changes,
and the tests then fail against the old engine. Check it with
`dist/metis-dev-osx_arm64/bin/duckdb --version` and refresh it from a new build:

```sh
scripts/build.sh
rm -rf dist/metis-dev-osx_arm64
cp -R dist/metis-<version>-osx_arm64 dist/metis-dev-osx_arm64   # the folder build.sh printed
```

### Local check before a merge

There is no CI, so `scripts/check.sh` is the gate (`check` runs it, `gm` runs
it with `CHECK_MERGE=1`). It always runs `go test ./...`, golangci-lint and
`go vet` for `GOOS=windows` and `GOOS=linux`. It also looks at the Go files
the branch changed since the merge base with `origin/main` (uncommitted and
untracked files included):

- A Go file with a system suffix (`*_linux.go`, `*_windows_amd64.go`) or a
  `//go:build` line that `go list` shows in the Linux build adds `go test ./...` in a Linux
  container. It uses the native `golang:1.25-bookworm` image, not
  `--platform linux/amd64`: under Rosetta 6 `internal/server` tests fail
  only because Rosetta creates `~/.cache/rosetta`. The real-engine tests
  skip in the container.
- The tests in the Parallels VM (`scripts/test-windows.sh`) run only at
  merge, because there is one VM and several branches in progress: with
  `CHECK_MERGE=1` (set by `gm`) when the branch changes any `.go` file,
  `go.mod` or `go.sum` (Windows bugs also hide in unmarked files, as in #126,
  #127 and #131), and with `--full`. Without them, such a change makes the
  rest run and the script exit with code 3 when it all passed, so `check`
  does not record the commit and `gm` runs the VM tests. Any other change
  does not touch the VM.
- `go.mod` and `go.sum` count as Go changes and as Unix changes. Embedded files and testdata do not
  count. A deleted or renamed file with such a mark counts as Unix code.
- `--full` runs everything on all three systems. Use it before a release.

Every part runs even when an earlier one fails, and any failure makes the
script exit 1. When `METIS_HOME` is unset the script uses the dev build of the
main worktree (a fresh worktree has no `dist/`); if there is none, it prints
that the real-engine tests are skipped.

`scripts/test-windows.sh` cross-compiles one test binary per package for
`windows/amd64` (metis ships no `windows_arm64` build, and the ARM VM runs
amd64 under emulation), copies the sources to a temporary folder in the VM
(Windows cannot use the shared `\\Mac\Home` path as the working
directory) and runs the binaries there. Set `METIS_HOME_WINDOWS` to a
Windows build folder under `$HOME` to run the real-engine tests too (the folder is copied into the VM as well). They run
`go build` in the VM, so Go must be installed there and on its PATH (or set
`WINDOWS_GO_BIN` to the folder of `go.exe`); the script fails early
otherwise. Test x64
once on a real machine before a release.

### Lint

There is no CI, so run golangci-lint before every pull request. A
golangci-lint binary panics on code newer than the Go it was built with
("file requires newer Go version"), so build it with your Go or pin an
older toolchain. Both commands should report `0 issues.`:

```sh
golangci-lint run ./...    # a recent golangci-lint built with your Go
GOTOOLCHAIN=go1.26.1 go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.11.3 run ./...   # an older pinned version
```

### Offline UI check

`scripts/check-offline-ui.mjs` proves the UI makes no outbound request. It
runs `metis serve -no-open` from a built folder on an empty folder, opens
the UI in headless Chrome behind a proxy that refuses everything, creates a
profile, runs a query through `/api/`, checks that a notebook offers no
Python cell (and that a Python cell shows metis's message), then stops
serve with SIGTERM and
expects exit code 0 (on Windows it kills the process tree instead and
does not check the exit). It fails on any request or resource hint to a
host other than 127.0.0.1, localhost or [::1], on any CSP violation, and
on a failed extension install in the in-browser engine (the cause of
Duck-UI's "Some extensions failed to load" toast).
Needs Node 22+ and Chrome, Chromium or Edge (Edge only with `-chrome`
or `CHROME`); no npm packages. Run it before a
release on each platform. Exit codes: 0 ok, 1 check failed, 2 setup error.

```sh
scripts/build.sh
node scripts/check-offline-ui.mjs                # newest dist/metis-*-<host>
node scripts/check-offline-ui.mjs -dist dist/metis-dev-osx_arm64 -chrome /path/to/chrome
node scripts/check-offline-ui.mjs -inject fetch:https://example.com/   # must fail
```

`-inject` (repeatable) tests the check itself: `fetch:URL`, `tab:URL`,
`preconnect:URL`, `script:URL`, `inline` or `eval`.

Allowed, and listed in the output: the in-browser engine's fetch of the
`autocomplete` WASM extension from `extensions.duckdb.org` (not every run;
CSP blocks it), one CSP eval report from `assets/store-*.js` (zod probing
`Function("")`), and the browser's own background traffic, which the
proxies refuse. The UI tab runs in a browser context of its own with its
own proxy, so the browser's background traffic (update, sign-in,
telemetry, `edge.microsoft.com`) is told apart from the page's by where it
comes from, not by host. A probe request first proves that the UI's
context uses its proxy; if the browser ignores it, the check stops with
exit code 2. Only the browser's calls to its default search
engine (`www.google.com`, `www.bing.com`) share the page's context; those
two hosts are allowed there (see `PROFILE_BACKGROUND` in the script). A
page request to any outside host, these two included, still fails the
check.

### Catalog benchmark

`scripts/bench-catalog.mjs` times how long the UI takes to load the
catalog (issue #11): engine ready, UI usable, every `/api/` request by
kind, the reload after a `CREATE`. Same needs as the offline check.

```sh
node scripts/bench-catalog.mjs -generate duckdb:1000      # or sqlite:N
node scripts/bench-catalog.mjs -print-tsql 5000 > gen.sql # same tables for SQL Server
node scripts/bench-catalog.mjs -sources my-sources.sql -db erp
```

## License

metis is under the [MIT licence](LICENSE). The parts bundled in the zip
(DuckDB, its extensions, Duck-UI and others) keep their own licences; the
zip lists them in `LICENSES/THIRD_PARTY_NOTICES.md`.
