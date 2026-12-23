package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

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

const serveUsage = `Usage: metis [serve] [flags]

Serves the Duck-UI on 127.0.0.1 with one DuckDB engine behind it and opens
the browser. The UI opens only with the printed link, whose token is new on
every start. CTRL+C stops both. The engine starts on an in-memory database
unless -db names a file. It runs sources.sql (or sources.<env>.sql) first,
when there is one, then each -sql file in order, again on every restart.
Each -sql-after file runs once the engine's API is up, before the UI may
use it: a place to lock file access (see the README).
Without -db nothing is written to the workspace; DuckDB spills to a folder
under the OS temp folder (TMPDIR, or TEMP on Windows, moves it).
`

// stringList is a flag that may be given more than once.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ", ") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
}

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
	db := fs.String("db", "", "open database `file` (relative to the current folder; created when missing) instead of an in-memory database")
	maxRows := fs.Int64("max-rows", uiserver.DefaultMaxRows, "most rows a UI query may return; 0 = no limit")
	maxMem := fs.String("max-memory", "", "restart the engine when it uses more than `size` of memory, e.g. 8GB or 512MB (default 80% of the RAM; 0 = never)")
	var sqlFiles stringList
	fs.Var(&sqlFiles, "sql", "run `file` after the sources file, at every start (relative to the current folder; repeatable, in order)")
	var sqlAfterFiles stringList
	fs.Var(&sqlAfterFiles, "sql-after", "run `file` after the engine's API started, before the UI uses it, at every start (relative to the current folder; repeatable, in order)")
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
	if *maxRows < 0 || *maxRows > uiserver.MaxMaxRows {
		fmt.Fprintf(stderr, "metis: bad -max-rows %d, want a row count up to %d or 0 for no limit\n", *maxRows, uiserver.MaxMaxRows)
		return exitUsage
	}
	if *maxRows == 0 {
		*maxRows = -1 // uiserver: negative = no limit
	}
	memLimit, err := maxMemory(*maxMem, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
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
	if err := checkDatabaseFlag(*db); err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return workspaceExit(err)
	}
	for _, f := range sqlFiles {
		if err := checkSQLFlag("-sql", f); err != nil {
			fmt.Fprintf(stderr, "metis: %v\n", err)
			return workspaceExit(err)
		}
	}
	for _, f := range sqlAfterFiles {
		if err := checkSQLFlag("-sql-after", f); err != nil {
			fmt.Fprintf(stderr, "metis: %v\n", err)
			return workspaceExit(err)
		}
	}
	// Read once: a changed secret needs a new metis serve.
	secretEnv, hide, code := engineSecrets(ws.Root, stderr)
	if code != exitOK {
		return code
	}
	if *db == "" {
		if p, ok := oldDatabase(ws.Root); ok {
			fmt.Fprintf(stderr, "metis: found %s, not opened; use -db %s\n", p, p)
		}
	}
	// A new UI key and link token on every start: a tab opened before needs
	// the new link.
	ref := &engineRef{}
	h, err := uiserver.New(uiFS(), ref, uiserver.Options{Log: stderr, MaxRows: *maxRows})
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
	eng, err := locateEngine(ws)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	eng.Env = secretEnv
	warnToolFolder(ws.Root, eng.Home, stderr)

	died := make(chan error, 1)
	// Warnings come again each time an engine crosses 60% anew, and losing
	// one costs a line of text; MemoryOver goes its own way (sendOver).
	memory := make(chan server.MemoryEvent, 8)
	memoryOver := make(chan server.MemoryEvent, 1)
	engineLog := lineout.NewPrefixer(errw, "duckdb: ")
	defer engineLog.Flush()
	if sources != "" {
		fmt.Fprintf(stdout, "starting duckdb with %s\n", sources)
	} else {
		fmt.Fprintln(stdout, "starting duckdb")
	}
	srv, err := server.Start(ctx, eng, ws, server.Options{
		Env:         *env,
		Database:    *db,
		SQL:         sqlFiles,
		SQLAfter:    sqlAfterFiles,
		Log:         engineLog,
		Hide:        hide,
		StopTimeout: engineStopTimeout,
		OnExit: func(err error) {
			select {
			case died <- err:
			default:
			}
		},
		MaxMemory:   memLimit,
		MemoryLimit: duckDBMemoryLimit(memLimit),
		OnMemory: func(ev server.MemoryEvent) {
			if ev.Kind == server.MemoryOver {
				sendOver(memoryOver, ev)
				return
			}
			select {
			case memory <- ev:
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
		if errors.Is(err, server.ErrOverMemory) {
			fmt.Fprintln(errw, memoryAdvice)
		}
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

	link := h.Link(ln.Addr().String())
	keys := readRestartKey(terminalStdin(), errw)
	fmt.Fprintf(stdout, "\n%s\n", banner(ws.Root, sources, *db, sqlFiles, sqlAfterFiles, srv.TempDir(), memoryBanner(memLimit), link))
	fmt.Fprintln(stdout, "Press CTRL+C to stop.")
	if keys != nil {
		fmt.Fprintln(stdout, "Type r and Enter to restart the engine, which cancels a running query.")
	}
	if !*noOpen {
		go openBrowserOrAdvise(link, errw)
	}

	code = supervise(ctx, srv, served, died, keys, memoryAlerts{events: memory, over: memoryOver, running: h.RunningQueries}, errw)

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

// banner is what serve prints once the UI is up, one "name  value" line
// each. The ui line is what scripts look for (scripts/lib/serve.mjs).
func banner(root, sources, db string, sql, sqlAfter []string, tmp, memory, link string) string {
	if sources == "" {
		sources = "none"
	}
	if db == "" {
		db = "in memory"
	} else if abs, err := filepath.Abs(db); err == nil {
		db = abs
	}
	var b strings.Builder
	row := func(k, v string) { fmt.Fprintf(&b, "%-10s %s\n", k, v) }
	row("workspace", root)
	row("sources", sources)
	for _, f := range sql {
		row("sql", f)
	}
	for _, f := range sqlAfter {
		row("sql-after", f)
	}
	row("database", db)
	row("temp", tmp)
	row("memory", memory)
	row("ui", link)
	return b.String()
}

// oldDatabase returns the metis.duckdb in the workspace, which serve opened
// by default before -db, as a -db argument that works from the current
// folder: relative to it when the workspace is at or below it, else
// absolute, quoted for the shell when needed.
func oldDatabase(root string) (string, bool) {
	p := filepath.Join(root, server.Database)
	if fi, err := os.Stat(p); err != nil || fi.IsDir() {
		return "", false
	}
	if wd, err := os.Getwd(); err == nil {
		if rel, err := filepath.Rel(wd, p); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			p = rel
		}
	}
	return shellQuote(p, runtime.GOOS), true
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./\\:@+=,-]+$`)

// shellQuote quotes p for the shell of goos when it has characters the
// shell would split or expand: double quotes for cmd and PowerShell (a
// Windows path cannot contain one), single quotes elsewhere.
func shellQuote(p, goos string) string {
	switch {
	case shellSafe.MatchString(p):
		return p
	case goos == "windows":
		return `"` + p + `"`
	default:
		return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
}

// checkDatabaseFlag checks -db before anything starts: DuckDB creates a
// missing file, but not its folder.
func checkDatabaseFlag(db string) error {
	if db == "" {
		return nil
	}
	// ATTACH takes the path as a SQL string, so a quote is fine; a line
	// break would still end the line of stdin.
	if strings.ContainsAny(db, "\r\n") {
		return fmt.Errorf("-db %q: the path must not contain a line break", db)
	}
	dir := filepath.Dir(db)
	fi, err := os.Stat(dir)
	switch {
	case err == nil && !fi.IsDir():
		return fmt.Errorf("-db %s: %s is not a folder", db, dir)
	case err != nil && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)):
		// Windows reports a file in the path as a missing path: name the
		// file when there is one.
		if f := fileInPath(dir); f != "" {
			return fmt.Errorf("-db %s: %s is not a folder", db, f)
		}
		return fmt.Errorf("-db %s: folder %s does not exist", db, dir)
	case err != nil:
		return fmt.Errorf("-db %s: %w", db, err) // permission or I/O error: keep the real cause
	}
	fi, err = os.Stat(db)
	switch {
	case err == nil && fi.IsDir():
		return fmt.Errorf("-db %s is a folder, want a database file", db)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("-db %s: %w", db, err)
	}
	return nil
}

// fileInPath returns the nearest of dir and its parents that exists as a
// file, or "".
func fileInPath(dir string) string {
	for p := dir; ; {
		if fi, err := os.Stat(p); err == nil {
			if fi.IsDir() {
				return ""
			}
			return p
		}
		parent := filepath.Dir(p)
		if parent == p {
			return ""
		}
		p = parent
	}
}

// checkSQLFlag checks that the file f of flag (-sql or -sql-after) exists
// and that the engine's stdin can carry its path: the CLI's .read takes it
// quoted, with no escape for a quote, and a line break would end the line.
func checkSQLFlag(flag, f string) error {
	if strings.ContainsAny(f, "'\r\n") {
		return fmt.Errorf("%s %q: the path must not contain a quote or a line break", flag, f)
	}
	fi, err := os.Stat(f)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("%s %s not found", flag, f)
	case err != nil:
		return err // permission or I/O error: keep the real cause
	case fi.IsDir():
		return fmt.Errorf("%s %s is a folder, want a SQL file", flag, f)
	}
	return nil
}

// warnToolFolder warns when the workspace is the tool folder, as with a
// double click on metis.exe: files metis serve or run leave there are lost
// when the tool folder is replaced by a new version.
func warnToolFolder(root, home string, stderr io.Writer) {
	a, err := os.Stat(root)
	if err != nil {
		return
	}
	b, err := os.Stat(home)
	if err != nil || !os.SameFile(a, b) {
		return
	}
	fmt.Fprintf(stderr, "metis: warning: %s is the metis tool folder; files written here are lost when metis is replaced. Run metis from a folder of your own, or use -w.\n", root)
}

// restarter is the part of server.Server that supervise needs.
type restarter interface {
	Restart(ctx context.Context) error
	Halt()
	Running() bool
	PID() int
}

// memoryAlerts is what supervise needs for the memory watchdog. Nil
// channels mean no watchdog.
type memoryAlerts struct {
	// events carries warnings and unreadable reports; one may be dropped.
	events <-chan server.MemoryEvent
	// over carries MemoryOver, which the watchdog sends once per engine
	// process and so must not be dropped (see sendOver).
	over <-chan server.MemoryEvent
	// running returns the queries the UI is running, to name them.
	running func() []string
	// now is the clock for memoryRestartWindow; nil = time.Now.
	now func() time.Time
}

// After memoryRestartLimit restarts for memory within memoryRestartWindow,
// metis stops the engine instead of restarting it again: whatever fills it
// (its startup data, or a query a closed browser tab left running) would
// most likely do it again.
const (
	memoryRestartLimit  = 3
	memoryRestartWindow = 2 * time.Minute
)

// sendOver puts ev into ch, a channel with one slot, replacing an event
// still waiting there: the watchdog is the only sender, so this never
// blocks, and the newest engine's event is the one that counts.
func sendOver(ch chan server.MemoryEvent, ev server.MemoryEvent) {
	for {
		select {
		case ch <- ev:
			return
		default:
		}
		select {
		case <-ch:
		default:
		}
	}
}

// supervisor is the state of supervise.
type supervisor struct {
	ctx  context.Context
	eng  restarter
	keys <-chan struct{}
	mem  memoryAlerts
	out  io.Writer

	restarting chan error // non-nil while a restart runs
	// memoryRestarts are the times of the recent restarts for memory; r
	// clears them.
	memoryRestarts []time.Time
	// pendingOver is a MemoryOver that came during a restart: about the
	// old engine, or about the new one if it was ready before the restart
	// was reported done. Decided when it is.
	pendingOver *server.MemoryEvent
}

// supervise waits until metis serve should end and returns the exit code.
// Meanwhile it restarts the engine on the restart key or when it uses too
// much memory, in the background so signals and UI server errors still
// count, and reports engine crashes.
func supervise(ctx context.Context, eng restarter, served, died <-chan error, keys <-chan struct{}, mem memoryAlerts, out io.Writer) int {
	if mem.now == nil {
		mem.now = time.Now
	}
	s := &supervisor{ctx: ctx, eng: eng, keys: keys, mem: mem, out: out}
	for {
		code := -1
		select {
		case <-ctx.Done():
			fmt.Fprintln(out, "\nmetis: stopping")
			return exitOK
		case err := <-served:
			fmt.Fprintf(out, "metis: UI server: %v\n", err)
			return exitFailed
		case err := <-died:
			code = s.died(err)
		case <-keys:
			if s.restarting != nil {
				fmt.Fprintln(out, "metis: restart already in progress")
				continue
			}
			fmt.Fprintln(out, "metis: restarting the engine; temp tables and SET settings are lost")
			s.memoryRestarts = nil
			s.restart()
		case ev := <-mem.events:
			reportMemory(out, ev, nil)
		case ev := <-mem.over:
			if s.restarting != nil {
				s.pendingOver = &ev
				continue
			}
			code = s.overLimit(ev)
		case err := <-s.restarting:
			code = s.restarted(err, died)
		}
		if code >= 0 {
			return code
		}
	}
}

func (s *supervisor) restart() {
	s.restarting = make(chan error, 1)
	go func(done chan<- error) { done <- s.eng.Restart(s.ctx) }(s.restarting)
}

// died handles a crash report; it returns an exit code, or -1 to go on.
func (s *supervisor) died(err error) int {
	// A restart in progress or done since replaces the engine that died;
	// Restart reports on its own.
	if s.restarting != nil || s.eng.Running() {
		return -1
	}
	fmt.Fprintf(s.out, "metis: %s\n", engineError(err))
	if s.keys == nil {
		// Nobody can restart it from here; let a supervisor do it.
		return exitFailed
	}
	fmt.Fprintln(s.out, "metis: queries fail until the engine runs again; type r and Enter to restart it")
	return -1
}

// overLimit restarts the engine ev is about, or stops it after too many
// restarts for memory (see memoryRestartLimit). It returns an exit code,
// or -1.
func (s *supervisor) overLimit(ev server.MemoryEvent) int {
	// The watchdog reports once per engine process: an event about an
	// engine that is gone must not restart its successor.
	if ev.PID != s.eng.PID() {
		return -1
	}
	var running []string
	if s.mem.running != nil {
		running = s.mem.running()
	}
	now := s.mem.now()
	s.memoryRestarts = slices.DeleteFunc(s.memoryRestarts, func(t time.Time) bool {
		return now.Sub(t) >= memoryRestartWindow
	})
	if len(s.memoryRestarts) < memoryRestartLimit {
		reportMemory(s.out, ev, running)
		s.memoryRestarts = append(s.memoryRestarts, now)
		s.restart()
		return -1
	}
	// Not left running: the watchdog reports an engine only once, so one
	// over the limit would go on growing unwatched.
	s.eng.Halt()
	fmt.Fprintf(s.out, "metis: DuckDB uses %s of memory, more than the -max-memory limit of %s; stopped it, as it was restarted %d times in %s for going over -max-memory\n",
		sizeText(ev.Used), sizeText(ev.Limit), len(s.memoryRestarts), memoryRestartWindow)
	for _, q := range running {
		fmt.Fprintf(s.out, "metis: running query: %s\n", q)
	}
	return s.engineStopped()
}

// memoryAdvice is what to do when the engine keeps going over the limit.
const memoryAdvice = "metis: raise -max-memory, keep big tables on disk with -db, or check memory_limit in sources.sql"

// engineStopped tells what to do once metis stopped restarting the engine
// for memory. It returns exitFailed without a terminal, or -1 to wait for
// r.
func (s *supervisor) engineStopped() int {
	fmt.Fprintln(s.out, memoryAdvice)
	if s.keys == nil {
		return exitFailed
	}
	fmt.Fprintln(s.out, "metis: queries fail until the engine runs again; type r and Enter to start it")
	return -1
}

// restarted handles the end of a restart; it returns an exit code, or -1.
func (s *supervisor) restarted(err error, died <-chan error) int {
	s.restarting = nil
	over := s.pendingOver
	s.pendingOver = nil
	if err != nil {
		if s.ctx.Err() != nil {
			return -1 // stopping; the ctx case ends the loop
		}
		fmt.Fprintf(s.out, "metis: restart failed: %s\n", engineError(err))
		if errors.Is(err, server.ErrOverMemory) {
			// The start itself went over: restarting again would too.
			fmt.Fprintln(s.out, "metis: the data loaded at start (sources.sql, -sql, -sql-after) needs more memory than -max-memory allows")
			return s.engineStopped()
		}
		if s.keys == nil {
			// A watchdog restart failed with nobody to type r: exit, as
			// for a crash, so a supervisor can step in.
			return exitFailed
		}
		return -1
	}
	if s.eng.Running() {
		// A crash report from before the restart is stale now.
		select {
		case <-died: //nolint:errcheck // stale crash report, dropped on purpose
		default:
		}
	}
	fmt.Fprintln(s.out, "metis: engine running again")
	if over != nil {
		return s.overLimit(*over)
	}
	return -1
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
	stdinTaken.Store(true)
	return os.Stdin
}

// stdinTaken is set once the restart key reads stdin; a pause before exit
// must not compete with it for the next line.
var stdinTaken atomic.Bool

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

// openBrowserOrAdvise opens link in the default browser. When that fails it
// says so on out without the link: stderr may go to a log file, and whoever
// reads the token there can use the UI. The errors of os/exec name the
// opener, never its arguments.
func openBrowserOrAdvise(link string, out io.Writer) {
	if err := openBrowser(link); err != nil {
		fmt.Fprintf(out, "metis: could not open a browser (%v); open the link in the \"ui\" line yourself\n", err)
	}
}

// openBrowser opens url in the default browser and returns when the opener
// exits. The url is an argument of the opener, and on Linux often of the
// browser too, so other users of the machine may read it in the process list.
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
