package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/monyskow/metis/internal/engine"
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
	if err != nil {
		row("duckdb", "MISSING: "+err.Error())
		ok = false
	} else {
		ok = doctorEngine(ctx, eng, row, sub) && ok
	}

	ws, err := workspace.Open(*dir)
	if err != nil {
		row("workspace", "NONE: "+err.Error())
	} else {
		ok = doctorWorkspace(ws, *env, row, sub) && ok
	}

	if !ok {
		fmt.Fprintln(stdout, "\nproblems found")
		return exitFailed
	}
	fmt.Fprintln(stdout, "\nall good")
	return exitOK
}

func doctorEngine(ctx context.Context, eng *engine.Engine, row, sub func(k, v string)) bool {
	ver, err := eng.Version(ctx)
	if err != nil {
		row("duckdb", "BROKEN: "+err.Error())
		return false
	}
	row("duckdb", ver+"  "+eng.Bin)
	plat, err := eng.Platform(ctx)
	if err != nil {
		row("platform", "UNKNOWN: "+firstLine(err.Error()))
		return false
	}
	row("platform", plat)
	row("extensions", eng.ExtensionPath(ver, plat, "*"))

	ok := true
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
	return ok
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
