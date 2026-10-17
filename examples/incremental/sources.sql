-- The "source system" is a DuckDB file that 05_seed_erp.sql creates and
-- grows on every run, so the example runs anywhere. It is DuckDB and not
-- SQLite because the SQLite extension never pushes a WHERE clause to the
-- source, and the watermark filter is the point of this example. Real
-- sources should be attached READ_ONLY.
ATTACH 'erp.duckdb' AS erp;
