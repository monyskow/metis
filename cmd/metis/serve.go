package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/lineout"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/ui"
	"github.com/monyskow/metis/internal/uiserver"
	"github.com/monyskow/metis/internal/workspace"
	"golang.org/x/term"
)

// uiFS returns the Duck-UI bundle; tests replace it.
var uiFS = ui.FS

// listen opens the UI port; tests replace it to fake listen errors.
var listen = net.Listen

// Shutdown bounds. Both run at the same time. A query still running when
// the engine is killed ends, and so does its request to the UI server.
// Killing DuckDB loses no committed data: the WAL is replayed on next open.
const (
	shutdownTimeout   = 3 * time.Second // UI server: requests still running are cut
	engineStopTimeout = 2 * time.Second // engine: closed stdin, then killed
)

const serveUsage = `Usage: metis serve [flags]

Serves the Duck-UI on 127.0.0.1 with one DuckDB engine behind it and opens
the browser. CTRL+C stops both.
`

// cmdServe runs the engine and the UI until ctx ends. It binds loopback
// only; on a server, reach it through an SSH tunnel.
func cmdServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	// Engine output, the UI server's log and metis's own messages share the
	// terminal: whole lines only.
	errw := lineout.NewSink(stderr)
	stderr = errw
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("w", ".", "workspace `dir`")
	env := fs.String("env", "", "use sources.`<name>`.sql instead of sources.sql")
	port := fs.Int("port", 0, "UI port on 127.0.0.1; 0 = a free one")
	noOpen := fs.Bool("no-open", false, "do not open the browser")
	fs.Usage = func() {
		fmt.Fprint(stderr, serveUsage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "metis: serve takes no arguments, got %q\n", fs.Arg(0))
		return exitUsage
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintf(stderr, "metis: bad -port %d, want 1 to 65535 or 0 for a free port\n", *port)
		return exitUsage
	}

	ws, err := workspace.Open(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return workspaceExit(err)
	}
	sources, err := ws.SourcesFile(*env)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return workspaceExit(err)
	}
	key, err := uiserver.LoadOrCreateKey(filepath.Join(ws.Root, uiserver.KeyFile))
	if err != nil {
		fmt.Fprintf(stderr, "metis: UI key: %v\n", err)
		return exitFailed
	}
	ref := &engineRef{}
	h, err := uiserver.New(uiFS(), ref, uiserver.Options{Key: key, Log: stderr})
	if err != nil {
		// A binary without the UI bundle is an install problem.
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	// Listen before the engine starts, which can take long: a busy port
	// fails at once and the port is ours while sources.sql runs.
	ln, err := listen("tcp", net.JoinHostPort(server.Host, strconv.Itoa(*port)))
	if err != nil {
		fmt.Fprintf(stderr, "metis: UI port: %v\n", err)
		// Only a -port someone else holds is fixed by another argument.
		// No free port, too many open files and the like are not.
		if *port == 0 || !addrInUse(err) {
			return exitFailed
		}
		fmt.Fprintln(stderr, "metis: pick another -port, or leave it out for a free one")
		return exitUsage
	}
	defer func() { _ = ln.Close() }()
	// A missing engine is an install problem, as in metis run.
	endChildrenWithMetis(stderr)
	eng, err := engine.Locate()
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}

	died := make(chan error, 1)
	engineLog := lineout.NewPrefixer(errw, "duckdb: ")
	defer engineLog.Flush()
	fmt.Fprintf(stdout, "starting duckdb with %s\n", filepath.Base(sources))
	srv, err := server.Start(ctx, eng, ws, server.Options{
		Env:         *env,
		Log:         engineLog,
		StopTimeout: engineStopTimeout,
		OnExit: func(err error) {
			select {
			case died <- err:
			default:
			}
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(errw, "metis: cancelled")
			return exitCancelled
		}
		fmt.Fprintf(errw, "metis: %s\n", engineError(err))
		return exitFailed
	}
	ref.s.Store(srv)

	hs := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		// No ReadTimeout or WriteTimeout: a query may run for a long time.
	}
	served := make(chan error, 1)
	go func() { served <- hs.Serve(ln) }()

	url := "http://" + ln.Addr().String() + "/"
	keys := readRestartKey(terminalStdin(), errw)
	fmt.Fprintf(stdout, "\nworkspace  %s\nsources    %s\nui         %s\n\n", ws.Root, sources, url)
	fmt.Fprintln(stdout, "Press CTRL+C to stop.")
	if keys != nil {
		fmt.Fprintln(stdout, "Type r and Enter to restart the engine, which cancels a running query.")
	}
	if !*noOpen {
		go func() {
			if err := openBrowser(url); err != nil {
				fmt.Fprintf(errw, "metis: could not open a browser (%v); open %s yourself\n", err, url)
			}
		}()
	}

	code := supervise(ctx, srv, served, died, keys, errw)

	// The engine goes first, or at the same time: a long query in flight then
	// ends at once instead of holding the UI server's shutdown.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		srv.Stop()
	}()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		_ = hs.Close()
	}
	wg.Wait()
	return code
}

// restarter is the part of server.Server that supervise needs.
type restarter interface {
	Restart(ctx context.Context) error
	Running() bool
}

// supervise waits until metis serve should end and returns the exit code.
// Meanwhile it restarts the engine on the restart key, in the background so
// signals and UI server errors still count, and reports engine crashes.
func supervise(ctx context.Context, eng restarter, served, died <-chan error, keys <-chan struct{}, out io.Writer) int {
	var restarting chan error // non-nil while a restart runs
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(out, "\nmetis: stopping")
			return exitOK
		case err := <-served:
			fmt.Fprintf(out, "metis: UI server: %v\n", err)
			return exitFailed
		case err := <-died:
			// A restart in progress or done since replaces the engine that
			// died; Restart reports on its own.
			if restarting != nil || eng.Running() {
				continue
			}
			fmt.Fprintf(out, "metis: %s\n", engineError(err))
			if keys == nil {
				// Nobody can restart it from here; let a supervisor do it.
				return exitFailed
			}
			fmt.Fprintln(out, "metis: queries fail until the engine runs again; type r and Enter to restart it")
		case <-keys:
			if restarting != nil {
				fmt.Fprintln(out, "metis: restart already in progress")
				continue
			}
			fmt.Fprintln(out, "metis: restarting the engine; temp tables and SET settings are lost")
			restarting = make(chan error, 1)
			go func(done chan<- error) { done <- eng.Restart(ctx) }(restarting)
		case err := <-restarting:
			restarting = nil
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(out, "metis: restart failed: %s\n", engineError(err))
				}
				continue
			}
			if eng.Running() {
				// A crash report from before the restart is stale now.
				select {
				case <-died:
				default:
				}
			}
			fmt.Fprintln(out, "metis: engine running again")
		}
	}
}

// engineError is the first line of an error from the engine server. The
// rest is the engine's last output, which the terminal already shows.
func engineError(err error) string {
	return strings.TrimSuffix(firstLine(err.Error()), ":")
}

// engineRef lets the UI handler exist before the engine does.
type engineRef struct{ s atomic.Pointer[server.Server] }

func (e *engineRef) Addr() string {
	if s := e.s.Load(); s != nil {
		return s.Addr()
	}
	return ""
}

func (e *engineRef) Token() string {
	if s := e.s.Load(); s != nil {
		return s.Token()
	}
	return ""
}

func (e *engineRef) Running() bool {
	s := e.s.Load()
	return s != nil && s.Running()
}

// maxReadErrors ends the restart key after this many read errors in a row.
const maxReadErrors = 3

// readRestartKey sends on the returned channel each time a line "r" arrives
// on r. It returns nil when r is nil. When r ends or keeps failing, it says
// on out that the key no longer works.
func readRestartKey(r io.Reader, out io.Writer) <-chan struct{} {
	if r == nil {
		return nil
	}
	ch := make(chan struct{}, 1)
	go func() {
		br := bufio.NewReader(r)
		fails := 0
		for {
			line, err := br.ReadString('\n')
			if strings.TrimSpace(line) == "r" {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
			switch {
			case err == nil:
				fails = 0
				continue
			case errors.Is(err, io.EOF), errors.Is(err, syscall.EIO):
				// End of input, or a terminal that hung up.
			case fails+1 < maxReadErrors:
				fails++
				time.Sleep(100 * time.Millisecond)
				continue
			}
			fmt.Fprintf(out, "metis: restart key disabled: %v\n", err)
			return
		}
	}()
	return ch
}

// terminalStdin returns os.Stdin when it is a terminal, else nil: with input
// from a file, a pipe or /dev/null there is nobody to press a key.
func terminalStdin() io.Reader {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return nil
	}
	handleTTYInput()
	return os.Stdin
}

// browserCommand returns the command that opens url in the default browser.
func browserCommand(goos, url string) []string {
	switch goos {
	case "darwin":
		return []string{"open", url}
	case "windows":
		return []string{"rundll32", "url.dll,FileProtocolHandler", url}
	default:
		return []string{"xdg-open", url}
	}
}

// openBrowser opens url in the default browser and returns when the opener
// exits.
func openBrowser(url string) error {
	c := browserCommand(runtime.GOOS, url)
	// Stdout and Stderr stay nil: whatever the opener prints would land in
	// the middle of the banner.
	cmd, _, err := startOutsideJob(c[0], c[1:]...)
	if err != nil {
		return err
	}
	return cmd.Wait()
}
