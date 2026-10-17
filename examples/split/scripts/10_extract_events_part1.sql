-- One big table, two workers. This script and 10_extract_events_part2.sql
-- share stage 10, so metis may run them at the same time, each in its own
-- duckdb process (with -parallel 2 or more; the default is the number of
-- CPUs, capped at 4). metis does not parse SQL: the split is the WHERE
-- clause.
--
-- The two WHERE clauses must not overlap and together must cover every row.
-- Mind NULLs: a row with a NULL split column matches neither "< x" nor
-- ">= x".
--
-- Split on a column the source can filter fast (the primary key or an
-- indexed date), so each worker reads only its half. Check with EXPLAIN that
-- the filter reaches the source scan. The SQLite extension used here never
-- pushes a WHERE clause down, so in this example both workers read the whole
-- table and DuckDB filters it.
COPY (
    SELECT event_id, user_id, kind, CAST(created_at AS TIMESTAMP) AS created_at
    FROM app.events
    WHERE event_id < 200000
) TO 'data/raw/events_part1.parquet' (FORMAT parquet, COMPRESSION zstd);
