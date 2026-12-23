# metis

metis is a portable, offline SQL workbench and ETL runner built on DuckDB.
This folder is the whole tool: unzip it anywhere, no install needed.
Scripts are plain DuckDB SQL, and the hand-off format is Parquet.

Full documentation: https://github.com/monyskow/metis

Commands below are shown for Windows (PowerShell) and for Linux/macOS.

## Open the SQL UI

Go to the folder with your data (the workspace) and start metis. It opens
the SQL UI in your browser, on an in-memory database. Relative paths in SQL,
such as `FROM 'data/x.parquet'`, start in that folder. CTRL+C stops it.

The UI opens only with the link metis prints, for example
`http://127.0.0.1:8080/?token=3f9c...`. The link works until metis stops; the
next start prints a new one. A bookmark to the address alone does not open it.

| Windows | Linux / macOS |
|---|---|
| `cd C:\my-data` | `cd ~/my-data` |
| `C:\tools\metis\metis.exe` | `/opt/metis/metis` |

`metis serve` is the same as `metis` alone. Double-clicking `metis.exe`
also works. Don't use the tool folder itself as the workspace: files you
write there are lost when you replace the tool with a new version.

Useful flags: `-port 8080` (fixed UI port), `-no-open` (do not open the
browser), `-db file.duckdb` (use a database file instead of memory).
On a server the UI listens on 127.0.0.1 only; reach it through an SSH tunnel
and open the printed link on your machine.

Whoever has the link can run SQL as you, so keep it to yourself. On a machine
you share, start metis with `-no-open` and open the link yourself: otherwise
other users may see it in the process list. While metis runs, do not open
pages other users serve on `127.0.0.1` there: they would get your access.

## Run scripts without the UI

`metis run` runs the numbered scripts in the workspace's `scripts/` folder,
stage by stage (`scripts/10_a.sql`, `scripts/20_b.sql`, ...). It suits cron
and the Windows Task Scheduler. Always pass `-w` there.

| Windows | Linux / macOS |
|---|---|
| `.\metis.exe run -w C:\etl` | `./metis run -w ~/etl` |
| `.\metis.exe run -w C:\etl -stage-filter '10,20'` | `./metis run -w ~/etl -stage-filter 10,20` |
| `.\metis.exe run -w C:\etl scripts\10_a.sql` | `./metis run -w ~/etl scripts/10_a.sql` |

Each run writes `logs/run-<timestamp>.log` and `.json` in the workspace.
Exit code: 0 ok, 1 failed, 2 bad arguments, 130 interrupted.

## Connections and a new workspace

`sources.sql` is an optional file in the workspace. It holds the `LOAD` and
`ATTACH` statements (SQL Server, PostgreSQL, MySQL, SQLite) that every
command runs first. `metis init` creates a workspace with an example
`sources.sql`, an example script and a `.gitignore`:

| Windows | Linux / macOS |
|---|---|
| `.\metis.exe init C:\etl` | `./metis init ~/etl` |
| `.\metis.exe doctor -w C:\etl` | `./metis doctor -w ~/etl` |

`metis doctor` checks the tool folder and the workspace. Keep passwords out
of `sources.sql`: see "Credentials" and `metis secret` in the full README.

## If the system blocks metis

metis is not signed. On macOS, clear the download mark on this folder:
`xattr -dr com.apple.quarantine <this folder>`. On Windows, in PowerShell:
`Get-ChildItem -Recurse -File <this folder> | Unblock-File`.
Details: https://github.com/monyskow/metis#macos-and-windows-block-the-download

## Licences

metis is MIT, see `LICENSE`. Third-party licences and notices are in `LICENSES/`.
