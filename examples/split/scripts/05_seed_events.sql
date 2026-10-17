-- Simulates the source system. Not part of a real workspace.
DROP TABLE IF EXISTS app.events;

CREATE TABLE app.events AS
SELECT range AS event_id,
       range % 5000 AS user_id,
       ['view', 'click', 'cart', 'buy'][(range % 4) + 1] AS kind,
       TIMESTAMP '2026-01-01 00:00:00' + to_seconds(CAST(range * 37 AS BIGINT)) AS created_at
FROM range(400000);
