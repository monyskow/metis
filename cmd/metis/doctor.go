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
	"strconv"
	"strings"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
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
		if runs {
			ok = doctorDatabase(ctx, eng, ws.Root, sub) && ok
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
	if src, err := ws.SourcesFile(env); err != nil {
		sub("sources", "MISSING: "+err.Error())
		ok = false
	} else {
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

// upgradeHint is where a user finds what to do with a database file the
// bundled engine cannot open.
const upgradeHint = "https://github.com/monyskow/metis/blob/main/docs/upgrading.md"

// doctorDatabase checks that the engine can open metis.duckdb, the file
// metis serve opens. A file written by a newer DuckDB (2.x storage, opened
// by 1.5.x) fails here instead of at serve. The file is attached read-only
// from an in-memory database after the offline settings, so doctor never
// creates or changes it, and a missing file is fine: serve creates it.
func doctorDatabase(ctx context.Context, eng *engine.Engine, root string, sub func(k, v string)) bool {
	fi, err := os.Stat(filepath.Join(root, server.Database))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		sub("database", server.Database+" none yet (metis serve creates it)")
		return true
	case err != nil:
		sub("database", server.Database+" CANNOT OPEN: "+err.Error())
		return false
	case fi.IsDir():
		sub("database", server.Database+" CANNOT OPEN: it is a folder")
		return false
	}
	cmd := eng.Command(ctx, root, "-list", "-noheader")
	cmd.Stdin = strings.NewReader(eng.Preamble(os.TempDir()) +
		"ATTACH " + engine.Quote(server.Database) + " AS metis_doctor (READ_ONLY);\n" +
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
		sub("database", server.Database+" "+status)
		if hint {
			sub("", "see "+upgradeHint)
		}
		return ok
	}
	sub("database", server.Database+" "+contentSummary(stdout.String()))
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
// after "metis.duckdb", whether doctor still passes, and whether the hint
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
