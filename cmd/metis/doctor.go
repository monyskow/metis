package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/secret"
	"github.com/monyskow/metis/internal/ui"
	"github.com/monyskow/metis/internal/workspace"
)

// cmdDoctor prints what metis knows about the tool folder and the workspace.
// It exits 1 when something needed for a run is broken.
func cmdDoctor(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("w", ".", "workspace `dir`")
	env := fs.String("env", "", "check sources.`<name>`.sql instead of sources.sql")
	db := fs.String("db", "", "check the database `file` metis serve -db would open (relative to the current folder)")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}

	ok := true
	row := func(k, v string) { fmt.Fprintf(stdout, "%-12s %s\n", k, v) }
	sub := func(k, v string) { fmt.Fprintf(stdout, "  %-18s %s\n", k, v) }

	row("metis", version)
	// A dev build from go build has no UI, which is fine. A release build
	// without it cannot serve.
	row("ui", uiStatus())
	if !ui.Available() && version != "dev" {
		ok = false
	}
	endChildrenWithMetis(stderr)
	eng, err := engine.Locate()
	if eng != nil {
		row("home", eng.Home)
	}
	runs := false // the engine starts, even if an extension is broken
	if err != nil {
		row("duckdb", "MISSING: "+err.Error())
		ok = false
	} else {
		var engOK bool
		engOK, runs = doctorEngine(ctx, eng, row, sub)
		ok = engOK && ok
	}

	ws, err := workspace.Open(*dir)
	if err != nil {
		row("workspace", "NONE: "+err.Error())
	} else {
		ok = doctorWorkspace(ws, *env, row, sub) && ok
		ok = doctorSecrets(ws.Root, sub) && ok
		if *db == "" {
			sub("database", databaseNote(ws.Root))
		} else {
			var dbEng *engine.Engine
			if runs {
				dbEng = eng
			}
			ok = doctorDatabase(ctx, dbEng, *db, sub) && ok
		}
	}

	if !ok {
		fmt.Fprintln(stdout, "\nproblems found")
		return exitFailed
	}
	fmt.Fprintln(stdout, "\nall good")
	return exitOK
}

// doctorEngine reports the engine and its extensions. runs is true when the
// engine starts and runs SQL, even if an extension is missing.
func doctorEngine(ctx context.Context, eng *engine.Engine, row, sub func(k, v string)) (ok, runs bool) {
	ver, err := eng.Version(ctx)
	if err != nil {
		row("duckdb", "BROKEN: "+err.Error())
		return false, false
	}
	row("duckdb", ver+"  "+eng.Bin)
	plat, err := eng.Platform(ctx)
	if err != nil {
		row("platform", "UNKNOWN: "+firstLine(err.Error()))
		return false, false
	}
	row("platform", plat)
	row("extensions", eng.ExtensionPath(ver, plat, "*"))

	ok = true
	for _, name := range engine.Extensions {
		if _, err := os.Stat(eng.ExtensionPath(ver, plat, name)); err != nil {
			sub(name, "missing")
			ok = false
			continue
		}
		if err := eng.LoadExtension(ctx, name); err != nil {
			sub(name, "present, LOAD FAILED: "+firstLine(err.Error()))
			ok = false
			continue
		}
		sub(name, "ok")
	}
	ok = doctorRepositories(eng, row, sub) && ok
	return ok, true
}

// unsignedNote explains the -unsigned that metis serve's duckdb shows in the
// process list (see engine.Repositories and docs/upgrading.md).
const unsignedNote = "metis serve runs duckdb with -unsigned only to point it at this folder;" +
	" its first SQL turns unsigned extensions off, before any extension loads"

// trustSHA256 is QUERY_FARM_TRUST_SHA256 from versions.env, set by
// scripts/build.sh. A plain go build leaves it empty and doctor then only
// checks the file's contents.
var trustSHA256 string

// doctorRepositories reports the trust files of the user-provided
// repositories. httpserver's LOAD check above already used them.
func doctorRepositories(eng *engine.Engine, row, sub func(k, v string)) bool {
	row("trust", eng.RepoDir)
	file := filepath.Join(eng.RepoDir, engine.QueryFarm+".duckdb_extension.repo.json")
	status, ok := trustStatus(file, trustSHA256)
	sub(engine.QueryFarm, status)
	sub("note", unsignedNote)
	return ok
}

// trustStatus checks the Query.Farm trust file: it must be the file the
// build pinned (when want is set), and in any case name query_farm and
// hold at least one public key.
func trustStatus(file, want string) (string, bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "MISSING: " + err.Error(), false
	}
	sum := sha256.Sum256(b)
	if got := hex.EncodeToString(sum[:]); want != "" && got != want {
		return "CHANGED: SHA-256 " + got + ", the build pinned " + want, false
	}
	var repo struct {
		Name       string   `json:"name"`
		PublicKeys []string `json:"public_keys"`
	}
	if err := json.Unmarshal(b, &repo); err != nil {
		return "BROKEN: " + err.Error(), false
	}
	if repo.Name != engine.QueryFarm || len(repo.PublicKeys) == 0 {
		return fmt.Sprintf("BROKEN: name %q, %d public keys", repo.Name, len(repo.PublicKeys)), false
	}
	if want == "" {
		return fmt.Sprintf("ok, %d keys (SHA-256 not pinned in this build)", len(repo.PublicKeys)), true
	}
	return "ok", true
}

func doctorWorkspace(ws *workspace.Workspace, env string, row, sub func(k, v string)) bool {
	row("workspace", ws.Root)
	ok := true
	switch src, err := ws.SourcesFile(env); {
	case err != nil:
		sub("sources", "MISSING: "+err.Error())
		ok = false
	case src == "":
		sub("sources", "none")
	default:
		sub("sources", src)
	}
	scripts, err := ws.Scripts(nil)
	if err != nil {
		// No scripts yet is fine; a bad script name is not.
		if strings.HasPrefix(err.Error(), "no scripts") {
			sub("scripts", "none yet")
			return ok
		}
		sub("scripts", "PROBLEM: "+err.Error())
		return false
	}
	for _, st := range workspace.GroupStages(scripts) {
		names := make([]string, len(st.Scripts))
		for i, s := range st.Scripts {
			names[i] = s.Path
		}
		sub(fmt.Sprintf("stage %d", st.Num), strings.Join(names, ", "))
	}
	return ok
}

// doctorSecrets reports the workspace's secrets file: how values are kept,
// and per name whether it can be used, never a value. A value that cannot
// be decrypted is a problem, as metis run and serve stop on it; one the
// environment overrides is not.
func doctorSecrets(root string, sub func(k, v string)) bool {
	st, err := secret.Load(root)
	switch {
	case err != nil:
		sub("secrets", "BROKEN: "+err.Error())
		return false
	case st.Len() == 0:
		sub("secrets", "none")
		return true
	}
	ok := true
	how := secret.Describe()
	if st.Foreign() {
		how = "written on another system (scheme " + st.Scheme() + ")"
	}
	if fi, err := os.Stat(secret.Path(root)); err == nil && runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
		how += fmt.Sprintf("; READABLE BY OTHERS (mode %04o), run chmod 600 %s", fi.Mode().Perm(), secret.FileName)
		ok = false
	}
	sub("secrets", secret.FileName+", "+how)
	for _, s := range secretStatus(st) {
		sub("  "+s.name, s.status)
		ok = s.ok && ok
	}
	return ok
}

// upgradeHint is where a user finds what to do with a database file the
// bundled engine cannot open.
const upgradeHint = "https://github.com/monyskow/metis/blob/main/docs/upgrading.md"

// databaseNote is the database line without -db: serve then starts in
// memory. A metis.duckdb in the workspace, which serve opened before -db,
// gets a hint.
func databaseNote(root string) string {
	if p, ok := oldDatabase(root); ok {
		return "in memory; found " + p + ", check it with -db " + p
	}
	return "in memory (metis serve -db <file> opens a file)"
}

// doctorDatabase checks that the engine can open db, the -db file of metis
// serve. A file written by a newer DuckDB fails here instead of at serve.
// The file is attached read-only from an in-memory database after the
// offline settings, so doctor never creates or changes it, and a missing
// file is fine when its folder exists: serve creates it. eng is nil when
// the engine does not run: then only the checks without it are made.
func doctorDatabase(ctx context.Context, eng *engine.Engine, db string, sub func(k, v string)) bool {
	if err := checkDatabaseFlag(db); err != nil {
		sub("database", db+" CANNOT OPEN: "+err.Error())
		return false
	}
	fi, err := os.Stat(db)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		sub("database", db+" none yet (metis serve -db creates it)")
		return true
	case err != nil:
		sub("database", db+" CANNOT OPEN: "+err.Error())
		return false
	case fi.IsDir():
		sub("database", db+" CANNOT OPEN: it is a folder")
		return false
	}
	if eng == nil {
		// The engine row already counts as the problem.
		sub("database", db+" not checked: duckdb does not run")
		return true
	}
	abs, err := filepath.Abs(db)
	if err != nil {
		sub("database", db+" CANNOT OPEN: "+err.Error())
		return false
	}
	cmd := eng.Command(ctx, "", "-list", "-noheader")
	cmd.Stdin = strings.NewReader(eng.Preamble(os.TempDir()) +
		"ATTACH " + engine.Quote(filepath.ToSlash(abs)) + " AS metis_doctor (READ_ONLY);\n" +
		"SELECT (SELECT count(*) FROM duckdb_tables() WHERE database_name = 'metis_doctor')" +
		" + (SELECT count(*) FROM duckdb_views() WHERE database_name = 'metis_doctor' AND NOT internal)" +
		" + (SELECT count(*) FROM duckdb_sequences() WHERE database_name = 'metis_doctor')" +
		" + (SELECT count(DISTINCT schema_name || '.' || function_name) FROM duckdb_functions()" +
		" WHERE database_name = 'metis_doctor' AND NOT internal)" +
		" + (SELECT count(*) FROM duckdb_types() WHERE database_name = 'metis_doctor' AND NOT internal);\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := stderr.String() + "\n" + stdout.String()
		if strings.TrimSpace(msg) == "" {
			msg = err.Error()
		}
		status, ok, hint := openFailure(msg)
		sub("database", db+" "+status)
		if hint {
			sub("", "see "+upgradeHint)
		}
		return ok
	}
	sub("database", db+" "+contentSummary(stdout.String()))
	return true
}

// inUseTexts are the parts of DuckDB's error when another process holds the
// file open for writing, as metis serve does. Both v1.5.6 and v2.0.1 say, in
// src/common/local_file_system.cpp:
//   - Unix: "Could not set lock on file ...: Conflicting lock is held in
//     <process>" (the lock on the file fails and F_GETLK names the holder).
//   - Windows: "Cannot open file ...: <system message>", plus a line "File is
//     already open in" and the process when the Restart Manager finds it.
//     The system message for a sharing violation is localized, so its
//     English form is only a fallback.
var inUseTexts = []string{
	"Conflicting lock is held in",
	"File is already open in",
	"being used by another process",
}

// openFailure turns DuckDB's output for a failed ATTACH into the status
// after the file name, whether doctor still passes, and whether the hint
// to docs/upgrading.md applies.
func openFailure(msg string) (status string, ok, hint bool) {
	for _, s := range inUseTexts {
		if strings.Contains(msg, s) {
			// metis serve (or another duckdb) has it open: not a
			// problem, but its format could not be checked.
			return "in use by another process, not checked", true, false
		}
	}
	if strings.Contains(msg, "created with a newer version") {
		return "CANNOT OPEN: written by a newer DuckDB", false, true
	}
	return "CANNOT OPEN: " + errorLine(msg), false, false
}

var (
	ansiRE      = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	errorLineRE = regexp.MustCompile(`^[A-Za-z ]*Error: `)
)

// errorLine returns the line of DuckDB's output that carries the error, such
// as "IO Error: ...", without color codes. Warnings may come before it.
func errorLine(msg string) string {
	msg = ansiRE.ReplaceAllString(msg, "")
	first := ""
	for _, l := range strings.Split(msg, "\n") {
		l = strings.TrimSpace(l)
		if errorLineRE.MatchString(l) {
			return l
		}
		if first == "" {
			first = l
		}
	}
	return first
}

// contentSummary describes the object count the check query printed. The
// count ends the output: DuckDB may print warnings, with color codes,
// before it.
func contentSummary(out string) string {
	out = strings.TrimSpace(ansiRE.ReplaceAllString(out, ""))
	n, err := strconv.Atoi(out[strings.LastIndexFunc(out, func(r rune) bool { return r < '0' || r > '9' })+1:])
	switch {
	case err != nil:
		return "ok, contents unknown"
	case n == 0:
		return "ok, empty"
	case n == 1:
		return "ok, 1 object (table, view, macro, ...)"
	default:
		return fmt.Sprintf("ok, %d objects (tables, views, macros, ...)", n)
	}
}

func uiStatus() string {
	if !ui.Available() {
		return "not embedded (build with scripts/build.sh)"
	}
	if ui.Version == "" {
		return "Duck-UI, version unknown"
	}
	return "Duck-UI " + ui.Version
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}
