-- The "source system" is a SQLite file that 05_seed_shop.sql creates, so the
-- example runs anywhere. Real sources should be attached READ_ONLY.
ATTACH 'shop.sqlite' AS shop (TYPE sqlite);
