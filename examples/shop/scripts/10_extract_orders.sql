-- SQLite stores dates as text; type them on the way out.
COPY (
    SELECT order_id, customer_id, CAST(order_date AS DATE) AS order_date, amount
    FROM shop.orders
) TO 'data/raw/orders.parquet' (FORMAT parquet, COMPRESSION zstd);
