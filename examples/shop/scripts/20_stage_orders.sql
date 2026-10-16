COPY (
    SELECT o.order_id, o.order_date, o.amount, c.customer_id, c.segment
    FROM 'data/raw/orders.parquet' o
    JOIN 'data/raw/customers.parquet' c USING (customer_id)
) TO 'data/stage/orders.parquet' (FORMAT parquet, COMPRESSION zstd);
