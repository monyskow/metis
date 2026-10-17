-- The "source system" is a SQLite file that 05_seed_erp.sql creates and
-- grows on every run, so the example runs anywhere. Real sources should be
-- attached READ_ONLY.
ATTACH 'erp.sqlite' AS erp (TYPE sqlite);
