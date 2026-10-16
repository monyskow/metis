# metis

A portable, offline SQL workbench and ETL runner built on the DuckDB CLI.
Scripts are plain DuckDB SQL, the hand-off format is Parquet, and the whole
tool is one folder you unzip. See [docs/vision.md](docs/vision.md),
[docs/architecture.md](docs/architecture.md) and [docs/plan.md](docs/plan.md).

Status: M1. `metis init`, `metis run` and `metis doctor` work; `metis serve`
comes in M2.

## Build

Needs Go, bash, curl and unzip. Downloads are cached in `build/cache`.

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
Exit codes: 0 ok, 1 a script failed, 2 bad arguments or setup, 130
cancelled.

[examples/shop](examples/shop) is a four-stage workspace over SQLite and
Parquet that runs without network.

## Development

`metis` finds DuckDB next to its own binary. During development point it at
an assembled folder:

```sh
METIS_HOME=dist/metis-dev-osx_arm64 go run ./cmd/metis doctor
go test ./...
```
