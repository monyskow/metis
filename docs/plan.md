# Metis: plan

Milestones below become GitHub issues once the repository exists. Each
milestone ends with something runnable. Order matters: M0 decides whether
the rest happens as written.

## M0: Spike, validate the risky assumptions (1 to 2 days)

No Go code. Shell scripts and a scratch folder.

Tasks:
- Download DuckDB 1.5.x CLI for linux_amd64, osx_arm64, windows_amd64.
- Download `mssql`, `httpserver`, `sqlite_scanner` extensions for the same
  version and place them in the `extensions/v.../<platform>/` layout.
- Prove `LOAD mssql` works with the network disabled, on all three.
- `ATTACH` a real SQL Server, run a join against a local Parquet file.
- `COPY` a 10M-row table to Parquet. Record rows/s and memory.
- Check the type list from architecture.md on a table that has them.
- Build Duck-UI from source (`bun install && bun run build`). Serve `dist/`
  with any static server. Start duckdb with `httpserver`. Connect the UI
  with `X-API-Key`. Run queries against the attached mssql catalog.
- Answer the five open questions in architecture.md. Write the answers
  into architecture.md.
- Disable the network and repeat the UI flow. Note anything that breaks.

Done when: a written go/no-go for Duck-UI + httpserver, and measured
numbers for the mssql dump.

Status 2026-10-16: done on osx_arm64, verdict go. Results in
architecture.md, "Spike results (M0)". linux_amd64 and windows_amd64
repeated 2026-12-16 under emulation (#114, #115), see "Spike results
(linux_amd64 and windows_amd64)". Windows authentication works with a
local account (NTLM); open: a domain account (#3). If
no-go, the fallback decision is between
dbxlite + official `ui` and an own minimal UI, and M2 is re-planned.

## M1: Skeleton and `metis run` (3 to 5 days)

- Repository: Go module, `cmd/metis`, `internal/{workspace,runner,engine}`.
- `metis init <dir>` creates the workspace layout with example
  `sources.sql` and one example script.
- `metis run` as specified: stages, parallel within a stage, `-bail`,
  log to terminal and `logs/`, `run-<ts>.json` with data/ diff.
- `metis doctor` prints tool version, DuckDB version, platform, which
  extensions are present and loadable, and whether the workspace is valid.
- Build script: fetch pinned DuckDB and extensions for one platform (the
  developer's), assemble the distribution folder.
- Tests: runner ordering and parallelism, log capture, data/ diff.

Done when: `metis run` executes a three-stage example workspace against
SQLite and Parquet on the developer's machine from an assembled folder,
with the network disabled.

Status 2026-10-16: done on osx_arm64 (`examples/shop`, network denied with
`sandbox-exec`).

## M2: `metis serve` with Duck-UI (3 to 5 days)

- Vendor Duck-UI: pinned release tarball plus SHA-256, fetched by the
  build script, embedded as `dist/`.
- Start the engine with httpserver, random token, free loopback port.
- Serve a generated `/env.js` and a same-origin `/api/` reverse proxy
  with a response size cap, strict CSP (see architecture.md).
- Static server on loopback, browser open, clean shutdown of both
  processes on CTRL+C and SIGTERM.
- Verify no outbound network request from the UI (STUN off, no CDN,
  Pyodide not loaded unless used). Automated in
  `scripts/check-offline-ui.mjs`, run in CI.
- README section: how to reach the UI on a server through an SSH tunnel.

Done when: `metis serve` on a fresh machine with no network gives a
working UI over an attached mssql catalog.

Status 2026-10-17: done on osx_arm64. `metis serve` under `sandbox-exec`
with all outbound network denied except loopback, SQL Server 2022 in
Docker on a loopback port: headless Chrome shows the attached catalog and
runs a query over a 10M-row mssql table. Open: linux and windows runs.

## M3: Workspace polish (2 to 4 days)

- `--env` selection of `sources.<env>.sql`.
- `${VAR}` substitution: not needed. DuckDB's `getenv()` inside
  `CREATE SECRET` covers credentials from the environment (#12).
- `.gitignore` template, example scripts for incremental load
  (watermark plus anti join) and for a two-worker split of a big table.
- Exit codes and log format stable enough for cron and the Windows task
  scheduler. Document both.

## M4: Release pipeline (2 to 3 days)

- GitHub Actions matrix: linux_amd64, linux_arm64, osx_arm64,
  windows_amd64. Each job assembles the folder, runs `metis doctor` and a
  smoke `metis run` against SQLite and Parquet, zips, publishes with
  checksums. Where the runner has Chrome, it also runs
  `node scripts/check-offline-ui.mjs -dist <folder>` on the assembled
  folder. On Windows it kills serve's process tree and does not check a
  clean shutdown.
- osx_amd64 is not shipped: no upstream mssql build, and SQL Server is the
  core use case (#18, decided 2026-10-17).
- Done (#19): smoke test of each zip with the network disabled. CI
  unzips it with an empty home and the network cut (`smoke` job); before
  a release the same is done by hand on clean VMs
  ([release-checklist.md](release-checklist.md)).
- Done (#20): document macOS quarantine (`xattr -d com.apple.quarantine`)
  and Windows SmartScreen. Code signing is a separate, later decision.

Status 2026-10-17: the matrix runs in `.github/workflows/release.yml` on
pull requests that touch the build, on manual runs and on tags `v*` (draft
release with the zips and `SHA256SUMS`). Each job builds natively and checks:

| Step | linux_amd64 | linux_arm64 | osx_arm64 | windows_amd64 |
|---|---|---|---|---|
| `scripts/build.sh` | yes | yes | yes | yes (Git Bash) |
| `metis doctor`, all six extensions and the UI | yes | yes | yes | yes |
| `metis run` on examples/shop | yes | yes | yes | yes, CRLF scripts |
| `smoke` job: the zip, empty home, no network: doctor, run, serve | yes (`unshare --net`) | yes (`unshare --net`) | yes (`sandbox-exec`) | yes (firewall rule for metis.exe and duckdb.exe) |
| `go test ./...` with `METIS_HOME` | yes | yes | yes | yes, without the unix-only serve e2e test |
| offline UI check | yes | yes (Playwright Chromium) | yes | yes, serve killed, shutdown not checked |
| zip, exec bits checked | yes | yes | yes | n/a |

The `smoke` job proves the cut first: the bundled DuckDB must fail to
connect when it tries to install an extension, and on Linux and macOS curl
must fail to resolve or connect too. Clean VMs are a manual step before
each release ([release-checklist.md](release-checklist.md)).

Open: clean shutdown of serve and run on Windows (#37).

## Backlog, not scheduled

- Own minimal frontend (editor, grid, live reload log, data/ browser) if
  Duck-UI turns out to be the wrong shape for the workflow.
- Switch the UI transport to the Quack protocol once DuckDB 2.0 is out and
  a frontend supports it.

## Risks

| Risk | Impact | Mitigation |
|---|---|---|
| mssql extension is community, v0.2.x, may break between versions | Core use case | Pin DuckDB and extension versions together; M0 type tests; upgrade only after the spike checklist passes again |
| No mssql build for osx_amd64 and windows_arm64 | Some users excluded | Neither platform is shipped (#18); stated in the platform matrix |
| httpserver concurrency or multi-statement limits | UI feels slow or breaks on scripts | Measured in M0; UI is for queries, scripts go through `metis run` |
| Duck-UI config injection outside Docker is awkward | serve is clunky | M0 finds the mechanism; worst case a generated `config.js` or patch kept in the vendored build |
| Windows auth (SSPI) to SQL Server | Blocks domain-only servers on Windows | Works with a local account (NTLM); test with a domain account (#3); SQL login is the fallback and the only method on Linux |
| Locked-down servers block unsigned binaries | Tool cannot run at all | Not signed for now (#21, 2026-12-17); an admin can allow metis with an AppLocker path or hash rule; signing would change the release process |
| DuckDB 2.0 changes the server story | Rework of serve | Integration kept to one package; nothing else depends on httpserver |

## Decisions needed from the owner

1. SQL Server authentication in the target environments: SQL login,
   Windows domain, or both. Decided 2026-12-16: SQL login only on Linux,
   both SQL login and Windows domain (SSPI) on Windows; Kerberos on Linux
   is not needed (#3).
2. Whether macOS Intel must be supported. Decided 2026-10-17: no,
   osx_amd64 is not shipped (#18).
3. Whether servers enforce binary signing (AppLocker, Gatekeeper
   notarization). Decided 2026-12-17: binaries are not signed for now
   (#21). Where AppLocker blocks metis, an admin can allow it with a path
   or hash rule.
4. Typical data sizes, to pick sensible defaults for `--parallel` and
   Parquet row group size. Answered 2026-12-16: from 10 thousand to
   100 million rows per table. The range is too wide for one tuned value,
   so the defaults stay: `-parallel` is the CPU count capped at 4, and the
   row group size is DuckDB's own default; a script sets `ROW_GROUP_SIZE`
   in its `COPY` when it needs another.
