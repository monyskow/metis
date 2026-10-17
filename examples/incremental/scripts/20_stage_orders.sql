-- All batches as one file for the next stages.
COPY (
    SELECT order_id, customer_id, created_at, amount
    FROM read_parquet('data/raw/orders/*/*.parquet', hive_partitioning = false)
    ORDER BY order_id
) TO 'data/stage/orders.parquet' (FORMAT parquet, COMPRESSION zstd);

-- Fail the run if the load lost or doubled a row. The count reads the whole
-- source table: fine here, too slow for a big real one.
SELECT CASE
           WHEN count(*) <> count(DISTINCT order_id)
               THEN error('duplicate order_id in data/raw/orders')
           WHEN count(*) <> (SELECT count(*) FROM erp.orders)
               THEN error('data/raw/orders does not match erp.orders')
       END AS check_failed,
       count(*) AS orders,
       max(created_at) AS newest
FROM 'data/stage/orders.parquet';
