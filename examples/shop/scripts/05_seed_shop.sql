-- Simulates the source system. Not part of a real workspace.
DROP TABLE IF EXISTS shop.customers;
DROP TABLE IF EXISTS shop.orders;

CREATE TABLE shop.customers AS
SELECT range AS customer_id,
       'customer ' || range AS name,
       ['retail', 'wholesale', 'online'][(range % 3) + 1] AS segment
FROM range(1000);

CREATE TABLE shop.orders AS
SELECT range AS order_id,
       range % 1000 AS customer_id,
       DATE '2026-01-01' + CAST(range % 270 AS INTEGER) AS order_date,
       round(10 + (range * 7919 % 10000) / 100.0, 2) AS amount
FROM range(100000);
