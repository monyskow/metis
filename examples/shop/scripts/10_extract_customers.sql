COPY (FROM shop.customers)
TO 'data/raw/customers.parquet' (FORMAT parquet, COMPRESSION zstd);
