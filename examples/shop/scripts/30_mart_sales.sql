COPY (
    SELECT segment,
           date_trunc('month', order_date) AS month,
           count(*) AS orders,
           round(sum(amount), 2) AS revenue
    FROM 'data/stage/orders.parquet'
    GROUP BY ALL
    ORDER BY segment, month
) TO 'data/mart/sales_by_segment_month.parquet' (FORMAT parquet, COMPRESSION zstd);

SELECT segment, sum(orders) AS orders, round(sum(revenue), 2) AS revenue
FROM 'data/mart/sales_by_segment_month.parquet'
GROUP BY ALL
ORDER BY segment;
