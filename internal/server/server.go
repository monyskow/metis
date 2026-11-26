// Package server runs the DuckDB engine behind the httpserver extension for
// metis serve: one long-lived duckdb process on a loopback port, guarded by a
// random per-session token, started, supervised and restarted on demand.
package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/monyskow/metis/internal/engine"
	"github.com/monyskow/metis/internal/redact"
	"github.com/monyskow/metis/internal/workspace"
)

// Engine is the part of engine.Engine the server needs.
type Engine interface {
	Command(ctx context.Context, dir string, args ...string) *exec.Cmd
	Preamble(tempDir string) string
	Repositories() (flag, sql string)
}

// Database is the file the engine opens in the workspace root.
const Database = "metis.duckdb"

// DatabaseName is the name Database is attached under, which
// current_database() returns and which qualifies its objects (metis.main.x).
const DatabaseName = "metis"

// bootDBName is the in-memory database the engine stands on while it swaps
// the boot file for Database. See input.
const bootDBName = "metis_boot"

// Host is the only address the API binds to.
const Host = "127.0.0.1"

// APIKeyHeader carries the token on every API request.
const APIKeyHeader = "X-API-Key"

// Defaults for Options.
const (
	DefaultStartTimeout = 2 * time.Minute // sources.sql may ATTACH slow remote databases
	DefaultStopTimeout  = 5 * time.Second
)

// ErrStopped is returned by Restart after Stop.
var ErrStopped = errors.New("engine server stopped")

// Options configure the engine server.
type Options struct {
	Env          string        // picks sources.<env>.sql
	Port         int           // API port; 0 = a free loopback port
	Token        string        // API key, [A-Za-z0-9_-]; "" = a random one
	StartTimeout time.Duration // until the API answers; 0 = DefaultStartTimeout
	StopTimeout  time.Duration // graceful stop before kill; 0 = DefaultStopTimeout
	Log          io.Writer     // engine stdout and stderr; nil = discarded

	// OnExit is called, from its own goroutine, when a running engine exits
	// without Stop or Restart asking for it. err describes the exit and
	// holds the end of the engine's stderr. Restart starts it again.
	OnExit func(err error)
}

// Server is a supervised duckdb process serving the httpserver API.
type Server struct {
	eng     Engine
	root    string
	sources string
	opt     Options
	token   string
	client  *http.Client

	port atomic.Int32
	cur  atomic.Pointer[process] // the running engine, nil when down; read without mu

	life       context.Context // cancelled by Stop; aborts a pending start
	cancelLife context.CancelFunc

	mu      sync.Mutex // serializes Restart and Stop
	stopped bool
}

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Start launches the engine in the workspace and waits until the API answers
// with the token. A failure in sources.sql comes back as an error naming the
// file and carrying DuckDB's message. ctx bounds only the start; the engine
// lives until Stop.
func Start(ctx context.Context, eng Engine, ws *workspace.Workspace, opt Options) (*Server, error) {
	if opt.StartTimeout <= 0 {
		opt.StartTimeout = DefaultStartTimeout
	}
	if opt.StopTimeout <= 0 {
		opt.StopTimeout = DefaultStopTimeout
	}
	if opt.Log == nil {
		opt.Log = io.Discard
	}
	sources, err := ws.SourcesFile(opt.Env)
	if err != nil {
		return nil, err
	}
	token := opt.Token
	if token == "" {
		if token, err = NewToken(); err != nil {
			return nil, err
		}
	}
	// The token goes into the engine's stdin and into an HTTP header.
	if !tokenRE.MatchString(token) {
		return nil, errors.New("token must use only letters, digits, '-' and '_'")
	}
	if err := os.MkdirAll(filepath.Join(ws.Root, workspace.TempDir), 0o755); err != nil {
		return nil, err
	}
	removeStaleBootDirs(filepath.Join(ws.Root, workspace.TempDir), time.Now())

	s := &Server{
		eng:     eng,
		root:    ws.Root,
		sources: sources,
		opt:     opt,
		token:   token,
		client:  &http.Client{Transport: NewTransport()},
	}
	s.life, s.cancelLife = context.WithCancel(context.Background())
	s.mu.Lock()
	err = s.launchLocked(ctx, opt.Port)
	s.mu.Unlock()
	if err != nil {
		s.cancelLife()
		return nil, err
	}
	return s, nil
}

// DialTimeout bounds connecting to the API. The engine is on loopback, so a
// slow connect means it is gone or hung.
const DialTimeout = 5 * time.Second

// NewTransport returns the HTTP transport for clients of the API. Proxy is
// nil: the API is on loopback and must never go through a proxy. No
// keep-alive: httpserver serves one connection at a time and keeps idle ones
// for 5 s, so a pooled idle connection would stall every other client.
// There is no response timeout: long queries are legitimate.
func NewTransport() *http.Transport {
	return &http.Transport{
		Proxy:             nil,
		DialContext:       (&net.Dialer{Timeout: DialTimeout}).DialContext,
		DisableKeepAlives: true,
	}
}

// Token returns the API key the engine requires in the X-API-Key header.
func (s *Server) Token() string { return s.token }

// Port returns the API port. Restart keeps it, except when the port was
// picked automatically and is no longer free: then it moves. Clients such as
// the /api proxy must read Port, Addr or URL per request, not once.
func (s *Server) Port() int { return int(s.port.Load()) }

// Addr returns host:port of the API.
func (s *Server) Addr() string { return net.JoinHostPort(Host, strconv.Itoa(s.Port())) }

// URL returns the API base URL, for example http://127.0.0.1:41234.
func (s *Server) URL() string { return "http://" + s.Addr() }

// Running reports whether an engine process is up. It does not wait for a
// restart in progress (that reports false).
func (s *Server) Running() bool {
	p := s.cur.Load()
	return p != nil && !p.exited()
}

// Restart kills the engine, without waiting for a running query, and starts
// it again with the same token and, if possible, the same port. sources.sql
// runs again; session state (SET, temp tables) is lost. It also brings back
// an engine that exited or failed to restart before.
func (s *Server) Restart(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return ErrStopped
	}
	if p := s.cur.Swap(nil); p != nil {
		p.kill()
	}
	err := s.launchLocked(ctx, s.Port())
	if errors.Is(err, errBind) && s.opt.Port == 0 {
		// The old port was ours to pick; someone took it meanwhile.
		err = s.launchLocked(ctx, 0)
	}
	return err
}

// Stop ends the engine: it closes stdin so DuckDB exits on its own, and kills
// it after StopTimeout, for example when a query is still running. It also
// aborts a start or restart in progress. Calling it again is a no-op.
func (s *Server) Stop() {
	s.cancelLife()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if p := s.cur.Swap(nil); p != nil {
		p.stop(s.opt.StopTimeout)
	}
}

// bindAttempts covers two cases: a free port taken by someone else between
// our probe and DuckDB's bind, and a fixed port still held by the engine we
// just killed.
const bindAttempts = 5

// launchLocked starts the engine on port, or on a free port when port is 0.
func (s *Server) launchLocked(ctx context.Context, port int) error {
	ctx, cancel := context.WithTimeoutCause(ctx, s.opt.StartTimeout, errStartTimeout)
	defer cancel()
	defer context.AfterFunc(s.life, cancel)()

	fixed := port != 0
	for attempt := 1; ; attempt++ {
		p := port
		if !fixed {
			var err error
			if p, err = FreePort(); err != nil {
				return err
			}
		}
		s.port.Store(int32(p))
		proc, err := s.startProcess(ctx, p)
		if err == nil {
			s.cur.Store(proc)
			return nil
		}
		if !errors.Is(err, errBind) {
			return err
		}
		err = fmt.Errorf("%w: %s:%d", err, Host, p)
		if attempt == bindAttempts {
			return err
		}
		if fixed {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
}

// Markers printed between the steps of the engine's stdin, so a failed start
// can be pinned to the step that broke.
const (
	markerPreamble = "metis: preamble done"
	markerLoaded   = "metis: httpserver loaded"
	markerLocked   = "metis: repositories forbidden"
	markerBoot     = "metis: boot database detached"
	markerOpened   = "metis: database opened"
	markerDatabase = "metis: database attached"
	markerSources  = "metis: sources done"
)

var markers = []string{markerPreamble, markerLoaded, markerLocked, markerBoot, markerOpened, markerDatabase, markerSources}

var (
	errBind         = errors.New("API port is taken")
	errStartTimeout = errors.New("start timeout")
)

// tokenVar holds the token for the httpserve_start call only.
const tokenVar = "metis_api_key"

// input is the engine's stdin. The token travels here, not on the command
// line, so other users cannot read it from the process list. It goes in
// through a variable, so DuckDB never prints it: not in an error that quotes
// the httpserve_start statement, and not in the result header, which goes to
// Options.Log. httpserver keeps its own copy, so the variable is reset at
// once.
//
// The engine runs with -unsigned (see engine.Repositories), so the order
// matters:
//
//  1. engine.Repositories points extension_repository_directory at the tool
//     folder and turns unsigned extensions off again, before anything loads.
//  2. The preamble.
//  3. LOAD httpserver FROM query_farm, which reads the trust file there.
//  4. allow_extension_repositories = 'forbidden', which DuckDB does not let
//     go back. Without it, SQL from sources.sql or the API could still run
//     CREATE EXTENSION REPOSITORY with a key of its own, which writes a
//     trust file and makes extensions signed with that key loadable.
//  5. Database, sources.sql, httpserve_start.
//
// sources.sql runs between redact markers: DuckDB errors that quote it are
// hidden from every output (see startProcess).
//
// Database is attached only after the preamble: opening it is enough to make
// DuckDB load extensions (a SQLite file loads sqlite_scanner), and before
// the preamble that would come from ~/.duckdb or the network (#65), and
// before step 1 even unsigned. It must still be the default database of
// every connection, not only of the CLI one: httpserver runs each request on
// a new connection, and USE is per connection. DuckDB has no SQL to set the
// instance's default database. On 1.5, new connections get the startup
// database's name, even after it is detached; 2.0.1 moves the default to the
// oldest database left on DETACH, which is Database here (both checked by
// TestRealDatabaseIsDefault). So the engine starts on an empty boot file
// named "metis" (see startProcess), steps onto an in-memory database,
// detaches the boot file, and attaches Database under the same name.
func (s *Server) input(port int) string {
	_, first := s.eng.Repositories()
	return first +
		s.eng.Preamble(filepath.Join(s.root, workspace.TempDir)) +
		".print " + markerPreamble + "\n" +
		engine.Load("httpserver") + "\n" +
		".print " + markerLoaded + "\n" +
		"SET allow_extension_repositories = 'forbidden';\n" +
		".print " + markerLocked + "\n" +
		"ATTACH ':memory:' AS " + bootDBName + ";\n" +
		"USE " + bootDBName + ";\n" +
		"DETACH " + DatabaseName + ";\n" +
		".print " + markerBoot + "\n" +
		"ATTACH " + engine.Quote(Database) + " AS " + DatabaseName + ";\n" +
		".print " + markerOpened + "\n" +
		"USE " + DatabaseName + ";\n" +
		"DETACH " + bootDBName + ";\n" +
		".print " + markerDatabase + "\n" +
		redact.Wrap(s.sources, ".read "+engine.Quote(s.sources)+"\n") +
		".print " + markerSources + "\n" +
		"SET VARIABLE " + tokenVar + " = " + engine.Quote(s.token) + ";\n" +
		fmt.Sprintf("SELECT httpserve_start(%s, %d, getvariable('%s')) AS httpserver;\n", engine.Quote(Host), port, tokenVar) +
		"RESET VARIABLE " + tokenVar + ";\n"
}

// killWait bounds how long kill waits for Wait after the kill signal. Wait
// itself is bounded by the command's WaitDelay once the process is gone.
const killWait = 10 * time.Second

func (s *Server) startProcess(ctx context.Context, port int) (*process, error) {
	// The boot file (see input) gets a fresh folder per engine: DuckDB
	// creates the file, so opening it loads nothing, and a second serve on
	// the workspace gets its own and fails on Database instead. The engine
	// detaches it right after the preamble; the folder is removed when the
	// engine has exited.
	tmp := filepath.Join(s.root, workspace.TempDir)
	if err := os.MkdirAll(tmp, 0o755); err != nil { // tmp/ may be gone since Start
		return nil, err
	}
	boot, err := os.MkdirTemp(tmp, bootDirPrefix)
	if err != nil {
		return nil, fmt.Errorf("create the engine's boot folder: %w", err)
	}
	// The engine outlives ctx, which covers only the start. Its own context
	// is cancelled by kill, which also arms the command's WaitDelay.
	pctx, pcancel := context.WithCancel(context.Background())
	// Relative to the workspace, the engine's working folder, like the old
	// "metis.duckdb" argument: no long or non-ANSI absolute path on the
	// command line on Windows.
	flag, _ := s.eng.Repositories()
	cmd := s.eng.Command(pctx, s.root, flag, filepath.Join(workspace.TempDir, filepath.Base(boot), DatabaseName))
	cmd.Env = withoutForeground(cmd.Env)
	if cmd.WaitDelay == 0 {
		// A grandchild holding stdout (".shell cmd &" in sources.sql, or
		// ".shell start /b cmd" on Windows) must not keep Wait from
		// returning. On unix it outlives the engine; on Windows it dies
		// with metis, through metis's job object (cmd/metis).
		cmd.WaitDelay = 5 * time.Second
	}
	p := &process{
		cmd:    cmd,
		cancel: pcancel,
		done:   make(chan struct{}),
		stdout: &tail{},
		stderr: &tail{},
		steps:  &stepWriter{},
	}
	out := &lockedWriter{w: s.opt.Log}
	// Everything the engine prints passes the redact writers first, so the
	// text of sources.sql reaches neither Log nor the tails exitError
	// quotes. sources.sql is read again on every start, as it may have
	// changed since the last one.
	hide := redact.New(redact.File{Label: s.sources, Path: filepath.Join(s.root, s.sources)})
	hideOut := hide.Writer(io.MultiWriter(p.stdout, p.steps, out))
	hideErr := hide.Writer(io.MultiWriter(p.stderr, out))
	cmd.Stdout, cmd.Stderr = hideOut, hideErr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		pcancel()
		_ = os.RemoveAll(boot)
		return nil, err
	}
	p.stdin = stdin
	if err := cmd.Start(); err != nil {
		pcancel()
		_ = os.RemoveAll(boot)
		return nil, fmt.Errorf("start duckdb: %w", err)
	}
	go func() {
		err := cmd.Wait()
		// Wait is done copying the output; a last line without a newline
		// is still in the writers.
		hideOut.Flush()
		hideErr.Flush()
		// Before done, so that a clean Stop or Restart leaves no folder. A
		// failure (Windows: a scanner holding the file) leaves it to
		// removeStaleBootDirs.
		_ = os.RemoveAll(boot)
		p.mu.Lock()
		p.err = err
		close(p.done)
		report := p.ready && !p.expected
		p.mu.Unlock()
		pcancel()
		if report && s.opt.OnExit != nil {
			s.opt.OnExit(p.exitError("engine exited"))
		}
	}()

	// stdin stays open after this: closing it ends the duckdb CLI. A write
	// error means the process already died; the wait below reports why.
	_, _ = io.WriteString(stdin, s.input(port))

	if err := s.waitReady(ctx, p, port); err != nil {
		p.kill()
		return nil, err
	}
	// Decided under p.mu together with the Wait goroutine: either the engine
	// is still alive and a later exit goes to OnExit, or it already died and
	// the start fails.
	p.mu.Lock()
	if p.exited() {
		p.mu.Unlock()
		return nil, s.startError(p)
	}
	p.ready = true
	p.mu.Unlock()
	return p, nil
}

// waitReady polls the API with a query until it answers, the process exits
// or ctx ends.
func (s *Server) waitReady(ctx context.Context, p *process, port int) error {
	url := "http://" + net.JoinHostPort(Host, strconv.Itoa(port)) + "/"
	nonce, err := NewToken()
	if err != nil {
		return err
	}
	delay := 20 * time.Millisecond
	// A ping stuck on a port someone else holds must not outlive our process.
	pingCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-p.done:
			cancel()
		case <-pingCtx.Done():
		}
	}()
	for {
		if ok, err := s.ping(pingCtx, url, nonce); ok || err != nil {
			return err
		}
		select {
		case <-p.done:
			return s.startError(p)
		case <-ctx.Done():
			if s.life.Err() != nil {
				return ErrStopped
			}
			if cause := context.Cause(ctx); !errors.Is(cause, errStartTimeout) {
				return cause
			}
			return p.exitError(fmt.Sprintf("engine API did not answer within %s", s.opt.StartTimeout))
		case <-time.After(delay):
		}
		delay = min(delay*2, 250*time.Millisecond)
	}
}

// ping returns true once the API runs a query with our token and returns the
// random nonce it selected. Anything else means the engine is not ready or
// another program holds the port; the caller keeps polling until our
// process exits or the start times out.
func (s *Server) ping(ctx context.Context, url, nonce string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	sql := "SELECT " + engine.Quote(nonce) + " AS metis_ready"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(sql))
	if err != nil {
		return false, err
	}
	req.Header.Set(APIKeyHeader, s.token)
	req.Header.Set("Content-Type", "text/plain")
	resp, err := s.client.Do(req)
	if err != nil {
		return false, nil
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return false, nil
	}
	return resp.StatusCode == http.StatusOK && bytes.Contains(body, []byte(nonce)), nil
}

// startError explains why the engine exited before its API answered.
func (s *Server) startError(p *process) error {
	switch {
	case strings.Contains(p.stderr.String(), "Failed to start HTTP server"):
		return errBind
	case p.steps.seen(markerSources):
		return p.exitError("engine failed to start the httpserver API")
	case p.steps.seen(markerDatabase):
		return p.exitError(s.sources + " failed")
	case p.steps.seen(markerOpened):
		return p.exitError("duckdb failed to make " + Database + " the default database")
	case p.steps.seen(markerBoot):
		return p.exitError("duckdb failed to open " + Database)
	case p.steps.seen(markerLocked):
		return p.exitError("duckdb failed to switch from its boot database to " + Database)
	case p.steps.seen(markerLoaded):
		return p.exitError("duckdb failed to forbid new extension repositories")
	case p.steps.seen(markerPreamble):
		return p.exitError("duckdb failed to load httpserver")
	default:
		return p.exitError("duckdb failed to start")
	}
}

// bootDirPrefix starts the name of each engine's boot folder in tmp/.
const bootDirPrefix = "engine-"

// staleBootAge is when a boot folder is surely not needed any more: an engine
// detaches its boot file within seconds of starting.
const staleBootAge = 10 * time.Minute

// removeStaleBootDirs removes boot folders an engine left behind because
// metis did not outlive it (killed, crashed). A younger folder may belong to
// a serve that is starting in the same workspace right now. An older one may
// still belong to a running engine, as mtime is all it checks; removing it is
// safe because the engine detached the boot file within seconds of starting
// and never opens it again (TestRealLiveEngineSurvivesBootCleanup). That
// holds as long as input detaches the boot database before sources.sql.
// Errors are ignored: the folders are small and the next start tries again.
func removeStaleBootDirs(tmp string, now time.Time) {
	dirs, _ := filepath.Glob(filepath.Join(tmp, bootDirPrefix+"*"))
	for _, d := range dirs {
		if fi, err := os.Stat(d); err == nil && fi.IsDir() && now.Sub(fi.ModTime()) > staleBootAge {
			_ = os.RemoveAll(d)
		}
	}
}

// NewToken returns 32 random bytes, hex encoded.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// FreePort returns a loopback port that was free a moment ago. Another
// program can take it before DuckDB binds; Start retries on that.
func FreePort() (int, error) {
	l, err := net.Listen("tcp", net.JoinHostPort(Host, "0"))
	if err != nil {
		return 0, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

// foregroundEnv makes httpserve_start block the CLI. The engine must keep
// reading stdin instead, so that closing stdin, or metis dying, ends it.
const foregroundEnv = "DUCKDB_HTTPSERVER_FOREGROUND"

// withoutForeground drops foregroundEnv from env. Names are compared without
// case, as Windows does.
func withoutForeground(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.EqualFold(name, foregroundEnv) {
			out = append(out, kv)
		}
	}
	return out
}

// process is one duckdb run.
type process struct {
	cmd    *exec.Cmd
	cancel context.CancelFunc
	stdin  io.WriteCloser
	stdout *tail
	stderr *tail
	steps  *stepWriter

	done chan struct{} // closed when Wait returned

	mu       sync.Mutex
	err      error // Wait's result, valid after done
	ready    bool  // the start succeeded; a later exit is reported
	expected bool  // Stop or Restart ended it
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

func (p *process) expect() {
	p.mu.Lock()
	p.expected = true
	p.mu.Unlock()
}

// stop closes stdin and kills the process if it is still alive after timeout.
func (p *process) stop(timeout time.Duration) {
	p.expect()
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(timeout):
		p.kill()
	}
}

// kill ends the process at once and waits for it, at most killWait: after
// that the process is gone and only its pipes may linger, so the caller
// must not stay blocked.
func (p *process) kill() {
	p.expect()
	p.cancel()
	_ = p.cmd.Process.Kill()
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(killWait):
	}
}

// exitError is msg plus the exit status and the end of stderr (or stdout,
// when stderr is empty).
func (p *process) exitError(msg string) error {
	if p.exited() {
		p.mu.Lock()
		err := p.err
		p.mu.Unlock()
		if err != nil {
			msg += " (" + err.Error() + ")"
		}
	}
	out := strings.TrimSpace(p.stderr.String())
	if out == "" {
		out = strings.TrimSpace(stripMarkers(p.stdout.String()))
	}
	if out != "" {
		msg += ":\n" + out
	}
	return errors.New(msg)
}

func stripMarkers(s string) string {
	var keep []string
	for _, line := range strings.Split(s, "\n") {
		if !slices.Contains(markers, line) {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}

// stepWriter watches stdout as it streams and remembers which marker lines
// went by, however much output follows them.
type stepWriter struct {
	mu       sync.Mutex
	line     []byte
	overflow bool // current line is longer than any marker
	marks    map[string]bool
}

const maxMarkerLine = 64

func (w *stepWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, c := range b {
		if c == '\n' {
			if !w.overflow {
				line := strings.TrimSuffix(string(w.line), "\r")
				if slices.Contains(markers, line) {
					if w.marks == nil {
						w.marks = map[string]bool{}
					}
					w.marks[line] = true
				}
			}
			w.line, w.overflow = w.line[:0], false
			continue
		}
		if w.overflow {
			continue
		}
		if len(w.line) == maxMarkerLine {
			w.overflow = true
			continue
		}
		w.line = append(w.line, c)
	}
	return len(b), nil
}

func (w *stepWriter) seen(marker string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.marks[marker]
}

// tail keeps the last tailSize bytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

const tailSize = 16 << 10

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if over := len(t.buf) - tailSize; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(b), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(bytes.Clone(t.buf))
}

// lockedWriter lets stdout and stderr share one Log writer. A failing Log
// must not stop the engine, so its errors are dropped.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.w.Write(b)
	return len(b), nil
}
