-- Simulates the source system. Not part of a real workspace.
-- Every run appends 500 new orders. Three orders share each created_at
-- minute and 500 is not a multiple of 3, so the last minute of one run is
-- split across two runs: rows arrive late at the watermark.
CREATE TABLE IF NOT EXISTS erp.orders (
    order_id    BIGINT,
    customer_id BIGINT,
    created_at  TIMESTAMP,
    amount      DOUBLE
);

INSERT INTO erp.orders
SELECT id AS order_id,
       id % 100 AS customer_id,
       TIMESTAMP '2026-01-01 00:00:00' + to_minutes(CAST(id // 3 AS BIGINT)) AS created_at,
       round(10 + (id * 7919 % 10000) / 100.0, 2) AS amount
FROM (
    SELECT next_id + range AS id
    FROM range(500),
         (SELECT coalesce(max(order_id) + 1, 0) AS next_id FROM erp.orders)
);
