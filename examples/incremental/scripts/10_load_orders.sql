-- Incremental load: watermark plus anti join.
--
-- Every run adds one batch of new orders under data/raw/orders/. Nothing
-- already loaded is read from the source again or rewritten.
--
-- 1. Watermark: the newest created_at already in data/raw/orders/.
-- 2. Read the source from the watermark on, with >= and not >. Rows that
--    share the watermark timestamp can arrive after the last run; > would
--    lose them for good.
-- 3. >= also returns rows loaded last time. The anti join on the key drops
--    them, so every order lands exactly once.

-- On the first run data/raw/orders/ has no files and read_parquet fails on
-- an empty list. An empty file with the same columns keeps the read valid.
COPY (SELECT NULL::BIGINT AS order_id, NULL::TIMESTAMP AS created_at LIMIT 0)
TO 'tmp/orders_empty.parquet' (FORMAT parquet);

SET VARIABLE batches = (
    SELECT coalesce(list(file), []) FROM glob('data/raw/orders/*/*.parquet')
);

CREATE TEMP TABLE loaded AS
SELECT order_id, created_at
FROM read_parquet(['tmp/orders_empty.parquet'] || getvariable('batches'),
                  union_by_name = true);

SET VARIABLE watermark = (
    SELECT coalesce(max(created_at), TIMESTAMP '1970-01-01') FROM loaded
);

-- SQLite stores timestamps as text; type them on the way out.
CREATE TEMP TABLE new_orders AS
WITH src AS (
    SELECT order_id, customer_id, CAST(created_at AS TIMESTAMP) AS created_at, amount
    FROM erp.orders
)
SELECT src.*
FROM src
ANTI JOIN loaded USING (order_id)
WHERE src.created_at >= getvariable('watermark');

-- PARTITION_BY with APPEND writes a new file with a unique name on every
-- run, and creates the folders it needs. Zero new rows write nothing.
COPY (
    SELECT *, strftime(now(), '%Y%m%d_%H%M%S') AS batch FROM new_orders
) TO 'data/raw/orders' (
    FORMAT parquet, COMPRESSION zstd,
    PARTITION_BY (batch), APPEND, FILENAME_PATTERN 'orders_{uuid}'
);

SELECT getvariable('watermark') AS watermark,
       (SELECT count(*) FROM erp.orders
        WHERE CAST(created_at AS TIMESTAMP) >= getvariable('watermark')) AS read_from_source,
       (SELECT count(*) FROM new_orders) AS new_rows;
