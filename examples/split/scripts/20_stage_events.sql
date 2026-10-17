-- The next stage starts after both workers finish. A glob reads the parts
-- as one table.
COPY (
    SELECT * FROM 'data/raw/events_part*.parquet' ORDER BY event_id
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
