# Metis automation: concept

Status: concept. Nothing described here is built. `docs/architecture.md`
describes only what exists and gets a section when the first part lands.

## What it is

An optional, separate program, `metis-automation`, that starts tasks at their
planned time, shows their state in a browser and reports failures. It is
modelled on the Qlik management console (QMC).

A task is a list of SQL scripts of a workspace. metis-automation runs them with
`metis run` and knows nothing about the data: extracts, watermarks and
publishing are plain DuckDB SQL. `metis serve` stays the place to write and try
that SQL.

`metis run` and `metis serve` work without metis-automation and do not change for
it. If one of them needs a change, that is a separate issue and pull request.

## Why not the scheduler of the OS

- Cron and the Windows Task Scheduler do not go below one minute. The first use
  case refreshes a serving table every 15 seconds.
- They do not know that two tasks write to the same DuckDB file.
- They have no common view of the last result, duration and log of each task.

A nightly extract still needs only `metis run` and the OS.

## Decisions of the owner (2026-12-22)

| Question | Decision |
|---|---|
| Where are tasks defined? | In a file in the workspace, kept in git with the SQL. A GUI with wizards may come later and must write the same file. |
| What can the screen do? | View, run now, stop, disable and enable. No editing of tasks. |
| Who can reach the screen? | Only a person on that server, without a login. |
| How is a failure reported? | By running a configured command. No built-in mail or Teams. |
| What happens to runs missed while metis-automation was down? | Nothing is caught up. Every task waits for its next planned time. |
| How many workspaces per instance? | Many, on one screen. |
| Is a failed task tried again? | Configurable per task: the number of retries and the longest delay. |

## Files

```
<automation folder>/
  automation.toml          workspaces, limits, port, failure command
<workspace>/
  tasks.toml              task definitions, in git
  .automation/             state: disabled tasks, run history, lock; not in git
  logs/                   logs and reports of metis run, as today
```

The state of a workspace stays in that workspace, so copying the folder still
copies everything. The automation folder holds configuration only.

### `automation.toml`

```toml
version = 1
port = 8080
max_running = 2

[on_failure]
command = ["powershell", "-File", "notify.ps1"]

[[workspace]]
name = "mal-dashboards"
path = "D:/etl/mal-dashboards"
env = "prod"
```

### `tasks.toml`

```toml
version = 1

[tasks.machine_times]
scripts = ["scripts/10_extract.sql", "scripts/20_compute.sql", "scripts/30_publish.sql"]
every = "15s"
timeout = "60s"
exclusive = "work.duckdb"

[tasks.machine_times_correction]
scripts = ["scripts/90_correction.sql"]
daily_at = "04:00"
timeout = "30m"
exclusive = "work.duckdb"
retry = { count = 3, delay = "5m", max_delay = "15m" }
```

- `metis run` orders the scripts of a task by their number, not by their place
  in the list.
- The file holds data only: no loops, conditions or variables. A form must be
  able to show everything it can hold.
- Reading and checking the file is a package of its own, so a later GUI uses
  the same rules.
- An unknown key is an error, so a typing mistake does not pass silently.
- A changed file is read again without a restart. When it is not valid, metis-automation
  keeps the last valid version and shows the error on the screen.
  When there is no valid version yet, only that workspace stays stopped.

## When a task runs

- `every` counts from the planned start, not from the end of the last run.
- `daily_at` is the local time of the server. When the clock change skips that
  time, the task runs at the first valid time after it. When the clock change
  repeats it, the task runs once.
- A task never overlaps itself. When it is still running at its next planned
  time, that run is skipped and counted on the screen.
- Tasks of one workspace with the same `exclusive` name run one at a time. This
  is needed because only one process can write to a DuckDB file.
- `max_running` limits the tasks running at once in all workspaces together.
- A task that has to wait for `exclusive` or `max_running` waits in a queue, at
  most once per task.
- After a restart nothing is caught up. The screen shows that a planned run was
  missed, and a person can start it with "run now".

### Retries

Without `retry` a failed task waits for its next planned time. With it:

- `count` is the number of extra attempts after the first failure.
- `delay` is the wait before the first retry. It doubles before each next one,
  but never above `max_delay`. The example waits 5, 10 and 15 minutes.
- A failure and a timeout are retried. A stop by a person ends the retries.
- A waiting retry does not hold `exclusive` or a place in `max_running`.
- When the next planned time comes first, the planned run replaces the retries.
- A restart of metis-automation drops waiting retries: nothing is caught up.

### Rules for the SQL of a task

These follow from "nothing is caught up":

1. A task processes everything since its last successful run, not a fixed last
   period. Otherwise a stop of metis-automation leaves a hole in the data.
2. A task that corrects history must reach back further than its own interval.
   A nightly correction with a window of one day misses a day after one skipped
   night.
3. Running a task twice gives the same result, for example with `MERGE` by key.
4. A window over open blocks starts at the oldest block still open.
5. Changes on the server that belong together are in one `BEGIN` ... `COMMIT`,
   and the local record of what was sent is written after that `COMMIT`. A run
   killed between the two sends the same rows again, which rule 3 makes harmless.

A DuckDB file with watermarks remains a disposable cache: without it the next
run does a full load.

## Running and stopping

- Every run is one `metis run` process. Its exit code, last log line and JSON
  report are a stable interface (see [Stable interface](architecture.md#stable-interface)).
- The states are: waiting, queued, running, waiting for a retry, ok, failed,
  timed out, stopped, missed, disabled.
- Stop and timeout first ask `metis run` to end (SIGTERM, on Windows
  CTRL+BREAK), so that it still writes its report, and kill it when it does not
  end within a few seconds.
- When metis-automation itself dies, its running tasks must die too. Otherwise a
  restart could start a second copy of the same task.
- On macOS and Linux a kill (SIGKILL) must reach `metis run` and its DuckDB
  processes. SIGKILL of `metis run` alone leaves DuckDB running, see
  [Killing a publish](#killing-a-publish).
- One instance per workspace: it holds a lock in `.automation/`. A second one
  shows the workspace as taken and does not run its tasks.
- Disabling a task is stored in `.automation/`, survives a restart and is clearly
  visible on the screen, because `tasks.toml` does not show it.

## Screen

One page for all workspaces, grouped by workspace: task, state, last start, last
duration, next start, and the buttons. A task page shows its run history and the
log of each run.

The server listens on the loopback address only. Every person logged in to the
server can open it, not only administrators. A web page open in the same browser
must not be able to press the buttons, so every changing request is checked for
its origin and a token. This check is in one place in the code, so that a login
can be added later.

## Failures

- `on_failure` runs once when a task starts failing and once when it works again,
  not on every failed run. A timeout is a failure; a stop by a person is not.
  A task with `retry` counts as failing only after its last attempt failed. When
  a planned run replaces the retries, the replaced run counts as failed.
- The command gets the workspace, task, state, time, error and log path in
  environment variables. Values of secrets are never passed.
- A failed command is written to its own log and shown on the screen.
- An example script ships with metis-automation.
- metis-automation cannot report its own death. Something outside has to watch it.

## Logs

A run of three scripts wrote about 43 KB in 2 files in the spike. At 15 seconds
that is about 250 MB and 11,500 files a day. metis-automation deletes the logs and
reports of its own runs: successful ones after 1 day, others after 30 days, both
configurable. It never deletes files of a `metis run` started by a person.

## What was measured

Spike of 2026-12-22 on macOS, with a plain loop around `metis run` v0.1.0:

- One cycle of extract, compute and publish took 0.9 s (median) at a cadence of
  15 s; none of the 183 cycles failed.
- Two rows of 12,354 differed from a full recomputation, because they were
  changed a day later. One run with a longer window corrected them. That is why
  a correcting task is part of the design.
- The `mssql` extension v0.3.0 read, inserted, merged, deleted and rolled back
  without a difference on SQL Server 2017, 2019, 2022 and 2025 in containers.
- SQL Server 2014 and 2016 were not tested. The extension sends `STRING_AGG`,
  which they do not have. The authors of the extension support 2019 and later.

### Killing a publish

Test of 2026-12-23 (issue #173) on macOS arm64 with `metis run` v0.1.0, `mssql`
v0.3.0 and SQL Server 2019 (15.0.4520.7) and 2022 (16.0.4335.5) in containers.
The script had the shape of the publish in the spike: `DELETE` and `MERGE` of
about 100,000 rows in one server transaction, then a second transaction in the
DuckDB file. The kill came when 5, 50 or 90 % of the rows were already changed on
the server, three times per case and server.

| Killed in the middle of `MERGE` | DuckDB process | Server table | Next run |
|---|---|---|---|
| SIGTERM to `metis run` (exit 130) | gone at once | no change | ok, complete result |
| SIGKILL to the DuckDB process (`metis run` exits 1) | gone at once | no change | ok, complete result |
| SIGKILL to `metis run` | ran on for 0.07 to 0.6 s, until the `MERGE` ended | no change | ok, complete result |

- The server rolled back and closed the session within 1.2 s of the kill.
- 90 more kills on SQL Server 2022, at random moments of the second half of a run,
  also left all changes or none. Two of them fell between the two commits: the
  server had the new rows, the DuckDB file did not know it. The next run repaired both.
- After SIGKILL of `metis run`, DuckDB finishes the statement it is in. It dies
  from SIGPIPE when it prints the next line, because metis no longer reads its
  output. metis echoes every statement, so the next statement does not start.
- So a long statement keeps running without metis: one was still running after 3
  minutes, when the test ended it. It keeps the lock on the DuckDB file, and a run
  started in that time fails with `Could not set lock on file`. A task that does
  not write to a DuckDB file has no such protection from a second copy.
- A `MERGE` without `BEGIN` commits by itself. After SIGKILL of `metis run` its
  changes were all on the server, although the run was dead (3 of 3 on 2019).
  After SIGTERM none were (3 of 3).

Not measured: Windows, a remote or busy SQL Server, Linux, several workspaces at
once.

## Not in version 1

- Editing tasks on the screen.
- Access from the network, logins, roles.
- Starting a task when another one ends. Scripts that belong together are one
  task, and `metis run` keeps their order.
- Catching up missed runs.

## Open points

1. How metis-automation runs as a service on Windows, and whether CTRL+BREAK
   reaches `metis run` there: a service has no console of its own.
2. The account it runs under: on Windows a stored secret opens only for the user
   who set it, so `metis secret set` must run under the same account.
3. The memory of DuckDB processes running side by side: whether `max_running` is
   enough or a task needs its own limit.
4. How a second program is packaged without making the metis zip depend on it.

## Order of work

1. Read and check `tasks.toml` and `automation.toml`.
2. Run one workspace on time through `metis run`, with timeout, retries and
   `exclusive`, without a screen. Includes the test that kills a publish in the middle.
3. State, history and deletion of old logs.
4. Many workspaces, `max_running` and the lock.
5. Screen.
6. Failure command with an example script.
7. Windows service and packaging.
