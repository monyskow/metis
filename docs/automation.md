# Metis automation: concept

Status: concept. Steps 1 and 2 of the [order of work](#order-of-work) are built:
`metis-automation run` runs the tasks on time.
Step 3 is built: the run history, the notes of running runs and the deletion of
old logs. Step 4 is built: several workspaces, the lock and `max_running`.
Step 5 is built: the page with all tasks, the task page and the buttons "Run now", "Stop",
"Disable" and "Enable".
Step 6 is built: the failure command.
`docs/architecture.md` describes only what exists.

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
  .automation/             state: disabled tasks, run history, running runs, lock; not in git
  logs/                   logs and reports of metis run, as today
```

The state of a workspace stays in that workspace, so copying the folder still
copies everything. The automation folder holds configuration only.

### `automation.toml`

```toml
version = 1
port = 8080
max_running = 2
keep_successful_logs = "48h"
keep_other_logs = "720h"

[on_failure]
command = ["powershell", "-ExecutionPolicy", "Bypass", "-File", "notify.ps1"]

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
- A changed file is read again without a restart (not built yet). When it is not
  valid, metis-automation keeps the last valid version and shows the error on the screen.
  When there is no valid version yet, only that workspace stays stopped. Until
  this is built, such a workspace needs a restart, see
  [Several workspaces](architecture.md#several-workspaces).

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
  most once per task. Its later planned times are skipped and counted.
- The queue is one for all workspaces. A free place goes to the task that has waited
  longest, except those whose `exclusive` name is in use. A task that waits for
  `exclusive` holds no place. See
  [Limit of running tasks](architecture.md#limit-of-running-tasks).
- When the clock of the server is set by more than one interval, or by more than
  12 hours for `daily_at`, the task is planned again from the new time, as after a
  restart. A smaller change keeps the plan. A computer that was asleep sees the
  same as a clock set forward.
- After a restart nothing is caught up. The screen shows that a planned run was
  missed, and a person can start it with "Run now".
- "Run now" starts a task before its planned time, in the same queue as the planned runs.
  A task that is running or queued is not started a second time. The planned times do not
  change: one that comes during the run is skipped and counted.
- "Stop" ends a running task as its timeout does, with the result `stopped`. It takes a
  queued task out of the queue, so that it does not start. The planned times do not change:
  the task starts again at the next one. To keep it from starting, it must be disabled
  (not built yet).

### Retries

Without `retry` a failed task waits for its next planned time. With it:

- `count` is the number of extra attempts after the first failure.
- `delay` is the wait before the first retry. It doubles before each next one,
  but never above `max_delay`. The example waits 5, 10 and 15 minutes.
- A failure and a timeout are retried. A stop by a person ends the retries, also one
  that is waiting.
- A waiting retry does not hold `exclusive` or a place in `max_running`.
- When the next planned time comes first, the planned run replaces the retries.
- "Run now" also replaces the retries. The task starts at once, or is queued, with all its
  retries again.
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
  timed out, stopped, cut off, missed, disabled. Cut off is a run that a killed
  metis-automation could not finish.
- Stop and timeout first ask `metis run` to end (SIGTERM, on Windows
  CTRL+BREAK), so that it still writes its report, and kill it when it does not
  end within 10 seconds.
- A Windows service has no console, and CTRL+BREAK needs one. metis-automation
  makes one console at its start, which nobody sees, and starts each `metis run`
  in it, in a process group of its own, see [Windows service](#windows-service).
- When metis-automation itself dies, its running tasks must die too. Otherwise a
  restart could start a second copy of the same task.
- On Windows it puts itself into a job object with kill-on-close before it starts
  the first task. Without one, its tasks run on after it is killed.
- On macOS and Linux a kill (SIGKILL) must reach `metis run` and its DuckDB
  processes. SIGKILL of `metis run` alone leaves DuckDB running, see
  [Killing a publish](#killing-a-publish).
- On macOS and Linux nothing ends the tasks when metis-automation itself gets
  SIGKILL, see [Killing metis-automation](#killing-metis-automation). So it notes
  the process group of each run in `.automation/`, see
  [Notes of running runs](architecture.md#notes-of-running-runs). After a restart it
  ends the runs that are left before it starts tasks, see
  [Cleanup at the start](architecture.md#cleanup-at-the-start). A run that is not
  proven to be its own, or that does not end, is a warning, and the tasks start. A
  possible second copy of that task is accepted. The tasks also start when the disk
  does not answer for 20 seconds.
- The notes are written on Windows too, without the process group, so that a run
  lost to a kill gets a history entry on every system, with the result `cut off`.
- A note that cannot be written is a warning and does not stop the tasks. A run
  waits for its note at most 1 second.
- One instance per workspace: it holds a lock in `.automation/`, see
  [Lock of a workspace](architecture.md#lock-of-a-workspace). A second one
  warns that the workspace is taken and runs its other workspaces. When it has no
  other, it ends with an error. The screen shows the workspace as taken.
- A workspace whose disk hangs does not delay the tasks of the others, except that
  its running tasks hold their places in `max_running` until they end.
- Disabling a task is stored in `.automation/`, survives a restart and is clearly
  visible on the screen, because `tasks.toml` does not show it.

## Screen

One page for all workspaces, grouped by workspace: task, state, last start, last
duration, next start, skipped runs, and the buttons. A task page shows its run
history and the log of each run. The buttons "Run now", "Stop", "Disable" and "Enable" are on
the page of all tasks. While a stopped run is still
ending, for at most about 10 seconds, its state says `stopping`.

A disabled task does not start at its planned times. Its state says `disabled`, and it has no
next start. A run that is going on ends by itself, without retries, and "Run now" still runs
the task once. After "Enable" it waits for its next planned time.

- When the change cannot be stored, the page says why, and the task stays as it was.
- When the disk does not answer within 10 seconds, the page says that it is not known whether
  the change is stored. The change can still come later, and the state of the task then shows it.
  Until the disk answers, no other task of that workspace can be disabled or enabled. While
  several changes already wait for a disk, the page refuses more of them at once and says so.
- When it cannot be read at the start which tasks are disabled, no task of that workspace
  starts, and the page shows the error there. See
  [Disable and enable on the screen](architecture.md#disable-and-enable-on-the-screen).

While `metis-automation run` runs, the page is at `http://127.0.0.1:8080/`. `port` in
`automation.toml` sets another port. Two metis-automation on one server need different
ports: when the port is taken, `run` starts no task and ends with an error. The page
of all tasks refreshes itself every 2 seconds and says so when metis-automation does not answer. See
[Screen](architecture.md#screen).

The server listens on the loopback address only. Every person logged in to the
server can open it, not only administrators, read the logs of all tasks and press the
buttons. A web page open in the same browser
must not be able to press the buttons, so every changing request is checked for
its origin and a token. This check is in one place in the code, so that a login
can be added later. See
[Check of changing requests](architecture.md#check-of-changing-requests).

## Failures

- `on_failure` runs once when a task starts failing, not on every failed run. It
  then stays silent for that task until a run of it was `ok`. No message says that
  a task works again. A timeout is a failure; a stop by a person or by the end of
  metis-automation and a `cut off` run are not.
- A task with `retry` counts as failing only after its last attempt failed. When
  a planned run replaces the retries, the replaced run counts as failed. When "Run now"
  replaces them or "Stop" ends them, it does not: a person already takes care of the task.
- metis-automation does not remember over a restart what it has reported, so a
  task that still fails is reported once more.
- There is one command for all workspaces. It is a list of texts, the program first,
  and runs without a shell in the folder of `automation.toml`, so it can name a
  script next to that file.
- The command gets these environment variables, besides those of metis-automation.
  Values of secrets are not among them.

  | Variable | Example |
  |---|---|
  | `METIS_WORKSPACE` | `mal-dashboards`, the `name` in `automation.toml` |
  | `METIS_TASK` | `machine_times` |
  | `METIS_RESULT` | `failed` or `timed out` |
  | `METIS_PLANNED` | `2026-12-24T04:00:00+01:00`, the planned time, or the time of "Run now"; a retry has that of the run it repeats |
  | `METIS_ATTEMPT` | `4`; 1 is the planned run, each retry is one more |
  | `METIS_LOG` | `D:\etl\mal-dashboards\logs\run-20261224-043512.log`, or empty when the run did not get as far as its log |

- A command that fails, does not exist or takes longer than 60 seconds is a warning
  in the output, and is not tried again. No task waits for the command to end. The 60
  seconds begin when it has started, see
  [Failure command](architecture.md#failure-command).
- [examples/automation/notify.ps1](../examples/automation/notify.ps1) is an example
  that posts a message to a webhook. Copy it next to `automation.toml` and set
  `NOTIFY_URL` for the account that runs metis-automation. `-ExecutionPolicy Bypass`
  is in the example above because Windows 11 refuses to run script files by default.
- metis-automation cannot report its own death. Something outside has to watch it.

## Logs

A run of three scripts wrote about 43 KB in 2 files in the spike. At 15 seconds
that is about 250 MB and 11,500 files a day. metis-automation deletes the logs,
reports and history entries of its own runs: successful ones after 1 day
(`keep_successful_logs`), all others after 30 days (`keep_other_logs`). Both are
durations in `automation.toml`, such as `"24h"`, for all tasks together. A failed
or cut off run is needed longer, because somebody may look for the reason days later.

It deletes only the files that its history names, so never those of a `metis run`
started by a person. See
[Deletion of old runs](architecture.md#deletion-of-old-runs).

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

This is about SIGKILL of `metis run`. After SIGKILL of metis-automation the next
statement does start, see [Killing metis-automation](#killing-metis-automation).

Not measured: killing a publish on Windows, a remote or busy SQL Server, Linux,
several workspaces at once.

### Killing metis-automation

Test for issue #183 with the real metis and DuckDB and a script of `COPY`
statements: SIGKILL of the process that started `metis run`, during the first
statement. SIGTERM and CTRL+C are not affected, the tasks then end in order.

| System | Runs | What still ran |
|---|---|---|
| macOS arm64, second statement takes 6 to 8 s | 5 | the first and the second statement in full, not the third |
| macOS arm64, second statement is instant | 3 | the first (up to 57 s) and the second statement; in one of the runs the third too |
| Linux amd64 (Rosetta), second statement is instant | 3 | the first and the second statement, not the third |

- `metis run` notices only when it next prints a line, because nobody reads its
  output any more. A long statement prints nothing, so `metis run` and DuckDB go on
  until it ends, however long it takes. DuckDB has already started the statement
  after it when `metis run` dies, so that one runs in full too. No report is written.
- The lock on the DuckDB file is held all that time. Opening the file 5 seconds
  after the kill failed with `Could not set lock on file` (2 runs on macOS; not
  checked on Linux). A task without a DuckDB file has no such protection from a
  second copy.
- On Windows the job object ended `metis run` and DuckDB, see
  [Windows service](#windows-service).

Since then the next start of metis-automation ends such runs, see
[Cleanup at the start](architecture.md#cleanup-at-the-start).

### Windows service

Test of 2026-12-23 (issue #174) with `metis run` v0.1.0 (windows_amd64) on Windows
11 Pro 26H2 ARM64, build 26300.10251, not in a domain. The amd64 programs ran
under x64 emulation. A small Go service in session 0 started one or two `metis run`
and stopped them in the middle of a long DuckDB statement. It was built once as a console
program and once as a GUI program; neither had a console when it ran as a service.

CTRL+BREAK is `GenerateConsoleCtrlEvent` with the process id of one `metis run`,
which was started with `CREATE_NEW_PROCESS_GROUP`:

| Console | Result |
|---|---|
| None: the service calls it directly | the call fails with "The handle is invalid", `metis run` runs on |
| `AllocConsole` once at the start of the service; every `metis run` shares that console | works |
| `CREATE_NO_WINDOW` gives each `metis run` a console of its own; the service calls `AttachConsole`, sends the event and calls `FreeConsole` | works |

- "Works" means: exit code 130 within 51 ms, the log complete, the report with
  status `cancelled`, the running script `cancelled`, the next one `skipped`, no
  `duckdb.exe` left. The other `metis run` and the service ran on.
- Both ways worked under LocalSystem and under a virtual account.
- Sharing one console is the simpler way. A process has at most one console, so
  with `AttachConsole` the service can stop only one task at a time.

A hard kill of the service process (`TerminateProcess`, not a service stop):

| Service | `metis run` and `duckdb.exe` |
|---|---|
| Without a job object | both still running after 5 s, when the test ended them |
| In a job object with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` | both gone within 71 ms; the log is there, no report |

The service put itself into the job before it started `metis run`, so nothing can
start outside it. The job that `metis run` makes for DuckDB nests in it, and
CTRL+BREAK works the same inside it.

#### Account and secrets

A stored secret opens only for the account that ran `metis secret set`:

| Stored by | Opens for | Does not open for (`metis run` exits 2) |
|---|---|---|
| the logged-in user | that user | LocalSystem, virtual account, second local account |
| LocalSystem | LocalSystem, also in a process outside the service | the logged-in user, virtual account, second local account |
| virtual account `NT SERVICE\<service>` | the same service, also after it was deleted and created again | the logged-in user, LocalSystem |
| second local account | that account, in a new logon session | not tested |

The reason is in `internal/secret/crypt_windows.go`: metis calls `CryptProtectData`
without `CRYPTPROTECT_LOCAL_MACHINE`, so Windows encrypts with a key of the current
account. LocalSystem is no exception.

- So `metis secret set` must run under the account of the service. Nobody can log
  in as LocalSystem or a virtual account. There the service itself can run
  `metis secret set NAME` with the value on stdin; this worked for both.
- `secrets.json` has one entry per name. When a person stores the same name again
  under their own account, the service can no longer open it (from the code, not
  tested).
- An ordinary account needs the right "Log on as a service". Without it Windows
  refused to start the service (error 1069, event 7041). The test did not grant the
  right, so no service ran under an ordinary account. Its secret opened in a second
  logon with the password, so a service with that password should open it too.
- A virtual account needs no password and no extra right. It fits when the sources
  use a stored password. For Windows authentication to a SQL Server on another
  machine a domain account is the expected choice; that was not tested.

Not measured: a domain account or a group managed service account, native amd64
hardware, Windows Server, a restart of Windows, a changed password of the account.

## Not in version 1

- Editing tasks on the screen.
- Access from the network, logins, roles.
- Starting a task when another one ends. Scripts that belong together are one
  task, and `metis run` keeps their order.
- Catching up missed runs.

## Open points

1. The memory of DuckDB processes running side by side: whether `max_running` is
   enough or a task needs its own limit.
2. How a second program is packaged without making the metis zip depend on it.

## Order of work

1. Read and check `tasks.toml` and `automation.toml`.
2. Run one workspace on time through `metis run`, with timeout, retries and
   `exclusive`, without a screen. Includes the test that kills a publish in the middle.
3. State, history and deletion of old logs. Built, see
   [State in .automation/](architecture.md#state-in-automation).
4. Many workspaces, `max_running` and the lock (built). With the lock held, and before the
   first task starts, end the runs that are left from a metis-automation that got
   SIGKILL (built), see
   [Cleanup at the start](architecture.md#cleanup-at-the-start).
5. Screen (built). The page with all tasks, the task page and the buttons, see [Screen](architecture.md#screen).
6. Failure command with an example script (built).
7. Windows service and packaging. Check whether a user who logs off makes Windows
   send `CTRL_LOGOFF_EVENT` to a `metis run` under the service and so cancels it.
   This is only a suspicion, nobody has seen it.
