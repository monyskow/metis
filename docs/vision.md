# Metis: vision

Working name: **metis**. Subject to change.

## One sentence

A portable, offline SQL workbench and ETL runner built on the DuckDB CLI,
with a QlikView-style way of working (script, reload, store to files) but
using plain DuckDB SQL and Parquet instead of a proprietary language and
QVD files.

## The problem

People who move and inspect data between SQL Server, files and small
databases today need either a heavy BI tool, an installed IDE plus drivers,
or a Python environment. None of these can be dropped on a locked-down
server as a single folder and run without installation or internet.

QlikView got one thing right: a load script, a reload button, a log, and
flat files on disk as the hand-off format. That workflow is worth keeping.
Everything else about it (own language, closed file format, single
connection at a time, single-threaded script) is not.

## What metis is

- A folder you unzip. One binary, the DuckDB CLI, the extensions it needs
  and a web UI. No installer, no runtime, no writes outside the workspace,
  except the spill folder of `metis serve` under the system temp folder,
  which it removes when it stops.
- A **workspace** convention: any folder works. It may hold `sources.sql`
  (the connections), numbered SQL scripts and a `data/` tree of Parquet
  files; none of it is needed to open the UI. Copy the folder to another
  server and it works there.
- Two commands. `metis` (short for `metis serve`) opens the web UI for
  exploring and ad hoc queries, on an in-memory database unless `-db`
  names a file. `metis run` executes scripts headless with a log, for cron
  or the task scheduler.
- An optional separate program, `metis-automation`, which starts `metis run` at
  planned times. So far it runs one workspace without a screen, see [automation.md](automation.md).
  metis works fully without it.
- Plain DuckDB SQL. `ATTACH` is the connection, `COPY ... TO` is the store,
  `FROM 'file.parquet'` is the load. Nothing to learn beyond DuckDB docs.

## Who it is for

A single technical user (analyst, developer, DBA) working on a laptop or
on a server reached over SSH. Not a team portal.

## Use cases the same folder must serve

1. Ad hoc queries against SQL Server, SQLite, Parquet, CSV, Excel, joined
   in one statement, without installing drivers.
2. Nightly extract of SQL Server tables to Parquet on a server.
3. Data migration between databases (SQL Server, Postgres, MySQL, SQLite).
4. Archiving a retired system's tables to Parquet that anything can read.
5. Handing a data pack (workspace plus tool) to someone without database
   access; they unzip and get a working UI over the data.
6. Comparing two environments by attaching both and diffing with SQL.

## Principles

- **The tool is stateless, the workspace is everything.** The tool never
  stores state outside the workspace. The one exception is temporary:
  `metis serve` spills to a folder of its own under the system temp
  folder and removes it on exit. Upgrading the tool is replacing a zip.
  The planned `metis-automation` keeps the state of each workspace in that
  workspace; only its list of workspaces and its settings live outside.
- **Plain DuckDB SQL, no DSL.** The only text transformation metis may ever
  apply to a script is `${VAR}` substitution from the environment, and only
  if it proves necessary. The one exception is in the UI, not in scripts:
  `metis serve` runs a query from the browser that the engine parses as a
  single SELECT as `SELECT * FROM (<query>) LIMIT <n+1>`, so a result too
  big for memory fails fast instead of taking all the RAM. `-max-rows 0`
  turns it off; `metis run` never does it.
- **Offline by construction.** No CDN, no telemetry, no extension downloads
  at runtime. Everything is in the zip. Internet is needed once, on the
  build machine.
- **Portable.** Relative paths, forward slashes, no `$HOME`, no registry,
  same workspace on macOS, Linux and Windows.
- **Fast.** Native DuckDB with pushdown to sources. Parallelism comes from
  running several scripts in several processes.
- **Truth is scripts plus Parquet.** Any DuckDB database file in the
  workspace is a disposable cache.
- **Simple over complete.** Every feature must survive the question "could
  a shell script around `metis run` do this instead?"

## Non-goals

- Multi-user access, logins, permissions.
- A scheduler inside `metis run` or `metis serve`. The OS has one, and the
  optional [metis-automation](automation.md) is a separate program for what the OS
  does not do: intervals under a minute, tasks that share a DuckDB file and
  one view of all tasks.
- A query language, loops or conditionals in scripts.
- A metadata catalog or lineage database beyond a run log.
- Visualization and dashboards beyond what the chosen UI ships.
- Cloud services.
