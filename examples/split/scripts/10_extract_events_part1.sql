-- One big table, two workers. This script and 10_extract_events_part2.sql
-- share stage 10, so metis runs them at the same time, each in its own
-- duckdb process. metis does not parse SQL: the split is the WHERE clause.
--
-- The two WHERE clauses must not overlap and together must cover every row.
-- Split on a column the source can filter fast (the primary key or an
-- indexed date), so each worker reads only its half. Mind NULLs: a row with
-- a NULL split column matches neither "< x" nor ">= x".
COPY (
    SELECT event_id, user_id, kind, CAST(created_at AS TIMESTAMP) AS created_at
    FROM app.events
    WHERE event_id < 200000
) TO 'data/raw/events_part1.parquet' (FORMAT parquet, COMPRESSION zstd);
