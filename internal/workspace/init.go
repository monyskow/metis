package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// DataDirs are the conventional data/ subfolders. metis run creates them when
// missing; any other subfolder is the scripts' business.
var DataDirs = []string{"data/raw", "data/stage", "data/mart"}

var initDirs = append(append([]string{ScriptsDir}, DataDirs...), LogsDir)

var initFiles = map[string]string{
	"sources.sql": `-- Connections. Runs before every script and in metis serve.
-- Extensions are bundled with metis; LOAD never downloads anything.
-- Keep this file out of version control when it holds passwords.

-- SQL Server, password from the environment (see README, Credentials).
-- TRUST_SERVER_CERTIFICATE true accepts a self-signed server certificate:
-- LOAD mssql;
-- CREATE SECRET erp_secret (TYPE mssql, HOST 'host', PORT 1433,
--     DATABASE 'erp', USER getenv('ERP_USER'), PASSWORD getenv('ERP_PASS'),
--     TRUST_SERVER_CERTIFICATE true);
-- ATTACH '' AS erp (TYPE mssql, SECRET erp_secret, READ_ONLY);

-- SQL Server on Windows, as the Windows account that runs metis
-- (see README, Windows authentication):
-- LOAD mssql;
-- ATTACH 'Server=host.example.com,1433;Database=erp;Trusted_Connection=yes'
--     AS erp (TYPE mssql, READ_ONLY);

-- SQLite:
-- ATTACH 'source/app.sqlite' AS app (TYPE sqlite, READ_ONLY);

-- PostgreSQL:
-- ATTACH 'host=localhost dbname=app user=reader' AS pg (TYPE postgres, READ_ONLY);
`,
	"scripts/10_example.sql": `-- Scripts run in stages by numeric prefix: all 10_* first, then 20_*, ...
-- Scripts with the same prefix run in parallel. Paths are relative to the
-- workspace root.

COPY (
    SELECT range AS id, 'item ' || range AS name
    FROM range(1000)
) TO 'data/raw/example.parquet' (FORMAT parquet, COMPRESSION zstd);

SELECT count(*) AS rows FROM 'data/raw/example.parquet';
`,
	".gitignore": `data/
logs/
tmp/
sources*.sql
secrets.json*
*.duckdb
*.duckdb.wal
`,
}

// Init creates the workspace layout in dir. Existing files are left alone.
// It returns the workspace-relative paths it created.
func Init(dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var created []string
	for _, d := range initDirs {
		p := filepath.Join(dir, filepath.FromSlash(d))
		if _, err := os.Stat(p); err == nil {
			continue
		}
		if err := os.MkdirAll(p, 0o755); err != nil {
			return created, err
		}
		created = append(created, d+"/")
	}
	names := make([]string, 0, len(initFiles))
	for n := range initFiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		p := filepath.Join(dir, filepath.FromSlash(n))
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return created, err
		}
		_, werr := f.WriteString(initFiles[n])
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			return created, werr
		}
		created = append(created, n)
	}
	return created, nil
}
