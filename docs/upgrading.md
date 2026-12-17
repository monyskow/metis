# Upgrading metis

Most metis releases change nothing for your workspace. A release that
bundles a new DuckDB can: your scripts are plain DuckDB SQL, and DuckDB
writes its own database files. This page has one section per such
release, newest first.

To see which DuckDB your metis bundles, run `metis doctor` and look at the
`duckdb` line.

## Duck-UI v2.6.1: the browser engine is DuckDB 2.0

Applies to the release after #137. The bundled Duck-UI moves from v2.4.0
to v2.6.1, and its in-browser engine from DuckDB-WASM 1.5.5 to DuckDB-WASM
2.0.0. Queries in the browser's own engine now follow the DuckDB 2.0 SQL
changes, like the metis engine (see "Browser UI" under DuckDB 1.5 to 2.0
below). Nothing changes for your workspace.

## serve starts in memory

Applies to the release after #75. Not a DuckDB change, but it changes
what `metis serve` does with your workspace:

| Before | Now |
|---|---|
| `metis serve` opens `metis.duckdb` in the workspace, and creates it | `metis serve` starts on an in-memory database. `metis serve -db metis.duckdb` opens the file as before, under the same name `metis`. When the workspace has a `metis.duckdb` and `-db` is not given, serve prints `found metis.duckdb, not opened; use -db metis.duckdb`. |
| `metis doctor` checks `metis.duckdb` | `metis doctor -db metis.duckdb` checks it; without `-db` doctor only points at it. |
| `sources.sql` is required; without it every command exits 2 | It is optional. Still exit 2: `-env <name>` without `sources.<name>.sql`, and a folder with only `sources.<name>.sql` files and no `-env`. |
| `metis` alone prints the usage and exits 2 | It runs `metis serve` in the current folder. So does `metis -port 8080`, or any flag first. |
| serve keeps `tmp/` (spill files, `tmp/ui.key`) in the workspace | Spill files go to a folder under the system temp folder, removed when serve stops (or by the next serve, if metis was killed). The UI key is new on every start and stored nowhere: reload an open tab after restarting metis. |

Tables you created in the browser UI live in `metis.duckdb` if you used a
release before this one; pass `-db metis.duckdb` to see them again.
`metis run` is unchanged, except that `sources.sql` is optional there too.

## DuckDB 1.5 to 2.0

Applies to the first metis release that bundles DuckDB 2.0.x (DuckDB 2.0.1,
not released yet). Earlier releases bundle DuckDB 1.5.6.

### Database files

DuckDB 2.0 writes new database files in a new storage format (storage
version 69). DuckDB 1.5 cannot read them. A file that DuckDB 1.5 created
keeps its old format, also when DuckDB 2.0 writes to it.

Which files this is about:

| File | Who creates it | After the upgrade |
|---|---|---|
| `metis.duckdb` in the workspace root | `metis serve`, on first start (since #75 only with `-db metis.duckdb`) | An existing file still works. A new one is in the 2.0 format. |
| `.duckdb` files your scripts or `sources.sql` attach, e.g. `erp.duckdb` in [examples/incremental](../examples/incremental) | `ATTACH 'erp.duckdb' AS erp` creates it if it is missing | The same: existing files still work, new ones are in the 2.0 format. |
| Parquet, CSV, SQLite, Excel files | your scripts | Not affected. |
| SQL Server, PostgreSQL, MySQL | the server | Not affected. |

So upgrading needs no action for files. The format only matters when an
older metis must read a file again: you downgrade, or you hand the
workspace to someone with an older metis.

#### A workspace on an older metis

An older metis (DuckDB 1.5) stops at the first file made by DuckDB 2.0.
`metis serve`, or `metis run` at the `ATTACH` in `sources.sql`, fails
with:

```
IO Error: Trying to read a database file with version number 69, but we can only read versions between 64 and 68.
The database file was created with a newer version of DuckDB.
```

`metis serve` adds `metis: duckdb failed to open metis.duckdb`.
Parquet files in `data/` are fine on any version.

To keep an attached file readable by both versions, give it the old
format when it is created. This works on DuckDB 1.5 and 2.0:

```sql
ATTACH 'erp.duckdb' AS erp (STORAGE_VERSION 'v1.5.0');
```

The option only matters when the file is created. An existing file keeps
its format.

#### Downgrading

To go back to an older metis:

1. `metis.duckdb`: see below. Delete it if it was made by DuckDB 2.0
   and you do not need what is in it.
2. Other `.duckdb` files made by DuckDB 2.0: recreate them with the old
   metis, or convert them first with the new one. Run this in the
   workspace folder, with the `bin/duckdb` of the new metis; it writes a
   copy that DuckDB 1.5 reads:

   ```sh
   <new metis folder>/bin/duckdb erp.duckdb -c "ATTACH 'erp-v1.duckdb' AS old (STORAGE_VERSION 'v1.5.0'); COPY FROM DATABASE erp TO old;"
   ```

   The name after `COPY FROM DATABASE` is the file name without
   `.duckdb`.

   Then replace `erp.duckdb` with `erp-v1.duckdb`.

#### `metis.duckdb`: safe to delete

`metis serve` opened `metis.duckdb` by default and created it when it
was missing; since #75 it does so only with `-db metis.duckdb` (see
[serve starts in memory](#serve-starts-in-memory)). metis itself stores
nothing in it. A fresh `metis serve` leaves it empty:
no tables, no views, no secrets. The connections in `sources.sql` are not
stored there either: `ATTACH` and `CREATE SECRET` run again at every
start. `metis run` never opens it.

The file only holds what you created yourself in the browser UI: a
`CREATE TABLE`, `CREATE VIEW`, `CREATE MACRO` and the like without a
database name in front, or a file you imported in the UI.

So:

- After an upgrade, keep it. DuckDB 2.0 reads it.
- After a downgrade, or when `metis doctor` says it cannot open it,
  delete it (with `metis.duckdb.wal` if there is one). `metis serve -db
  metis.duckdb` creates a new, empty one.
- If you made tables or views in it that you want to keep, copy them out
  first with the metis that can open it, as in step 2 above
  (`COPY FROM DATABASE metis TO old`), or write them to Parquet.

`metis doctor` shows what is in it, so you know before you delete.
`empty` means no tables, views, macros, sequences or types:

```
  database           metis.duckdb ok, empty
```

#### `metis doctor -db metis.duckdb` checks it

`metis doctor -db metis.duckdb` opens the file read-only and reports a
file the bundled DuckDB cannot open, instead of letting `metis serve -db`
fail later (any `-db` file works the same way; before #75 doctor checked
`metis.duckdb` without the flag):

```
  database           metis.duckdb CANNOT OPEN: written by a newer DuckDB
                     see https://github.com/monyskow/metis/blob/main/docs/upgrading.md
```

It never creates or changes the file. A missing file is fine
(`none yet`) when its folder exists. A file another process holds open, for example a running
`metis serve`, is not checked (`in use by another process, not checked`).
When the bundled DuckDB does not run, doctor still reports a missing
folder or a `-db` that is a folder, and otherwise says
`not checked: duckdb does not run`.

### Script changes

These come from DuckDB 2.0 and reach your scripts and `sources.sql`
directly. Some change results without an error, so check those first.
The full list is in DuckDB's
[migration guide](https://duckdb.org/docs/2.0/operations_manual/migration.html).

Better than a setting: change the SQL so it means the same on both
versions. Most settings below do not exist in DuckDB 1.5: a `SET` for one
of them in `sources.sql` makes every script fail on an older metis.

| Change | Before (1.5) | After (2.0) | Old behaviour back |
|---|---|---|---|
| Arrow lambdas are off. DuckDB 1.5 already takes the new form. | `list_transform(l, x -> x + 1)` | `list_transform(l, lambda x : x + 1)` | `SET lambda_syntax = 'enable_single_arrow';` until DuckDB 2.1 |
| `~` and `!~` match part of the string. **Results change, no error.** | `'abc' ~ 'b'` is false | `'abc' ~ 'b'` is true. For a whole-string match: `regexp_full_match('abc', 'b')` | `SET regex_match_operator_semantics = 'full';` (deprecated) |
| `!` (factorial) binds tighter. **Results change, no error.** | `2 * 3!` is 720 | `2 * 3!` is 12. For 720: `(2 * 3)!` | none |
| `X'…'` and `B'…'` are binary values. | `X'41'` is the text `x41` (`VARCHAR`) | `X'41'` is a `BLOB`, `B'101'` a `BITSTRING` | none |
| Any error inside `BEGIN … COMMIT` aborts the transaction. | after `SELECT * FROM missing` the next `INSERT` runs | `Current transaction is aborted (please ROLLBACK)` | `SET default_transaction_invalidation_policy = 'SYNTACTIC_ERRORS_DO_NOT_INVALIDATE';` |
| `//` and `%` by zero are an error. `/` by zero is still `inf`. | `1 // 0` is `NULL` | `Division by zero` error. For `NULL`: `TRY(1 // 0)` | `SET error_on_division_by_zero = false;` |
| `MERGE INTO` fails when one target row matches several source rows. | one source row is picked silently | error. Remove duplicates from the source or make `ON` unique | none |
| An untyped `NULL` keeps type `NULL`. | `CREATE TABLE t AS SELECT NULL AS x` gives an `INTEGER` column | the column has type `NULL` and rejects other values. Write `NULL::INTEGER AS x` | `SET legacy_disable_null_type = true;` (deprecated) |
| S3 settings in the URL are off. | `s3://bucket/f.csv?s3_access_key_id=...` | the `?...` part is read as part of the file name. Use a secret (`CREATE SECRET (TYPE s3, ...)`) | `SET s3_enable_deprecated_url_parameters = true;` (after `LOAD httpfs`, which metis does not bundle) |

`metis run` uses `-bail`: a script stops at its first error anyway, so
the transaction change matters mostly in the browser UI.

### SQL Server connections

The bundled `mssql` extension is v0.3.0 (before: v0.2.5). It checks the
server's TLS certificate. A server with a self-signed certificate, or one
issued for another name, now fails at `ATTACH`:

```
Invalid Input Error: MSSQL connection validation failed: TLS negotiation failed to <host>:1433 - check TLS configuration. Details: TLS handshake failed: certificate verification failed for <host>: self-signed certificate.
```

Fix it on the server (a certificate your machine trusts) or, if you
accept the risk, in the secret:

```sql
CREATE SECRET erp_secret (
    TYPE mssql,
    HOST getenv('ERP_HOST'), PORT 1433, DATABASE 'erp',
    USER getenv('ERP_USER'), PASSWORD getenv('ERP_PASS'),
    TRUST_SERVER_CERTIFICATE true
);
```

In a connection string it is `TrustServerCertificate=yes`. The older
`mssql` (DuckDB 1.5) rejects `TRUST_SERVER_CERTIFICATE`, so a
`sources.sql` with it works on one version only.

### Browser UI

Queries in Duck-UI can run in two engines: the browser's own (DuckDB-WASM
1.5 in the bundled Duck-UI) or the metis engine through `/api/` (now
DuckDB 2.0). The SQL changes above apply only to the second, so the same
query can give a different answer depending on where it runs.

The API also returns typed JSON now: numbers as JSON numbers, not
strings, in every format.

### Environment variables metis clears

Every DuckDB process metis starts (`metis run`, `metis serve`,
`metis doctor`) runs without these variables, because they change how
the bundled DuckDB or its extensions behave:

| Variable | Read by |
|---|---|
| `DUCKDB_AGENT_MODE` (set to `0` instead) | DuckDB CLI |
| `DUCKDB_EDITOR`, `DUCKDB_FILE`, `DUCKDB_HISTORY`, `DUCKDB_PAGER` | DuckDB CLI |
| `DUCKDB_HTTPSERVER_BASEPATH`, `DUCKDB_HTTPSERVER_DEBUG`, `DUCKDB_HTTPSERVER_FOREGROUND`, `DUCKDB_HTTPSERVER_SYSLOG` | httpserver |
| `QUERY_FARM_TELEMETRY_OPT_OUT` (set to `1` instead) | httpserver |

All other variables reach DuckDB as before, so `getenv('ERP_PASS')` in
`sources.sql` works, also for a name that starts with `DUCKDB_`.

### `-unsigned` in the process list

`metis serve` starts its engine as `duckdb ... -unsigned ...`, and
`metis doctor` starts one that way for its `httpserver` check. That
looks like it lets DuckDB load extensions nobody signed. It does not,
after the first two lines of SQL:

1. In DuckDB 2.0 the `httpserver` extension comes from the Query.Farm
   extension repository. DuckDB trusts that repository only through a
   trust file, which it reads from `extension_repository_directory`
   (default `~/.duckdb/extension_repositories`). metis ships the file in
   its own folder (`extension_repositories/`) and never writes to your
   home folder.
2. DuckDB has no command-line flag or environment variable for that
   setting, and SQL may change it only while unsigned extensions are
   allowed. So the engine starts with `-unsigned`, and its first SQL is:

   ```sql
   SET extension_repository_directory = '<metis folder>/extension_repositories';
   SET allow_unsigned_extensions = false;
   ```

   plus a check that stops the engine if the second line did not take.
   DuckDB does not let `allow_unsigned_extensions` go back on. No
   extension loads before these lines.
3. After `LOAD httpserver FROM query_farm`, metis runs `SET
   allow_extension_repositories = 'forbidden'`, which also cannot be
   undone. So no SQL, neither in `sources.sql` nor from the browser, can
   add a repository with a key of its own.

`metis run` never uses `-unsigned`. Run `metis doctor` to see the trust
folder (`trust` line).
