-- Incremental load: watermark plus anti join.
--
-- Every run adds one batch of new orders under data/raw/orders/. Rows that
-- are already loaded are not rewritten, and only recent rows are read from
-- the source.
--
-- 1. Watermark: the newest created_at already in data/raw/orders/.
-- 2. Read the source from 5 minutes before the watermark on (the lookback).
--    The pattern assumes created_at is set when the row is committed, so it
--    grows over time. A row committed late with an older created_at, or
--    rows that share the watermark minute, would fall behind a plain
--    "> watermark" and be lost. The lookback catches rows up to 5 minutes
--    late; widen it if your source commits later than that.
-- 3. The lookback reads some rows again. The anti join on the key drops
--    the ones already loaded.

-- On the first run data/raw/orders/ has no files and read_parquet fails on
-- an empty list. This empty file with the same columns keeps the read
-- valid. It sits next to the batch folders, outside the batch=*/ glob.
COPY (SELECT NULL::BIGINT AS order_id, NULL::TIMESTAMP AS created_at LIMIT 0)
TO 'data/raw/orders_empty.parquet' (FORMAT parquet);

SET VARIABLE batches = (
    SELECT ['data/raw/orders_empty.parquet'] || coalesce(list(file), [])
    FROM glob('data/raw/orders/*/*.parquet')
);

SET VARIABLE since = (
    SELECT coalesce(max(created_at) - INTERVAL 5 MINUTE, TIMESTAMP '1970-01-01')
    FROM read_parquet(getvariable('batches'), union_by_name = true)
);

-- Keys already loaded inside the window. Rows without created_at match no
-- window, so they are read every run and their keys are kept here too.
CREATE TEMP TABLE loaded AS
SELECT order_id
FROM read_parquet(getvariable('batches'), union_by_name = true)
WHERE created_at >= getvariable('since') OR created_at IS NULL;

-- The raw column is compared with a value, no function around it, so
-- DuckDB pushes the filter into the source scan: EXPLAIN shows it under
-- "Filters" of the scan. On a real source created_at needs an index, or
-- every run still reads the whole table there.
CREATE TEMP TABLE from_source AS
SELECT order_id, customer_id, created_at, amount
FROM erp.orders
WHERE created_at >= getvariable('since') OR created_at IS NULL;

CREATE TEMP TABLE new_orders AS
SELECT * FROM from_source ANTI JOIN loaded USING (order_id);

-- PARTITION_BY with APPEND writes a new file with a unique name on every
-- run, and creates the folders it needs. Zero new rows write nothing.
COPY (
    SELECT *, strftime(now(), '%Y%m%d_%H%M%S') AS batch FROM new_orders
) TO 'data/raw/orders' (
    FORMAT parquet, COMPRESSION zstd,
    PARTITION_BY (batch), APPEND, FILENAME_PATTERN 'orders_{uuid}'
);

SELECT getvariable('since') AS read_since,
       (SELECT count(*) FROM from_source) AS read_from_source,
       (SELECT count(*) FROM new_orders) AS new_rows;
