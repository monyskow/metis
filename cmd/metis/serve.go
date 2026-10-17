package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/server"
	"github.com/monyskow/metis/internal/ui"
	"github.com/monyskow/metis/internal/uiserver"
	"github.com/monyskow/metis/internal/workspace"
)

// uiFS returns the Duck-UI bundle; tests replace it.
var uiFS = ui.FS

// shutdownTimeout bounds the graceful stop of the UI server: requests still
// running after it, such as a long query, are cut.
const shutdownTimeout = 3 * time.Second

const serveUsage = `Usage: metis serve [flags]

Serves the Duck-UI on 127.0.0.1 with one DuckDB engine behind it and opens
the browser. CTRL+C stops both.
`

// cmdServe runs the engine and the UI until ctx ends. It binds loopback
// only; on a server, reach it through an SSH tunnel.
func cmdServe(ctx context.Context, args []string, stdout, stderr io.Writer) int {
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
		return exitUsage
	}
	sources, err := ws.SourcesFile(*env)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}
	key, err := uiserver.LoadOrCreateKey(filepath.Join(ws.Root, uiserver.KeyFile))
	if err != nil {
		fmt.Fprintf(stderr, "metis: UI key: %v\n", err)
		return exitFailed
	}
	ref := &engineRef{}
	h, err := uiserver.New(uiFS(), ref, uiserver.Options{Key: key, Log: stderr})
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}
	// Listen before the engine starts, which can take long: a busy port
	// fails at once and the port is ours while sources.sql runs.
	ln, err := net.Listen("tcp", net.JoinHostPort(server.Host, strconv.Itoa(*port)))
	if err != nil {
		fmt.Fprintf(stderr, "metis: UI port: %v\n", err)
		if *port != 0 {
			fmt.Fprintln(stderr, "metis: pick another -port, or leave it out for a free one")
		}
		return exitUsage
	}
	defer func() { _ = ln.Close() }()
	eng, err := engine.Locate()
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}

	died := make(chan error, 1)
	fmt.Fprintf(stdout, "starting duckdb with %s\n", filepath.Base(sources))
	srv, err := server.Start(ctx, eng, ws, server.Options{
		Env: *env,
		Log: &prefixWriter{w: stderr, prefix: "duckdb: "},
		OnExit: func(err error) {
			select {
			case died <- err:
			default:
			}
		},
	})
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintln(stderr, "metis: cancelled")
			return exitCancelled
		}
		fmt.Fprintf(stderr, "metis: %s\n", engineError(err))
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
	restart := readRestartKey(terminalStdin())
	fmt.Fprintf(stdout, "\nworkspace  %s\nsources    %s\nui         %s\n\n", ws.Root, sources, url)
	fmt.Fprintln(stdout, "Press CTRL+C to stop.")
	if restart != nil {
		fmt.Fprintln(stdout, "Type r and Enter to restart the engine, which cancels a running query.")
	}
	if !*noOpen {
		go func() {
			if err := openBrowser(url); err != nil {
				fmt.Fprintf(stderr, "metis: could not open a browser (%v); open %s yourself\n", err, url)
			}
		}()
	}

	code := exitOK
loop:
	for {
		select {
		case <-ctx.Done():
			fmt.Fprintln(stderr, "\nmetis: stopping")
			break loop
		case err := <-served:
			fmt.Fprintf(stderr, "metis: UI server: %v\n", err)
			code = exitFailed
			break loop
		case err := <-died:
			fmt.Fprintf(stderr, "metis: %s\n", engineError(err))
			if restart == nil {
				// Nobody can restart it from here; let a supervisor do it.
				code = exitFailed
				break loop
			}
			fmt.Fprintln(stderr, "metis: queries fail until the engine runs again; type r and Enter to restart it")
		case <-restart:
			fmt.Fprintln(stderr, "metis: restarting the engine; temp tables and SET settings are lost")
			if err := srv.Restart(ctx); err != nil {
				fmt.Fprintf(stderr, "metis: restart failed: %s\n", engineError(err))
				continue
			}
			fmt.Fprintln(stderr, "metis: engine running again")
		}
	}

	sctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		_ = hs.Close()
	}
	srv.Stop()
	return code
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

// readRestartKey sends on the returned channel each time a line "r" arrives
// on r. It returns nil when r is nil.
func readRestartKey(r io.Reader) <-chan struct{} {
	if r == nil {
		return nil
	}
	ch := make(chan struct{}, 1)
	go func() {
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadString('\n')
			if strings.TrimSpace(line) == "r" {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
			switch {
			case errors.Is(err, io.EOF):
				return
			case err != nil:
				// A background job reading the terminal gets EIO (SIGTTIN is
				// ignored); try again in case it comes to the foreground.
				time.Sleep(time.Second)
			}
		}
	}()
	return ch
}

// terminalStdin returns os.Stdin when it is a terminal, else nil: with input
// from a file, a pipe or /dev/null there is nobody to press a key.
func terminalStdin() io.Reader {
	if !isTerminal(os.Stdin) {
		return nil
	}
	ignoreTTYInput()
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
	cmd := exec.Command(c[0], c[1:]...)
	// Whatever the opener prints would land in the middle of the banner.
	cmd.Stdout, cmd.Stderr = nil, nil
	return cmd.Run()
}

// prefixWriter prefixes every line written to w. Writes from several
// goroutines must be serialized by the caller; the engine's log is.
type prefixWriter struct {
	w      io.Writer
	prefix string
	mid    bool // inside a line
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	n := len(b)
	var out []byte
	for len(b) > 0 {
		if !p.mid {
			out = append(out, p.prefix...)
		}
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			out = append(out, b...)
			p.mid = true
			break
		}
		out = append(out, b[:i+1]...)
		b = b[i+1:]
		p.mid = false
	}
	if _, err := p.w.Write(out); err != nil {
		return 0, err
	}
	return n, nil
}
