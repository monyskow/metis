-- The "source system" is a SQLite file that 05_seed_events.sql creates, so
-- the example runs anywhere. Real sources should be attached READ_ONLY.
ATTACH 'events.sqlite' AS app (TYPE sqlite);
