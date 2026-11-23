package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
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
	return ok, true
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
	if errors.Is(err, fs.ErrNotExist) {
		sub("database", server.Database+" none yet (metis serve creates it)")
		return true
	}
	if err == nil && fi.IsDir() {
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
		msg := strings.TrimSpace(stderr.String() + "\n" + stdout.String())
		if msg == "" {
			msg = err.Error()
		}
		switch {
		case strings.Contains(msg, "Conflicting lock"):
			// metis serve (or another duckdb) has it open: not a problem,
			// but its format could not be checked.
			sub("database", server.Database+" in use by another process, not checked")
			return true
		case strings.Contains(msg, "created with a newer version"):
			sub("database", server.Database+" CANNOT OPEN: written by a newer DuckDB")
		default:
			sub("database", server.Database+" CANNOT OPEN: "+firstLine(msg))
		}
		sub("", "see "+upgradeHint)
		return false
	}
	// The count ends the output: DuckDB may print warnings, with color
	// codes, before it.
	out := strings.TrimSpace(stdout.String())
	n, err := strconv.Atoi(out[strings.LastIndexFunc(out, func(r rune) bool { return r < '0' || r > '9' })+1:])
	switch {
	case err != nil:
		sub("database", server.Database+" ok")
	case n == 0:
		sub("database", server.Database+" ok, empty")
	case n == 1:
		sub("database", server.Database+" ok, 1 object (table, view, macro, ...)")
	default:
		sub("database", fmt.Sprintf("%s ok, %d objects (tables, views, macros, ...)", server.Database, n))
	}
	return true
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
