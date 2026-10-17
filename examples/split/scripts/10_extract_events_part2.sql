-- Second half of app.events. See 10_extract_events_part1.sql. Each worker
-- writes its own file: two processes cannot write one file.
COPY (
    SELECT event_id, user_id, kind, CAST(created_at AS TIMESTAMP) AS created_at
    FROM app.events
    WHERE event_id >= 200000 OR event_id IS NULL
) TO 'data/raw/events_part2.parquet' (FORMAT parquet, COMPRESSION zstd);
