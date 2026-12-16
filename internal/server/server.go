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

// Database is the file metis serve opened in the workspace root before
// -db. It is no longer opened by default; metis serve points at -db when
// it finds one.
const Database = "metis.duckdb"

// DatabaseName is the name the engine's database, in memory or
// Options.Database, is attached under, which current_database() returns and
// which qualifies its objects (metis.main.x). SQL is the same either way.
const DatabaseName = "metis"

// startupDBName is the in-memory database the DuckDB CLI starts on when no
// file is named on its command line. See input.
const startupDBName = "memory"

// tempDirPrefix starts the name of the per-server folder under the OS temp
// folder (see Server.TempDir).
const tempDirPrefix = "metis-serve-"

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
	// Hide lists values replaced by redact.Hidden in everything the engine
	// prints (Log and errors): the secrets it gets in its environment.
	Hide []string

	// Database is the database file attached as DatabaseName, absolute or
	// relative to the current folder; "" = an in-memory database. DuckDB
	// creates the file when it is missing; its folder must exist.
	Database string
	// SQL lists files that run after the sources file, in this order, on
	// every start and restart; absolute or relative to the current folder.
	// Errors that quote them are hidden like those of the sources file.
	SQL []string
	// SQLAfter lists files that run after httpserve_start succeeded, in
	// this order, on every start and restart; absolute or relative to the
	// current folder. The engine counts as started, and the API is used,
	// only once they ran, so they can lock settings that would block
	// httpserve_start (enable_external_access = false,
	// lock_configuration = true). Errors are hidden as for SQL.
	SQLAfter []string

	// OnExit is called, from its own goroutine, when a running engine exits
	// without Stop or Restart asking for it. err describes the exit and
	// holds the end of the engine's stderr. Restart starts it again.
	OnExit func(err error)

	// MaxMemory is the engine's memory use in bytes (see MemoryEvent.Used)
	// above which the watchdog reports MemoryOver to OnMemory; 0 = no watchdog. It reads
	// the memory every MemoryInterval and warns at MemoryWarnPercent.
	MaxMemory uint64
	// OnMemory receives the watchdog's events, from its own goroutine; it
	// must not block for long. The watchdog only reports: restarting the
	// engine is up to the receiver, as for OnExit.
	OnMemory func(MemoryEvent)
	// MemoryLimit is set as DuckDB's memory_limit, in bytes, on every
	// start and restart, before the sources file, so that it or a -sql
	// file can still change it; 0 = DuckDB's own default (80% of RAM).
	// metis serve sets it below MaxMemory, so DuckDB spills big joins and
	// sorts to disk before the watchdog would restart it.
	MemoryLimit uint64
}

// Server is a supervised duckdb process serving the httpserver API.
type Server struct {
	eng     Engine
	root    string
	sources string    // workspace-relative, "" = none
	db      string    // absolute path of Options.Database, "" = in memory
	sql     []sqlFile // Options.SQL
	after   []sqlFile // Options.SQLAfter
	tmp     *tempDir  // TempDir and its lock
	opt     Options
	token   string
	client  *http.Client

	port atomic.Int32
	cur  atomic.Pointer[process] // the running engine, nil when down; read without mu
	// starting is the engine being started, from its exec until its start
	// succeeded or failed, for the memory watchdog.
	starting atomic.Pointer[process]

	life       context.Context // cancelled by Stop; aborts a pending start
	cancelLife context.CancelFunc

	mu      sync.Mutex // serializes Restart and Stop
	stopped bool
}

// sqlFile is one Options.SQL file: label is the path as given, which names
// it in errors, path the absolute one the engine reads.
type sqlFile struct{ label, path string }

var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// Start launches the engine in the workspace and waits until the API answers
// with the token. A failure in the sources file or an Options.SQL file comes
// back as an error naming the file and carrying DuckDB's message, with the
// file's text hidden. ctx bounds only the start; the engine lives until
// Stop. The engine's temp folder (TempDir) is made here and removed by Stop.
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
	var db string
	if opt.Database != "" {
		if db, err = filepath.Abs(opt.Database); err != nil {
			return nil, err
		}
	}
	files, err := absFiles(opt.SQL)
	if err != nil {
		return nil, err
	}
	after, err := absFiles(opt.SQLAfter)
	if err != nil {
		return nil, err
	}
	// Spill files go here, not into the workspace: without a database file
	// metis serve writes nothing there, and a read-only folder works. The
	// folders of serves that did not stop cleanly go first (see
	// sweepTempDirs).
	tmp, err := newTempDir()
	if err != nil {
		return nil, err
	}

	s := &Server{
		eng:     eng,
		root:    ws.Root,
		sources: sources,
		db:      db,
		sql:     files,
		after:   after,
		tmp:     tmp,
		opt:     opt,
		token:   token,
		client:  &http.Client{Transport: NewTransport()},
	}
	s.life, s.cancelLife = context.WithCancel(context.Background())
	// Before the first launch: the sources and SQL files can load the
	// most data, and they run while the engine starts.
	if opt.MaxMemory > 0 && opt.OnMemory != nil {
		go s.watchMemory()
	}
	s.mu.Lock()
	err = s.launchLocked(ctx, opt.Port)
	s.mu.Unlock()
	if err != nil {
		s.cancelLife()
		tmp.remove()
		return nil, err
	}
	return s, nil
}

// ErrOverMemory is wrapped by the error of a Start or Restart whose engine
// went over Options.MaxMemory before it was ready: the sources file or
// the SQL files load more data than the limit allows, so starting it
// again would end the same way.
var ErrOverMemory = errors.New("engine went over the memory limit while starting")

// watchMemory runs the memory watchdog until Stop. It watches the engine
// being started too; one that goes over the limit before it is ready is
// killed here, which fails its start with ErrOverMemory, and OnMemory does
// not hear of it.
func (s *Server) watchMemory() {
	t := time.NewTicker(MemoryInterval)
	defer t.Stop()
	report := func(ev MemoryEvent) {
		if ev.Kind == MemoryOver && s.killStarting(ev) {
			return
		}
		s.opt.OnMemory(ev)
	}
	watchMemory(s.life, t.C, s.watchedPID, readMemory, s.opt.MaxMemory, report)
}

// watchedPID returns the process id of the running engine, or of the one
// being started, 0 when there is none.
func (s *Server) watchedPID() int {
	if pid := s.PID(); pid != 0 {
		return pid
	}
	p := s.starting.Load()
	if p == nil || p.exited() {
		return 0
	}
	return p.cmd.Process.Pid
}

// killStarting kills the engine being started when ev is about it and it
// is not ready yet, and reports whether it did.
func (s *Server) killStarting(ev MemoryEvent) bool {
	p := s.starting.Load()
	if p == nil || p.cmd.Process.Pid != ev.PID {
		return false
	}
	p.mu.Lock()
	if p.ready {
		p.mu.Unlock()
		return false
	}
	p.overMemory = &ev
	p.mu.Unlock()
	p.kill()
	return true
}

// PID returns the process id of the running engine, 0 when none runs. A
// MemoryEvent with another PID is about an engine that is gone.
func (s *Server) PID() int {
	p := s.cur.Load()
	if p == nil || p.exited() {
		return 0
	}
	return p.cmd.Process.Pid
}

// absFiles resolves the paths of Options.SQL or Options.SQLAfter.
func absFiles(paths []string) ([]sqlFile, error) {
	files := make([]sqlFile, len(paths))
	for i, f := range paths {
		abs, err := filepath.Abs(f)
		if err != nil {
			return nil, err
		}
		files[i] = sqlFile{label: f, path: abs}
	}
	return files, nil
}

// TempDir is the engine's temp folder under the OS temp folder, where
// DuckDB spills (temp_directory). It lives as long as the Server: restarts
// keep it, Stop removes it. TMPDIR (TEMP on Windows) moves it. A serve
// that is killed leaves it behind; the next Start of any serve of the same
// user removes it.
func (s *Server) TempDir() string { return s.tmp.path }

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
// it again with the same token and, if possible, the same port. The sources
// file and the Options.SQL files run again; session state (SET, temp
// tables) and an in-memory database are lost. It also brings back an engine
// that exited or failed to restart before.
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

// Halt kills the engine, without waiting for a running query, and leaves
// it down; queries fail until Restart starts it again. The Server stays
// usable, unlike after Stop.
func (s *Server) Halt() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p := s.cur.Swap(nil); p != nil {
		p.kill()
	}
}

// Stop ends the engine: it closes stdin so DuckDB exits on its own, and kills
// it after StopTimeout, for example when a query is still running. It also
// aborts a start or restart in progress, and removes TempDir. Calling it
// again is a no-op.
func (s *Server) Stop() {
	s.cancelLife()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	if p := s.cur.Swap(nil); p != nil {
		p.stop(s.opt.StopTimeout)
	}
	// Best effort: an engine that outlived its kill (see killWait) may
	// still hold a spill file on Windows.
	s.tmp.remove()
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
	markerOpened   = "metis: database opened"
	markerDatabase = "metis: database attached"
	markerMemory   = "metis: memory limit set"
	markerSources  = "metis: sources done"
	markerServing  = "metis: httpserver started"
)

// sqlMarker follows the i-th Options.SQL file, from 0.
func sqlMarker(i int) string { return fmt.Sprintf("metis: sql %d done", i+1) }

// sqlAfterMarker follows the i-th Options.SQLAfter file, from 0.
func sqlAfterMarker(i int) string { return fmt.Sprintf("metis: sql-after %d done", i+1) }

// step is a marker on the engine's stdin, and what broke when the engine
// exited after the marker before it but before this one.
type step struct{ marker, failed string }

// steps lists the markers of input in order.
func (s *Server) steps() []step {
	sources := "duckdb failed"
	if s.sources != "" {
		sources = s.sources + " failed"
	}
	db := s.dbLabel()
	st := []step{
		{markerPreamble, "duckdb failed to start"},
		{markerLoaded, "duckdb failed to load httpserver"},
		{markerLocked, "duckdb failed to forbid new extension repositories"},
		{markerOpened, "duckdb failed to open " + db},
		{markerDatabase, "duckdb failed to make " + db + " the default database"},
	}
	if s.opt.MemoryLimit > 0 {
		st = append(st, step{markerMemory, "duckdb failed to set memory_limit"})
	}
	st = append(st, step{markerSources, sources})
	for i, f := range s.sql {
		st = append(st, step{sqlMarker(i), f.label + " failed"})
	}
	st = append(st, step{markerServing, "engine failed to start the httpserver API"})
	for i, f := range s.after {
		st = append(st, step{sqlAfterMarker(i), f.label + " failed"})
	}
	return st
}

// markers lists the marker lines of input.
func (s *Server) markers() []string {
	var m []string
	for _, st := range s.steps() {
		m = append(m, st.marker)
	}
	return m
}

// dbLabel names the database in errors: the database file as given, or the
// in-memory database.
func (s *Server) dbLabel() string {
	if s.db == "" {
		return "the in-memory database"
	}
	return s.opt.Database
}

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
//  5. The database, Options.MemoryLimit, the sources file, the Options.SQL
//     files, httpserve_start.
//  6. The Options.SQLAfter files. The API already listens, but the server
//     is not ready, and the /api/ proxy forwards nothing, until the last
//     marker went by (see waitReady).
//
// The sources file and each Options.SQL and Options.SQLAfter file run
// between redact markers:
// DuckDB errors that quote them are hidden from every output (see
// startProcess).
//
// The database (a file, or a new in-memory one) is attached only after the
// preamble: opening a file is enough to make DuckDB load extensions (a
// SQLite file loads sqlite_scanner), and before the preamble that would come
// from ~/.duckdb or the network (#65), and before step 1 even unsigned. So
// no file is named on the command line: the engine starts on its own
// in-memory database, "memory", which opens nothing. The database must
// still be the default database of every connection, not only of the CLI
// one: httpserver runs each request on a new connection, and USE is per
// connection. DuckDB has no SQL to set the instance's default database, but
// 2.0.1 moves the default to the oldest database left on DETACH
// (TestRealDatabaseIsDefault). So the engine attaches the database as
// "metis", steps onto it and detaches "memory"; new connections then start
// in "metis". Paths go on stdin, never on the command line, where Windows
// mangles non-ANSI characters.
func (s *Server) input(port int) string {
	_, first := s.eng.Repositories()
	db := engine.Quote(":memory:")
	if s.db != "" {
		db = engine.Quote(filepath.ToSlash(s.db))
	}
	in := first +
		s.eng.Preamble(s.tmp.path) +
		".print " + markerPreamble + "\n" +
		engine.Load("httpserver") + "\n" +
		".print " + markerLoaded + "\n" +
		"SET allow_extension_repositories = 'forbidden';\n" +
		".print " + markerLocked + "\n" +
		"ATTACH " + db + " AS " + DatabaseName + ";\n" +
		".print " + markerOpened + "\n" +
		"USE " + DatabaseName + ";\n" +
		"DETACH " + startupDBName + ";\n" +
		".print " + markerDatabase + "\n"
	if s.opt.MemoryLimit > 0 {
		in += fmt.Sprintf("SET memory_limit = '%dB';\n", s.opt.MemoryLimit) +
			".print " + markerMemory + "\n"
	}
	if s.sources != "" {
		in += redact.Wrap(s.sources, ".read "+engine.Quote(s.sources)+"\n")
	}
	in += ".print " + markerSources + "\n"
	for i, f := range s.sql {
		in += redact.Wrap(f.label, ".read "+engine.Quote(filepath.ToSlash(f.path))+"\n") +
			".print " + sqlMarker(i) + "\n"
	}
	in += "SET VARIABLE " + tokenVar + " = " + engine.Quote(s.token) + ";\n" +
		fmt.Sprintf("SELECT httpserve_start(%s, %d, getvariable('%s')) AS httpserver;\n", engine.Quote(Host), port, tokenVar) +
		"RESET VARIABLE " + tokenVar + ";\n" +
		".print " + markerServing + "\n"
	for i, f := range s.after {
		in += redact.Wrap(f.label, ".read "+engine.Quote(filepath.ToSlash(f.path))+"\n") +
			".print " + sqlAfterMarker(i) + "\n"
	}
	return in
}

// killWait bounds how long kill waits for Wait after the kill signal. Wait
// itself is bounded by the command's WaitDelay once the process is gone.
const killWait = 10 * time.Second

func (s *Server) startProcess(ctx context.Context, port int) (*process, error) {
	// The engine outlives ctx, which covers only the start. Its own context
	// is cancelled by kill, which also arms the command's WaitDelay. No
	// database on the command line: see input.
	pctx, pcancel := context.WithCancel(context.Background())
	flag, _ := s.eng.Repositories()
	cmd := s.eng.Command(pctx, s.root, flag)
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
		steps:  &stepWriter{known: s.markers()},
	}
	out := &lockedWriter{w: s.opt.Log}
	// Everything the engine prints passes the redact writers first, so the
	// text of the sources and SQL files reaches neither Log nor the tails
	// exitError quotes. They are read again on every start, as they may
	// have changed since the last one. The values in Options.Hide are
	// hidden in all of it, but not in the step marker lines: a short value
	// (such as "done") must not cut them apart, neither for steps, which
	// reads the output before it is hidden, nor for stripMarkers.
	var files []redact.File
	if s.sources != "" {
		files = append(files, redact.File{Label: s.sources, Path: filepath.Join(s.root, s.sources)})
	}
	for _, f := range append(slices.Clone(s.sql), s.after...) {
		files = append(files, redact.File{Label: f.label, Path: f.path})
	}
	hide := redact.New(files...).WithValues(s.opt.Hide...).Keep(s.markers()...)
	hideOut := hide.Writer(io.MultiWriter(p.stdout, out))
	hideErr := hide.Writer(io.MultiWriter(p.stderr, out))
	cmd.Stdout, cmd.Stderr = io.MultiWriter(p.steps, hideOut), hideErr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		pcancel()
		return nil, err
	}
	p.stdin = stdin
	if err := cmd.Start(); err != nil {
		pcancel()
		return nil, fmt.Errorf("start duckdb: %w", err)
	}
	s.starting.Store(p)
	defer s.starting.CompareAndSwap(p, nil)
	go func() {
		err := cmd.Wait()
		// Wait is done copying the output; a last line without a newline
		// is still in the writers.
		hideOut.Flush()
		hideErr.Flush()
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
	if p.exited() || p.overMemory != nil {
		p.mu.Unlock()
		p.kill()
		return nil, s.startError(p)
	}
	p.ready = true
	p.mu.Unlock()
	return p, nil
}

// waitReady polls the API with a query until it answers, the process exits
// or ctx ends. With Options.SQLAfter files it also waits for the marker
// after the last one: the API answers while they still run.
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
	afterDone := func() bool { return len(s.after) == 0 || p.steps.seen(sqlAfterMarker(len(s.after)-1)) }
	for {
		ok, err := s.ping(pingCtx, url, nonce)
		if err != nil {
			return err
		}
		if ok && afterDone() {
			return nil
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

// startError explains why the engine exited before its API answered: the
// step after the last marker it printed.
func (s *Server) startError(p *process) error {
	p.mu.Lock()
	over := p.overMemory
	p.mu.Unlock()
	if over != nil {
		return fmt.Errorf("%w: %d MB used, limit %d MB", ErrOverMemory, over.Used/1e6, over.Limit/1e6)
	}
	if strings.Contains(p.stderr.String(), "Failed to start HTTP server") {
		return errBind
	}
	steps := s.steps()
	for i := len(steps) - 1; i >= 0; i-- {
		if !p.steps.seen(steps[i].marker) {
			continue
		}
		if i == len(steps)-1 {
			return p.exitError("engine exited during start")
		}
		return p.exitError(steps[i+1].failed)
	}
	return p.exitError(steps[0].failed)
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

	mu    sync.Mutex
	err   error // Wait's result, valid after done
	ready bool  // the start succeeded; a later exit is reported
	// overMemory is the watchdog's event when it killed the process before
	// it was ready (see killStarting).
	overMemory *MemoryEvent
	expected   bool // Stop or Restart ended it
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
		out = strings.TrimSpace(stripMarkers(p.stdout.String(), p.steps.known))
	}
	if out != "" {
		msg += ":\n" + out
	}
	return errors.New(msg)
}

func stripMarkers(s string, markers []string) string {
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
	known []string // the marker lines to look for; set before use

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
				if slices.Contains(w.known, line) {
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
