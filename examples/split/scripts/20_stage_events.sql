-- The next stage starts after both workers finish. The parts are listed by
-- name, not with a glob: a glob would also pick up a stale part file left
-- from an older split.
COPY (
    SELECT *
    FROM read_parquet(['data/raw/events_part1.parquet',
                       'data/raw/events_part2.parquet'])
    ORDER BY event_id
) TO 'data/stage/events.parquet' (FORMAT parquet, COMPRESSION zstd);

-- Fail the run if the WHERE clauses overlap or miss rows.
SELECT CASE
           WHEN count(*) <> count(DISTINCT event_id)
               THEN error('the parts overlap: duplicate event_id')
           WHEN count(*) <> (SELECT count(*) FROM app.events)
               THEN error('the parts miss rows of app.events')
       END AS check_failed,
       count(*) AS events
FROM 'data/stage/events.parquet';

SELECT kind, count(*) AS events
FROM 'data/stage/events.parquet'
GROUP BY ALL
ORDER BY kind;
