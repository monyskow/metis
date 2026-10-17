-- Simulates the source system. Not part of a real workspace.
-- Every run appends 500 new orders:
-- - Three orders share each created_at minute and 500 is not a multiple of
--   3, so the last minute of one run is split across two runs.
-- - One order per run is committed late: its created_at is 3 minutes older
--   than orders already loaded.
-- - Two orders per run have no created_at.
CREATE TABLE IF NOT EXISTS erp.orders (
    order_id    BIGINT,
    customer_id BIGINT,
    created_at  TIMESTAMP,
    amount      DOUBLE
);

INSERT INTO erp.orders
SELECT id AS order_id,
       id % 100 AS customer_id,
       CASE
           WHEN id % 250 = 7 THEN NULL
           WHEN id % 500 = 1 THEN minute - INTERVAL 3 MINUTE
           ELSE minute
       END AS created_at,
       round(10 + (id * 7919 % 10000) / 100.0, 2) AS amount
FROM (
    SELECT id,
           TIMESTAMP '2026-01-01 00:00:00' + to_minutes(CAST(id // 3 AS BIGINT)) AS minute
    FROM (
        SELECT next_id + range AS id
        FROM range(500),
             (SELECT coalesce(max(order_id) + 1, 0) AS next_id FROM erp.orders)
    )
);
