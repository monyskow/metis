package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/extension"
	"github.com/monyskow/metis/internal/workspace"
)

const extUsage = "Usage: metis ext add [-w dir] <name>"

// cmdExt runs "metis ext <subcommand>". add is the only one.
func cmdExt(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "add" {
		fmt.Fprintln(stderr, extUsage)
		return exitUsage
	}
	return cmdExtAdd(ctx, args[1:], stdout, stderr)
}

// cmdExtAdd downloads an extension from DuckDB's core or community
// repository into the workspace's extensions/ folder, for the bundled
// engine's DuckDB version and platform, so LOAD finds it offline in run
// and serve. It is the only command that uses the network.
func cmdExtAdd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("ext add", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("w", ".", "workspace `dir`")
	fs.Usage = func() {
		fmt.Fprintln(stderr, extUsage)
		fs.PrintDefaults()
	}
	names, err := parseInterspersed(fs, args)
	if err != nil {
		return parseExit(err)
	}
	if len(names) != 1 {
		fs.Usage()
		return exitUsage
	}
	name := names[0]
	if err := checkExtensionName(name); err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}
	ws, err := workspace.Open(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return workspaceExit(err)
	}
	endChildrenWithMetis(stderr)
	eng, err := locateEngine(ws)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	if eng.UserExtDir == "" {
		// The workspace is the tool folder, which metis never writes to.
		fmt.Fprintf(stderr, "metis: %s is the metis folder; pick a workspace with -w\n", ws.Root)
		return exitUsage
	}
	req, err := extensionRequest(ctx, eng, name)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	res, err := extension.Add(ctx, req)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return extAddExit(ctx, err)
	}
	fmt.Fprintf(stdout, "added %s %s from %s: %s\n", name, res.Metadata.ExtensionVersion, res.Repository.Name, res.Path)
	return exitOK
}

// checkExtensionName refuses a name LOAD cannot take and one metis ships:
// the tool folder comes first, so a downloaded copy would never load, and
// a copy of httpserver would be what a plain LOAD httpserver finds.
func checkExtensionName(name string) error {
	if !extensionNameRE.MatchString(name) {
		return fmt.Errorf("bad extension name %q: letters, digits and _ only", name)
	}
	// DuckDB matches extension names without case, so EXCEL is excel.
	i := slices.IndexFunc(engine.Extensions, func(shipped string) bool { return strings.EqualFold(shipped, name) })
	if i < 0 {
		return nil
	}
	shipped := engine.Extensions[i]
	return fmt.Errorf("metis ships %s already, %s works without ext add", shipped, strings.TrimSuffix(engine.Load(shipped), ";"))
}

// extensionRequest asks the bundled engine for its DuckDB version and
// platform, which pick the file to download and the folder under
// eng.UserExtDir it goes to.
func extensionRequest(ctx context.Context, eng *engine.Engine, name string) (extension.Request, error) {
	version, err := eng.Version(ctx)
	if err != nil {
		return extension.Request{}, err
	}
	platform, err := eng.Platform(ctx)
	if err != nil {
		return extension.Request{}, fmt.Errorf("duckdb platform: %w", err)
	}
	return extension.Request{
		Name:     name,
		Version:  version,
		Platform: platform,
		Dir:      eng.UserExtDir,
	}, nil
}

// extAddExit maps an error from extension.Add to an exit code. A name no
// repository has for this build is a bad argument; CTRL+C is an
// interruption; the rest (network, disk) are failures.
func extAddExit(ctx context.Context, err error) int {
	switch {
	case errors.Is(err, extension.ErrNotFound):
		return exitUsage
	case ctx.Err() != nil:
		return exitCancelled
	default:
		return exitFailed
	}
}
