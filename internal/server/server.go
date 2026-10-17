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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/marcin-onyskow/metis/internal/workspace"
)

// Engine is the part of engine.Engine the server needs.
type Engine interface {
	Command(ctx context.Context, dir string, args ...string) *exec.Cmd
	Preamble(tempDir string) string
}

// Database is the file the engine opens in the workspace root.
const Database = "metis.duckdb"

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
	Token        string        // API key; "" = a random one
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

	life       context.Context // cancelled by Stop; aborts a pending start
	cancelLife context.CancelFunc

	mu      sync.Mutex // serializes Restart and Stop
	proc    *process
	stopped bool
}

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
	if strings.ContainsAny(token, `'\`) || strings.ContainsAny(sources, "'") {
		return nil, errors.New("token and sources file name must not contain quotes")
	}
	if err := os.MkdirAll(filepath.Join(ws.Root, workspace.TempDir), 0o755); err != nil {
		return nil, err
	}

	s := &Server{
		eng:     eng,
		root:    ws.Root,
		sources: sources,
		opt:     opt,
		token:   token,
		// Proxy nil: the API is on loopback and must never go through a proxy.
		// No keep-alive: httpserver serves one connection at a time, so an
		// idle probe connection would stall the next client for 5 s.
		client: &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}},
	}
	s.life, s.cancelLife = context.WithCancel(context.Background())
	if err := s.launch(ctx, opt.Port); err != nil {
		s.cancelLife()
		return nil, err
	}
	return s, nil
}

// Token returns the API key the engine requires in the X-API-Key header.
func (s *Server) Token() string { return s.token }

// Port returns the API port. It stays the same across restarts.
func (s *Server) Port() int { return int(s.port.Load()) }

// Addr returns host:port of the API.
func (s *Server) Addr() string { return net.JoinHostPort(Host, strconv.Itoa(s.Port())) }

// URL returns the API base URL, for example http://127.0.0.1:41234.
func (s *Server) URL() string { return "http://" + s.Addr() }

// Running reports whether an engine process is up.
func (s *Server) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proc != nil && !s.proc.exited()
}

// Restart kills the engine, without waiting for a running query, and starts
// it again with the same port and token. sources.sql runs again; session
// state (SET, temp tables) is lost. It also brings back an engine that
// exited or failed to restart before.
func (s *Server) Restart(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return ErrStopped
	}
	if s.proc != nil {
		s.proc.kill()
		s.proc = nil
	}
	return s.launchLocked(ctx, s.Port())
}

// Stop ends the engine: it closes stdin so DuckDB exits on its own, and kills
// it after StopTimeout, for example when a query is still running. It also
// aborts a start or restart in progress. Calling it again is a no-op.
func (s *Server) Stop() {
	s.cancelLife()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
	if s.proc != nil {
		s.proc.stop(s.opt.StopTimeout)
		s.proc = nil
	}
}

func (s *Server) launch(ctx context.Context, port int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.launchLocked(ctx, port)
}

// bindAttempts covers two cases: a free port taken by someone else between
// our probe and DuckDB's bind, and a fixed port still held by the engine we
// just killed.
const bindAttempts = 5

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
			s.proc = proc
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
	markerSources  = "metis: sources done"
)

var (
	errBind         = errors.New("API port is taken")
	errStartTimeout = errors.New("start timeout")
)

// input is the engine's stdin. The token travels here, not on the command
// line, so other users cannot read it from the process list.
func (s *Server) input(port int) string {
	return s.eng.Preamble(filepath.Join(s.root, workspace.TempDir)) +
		".print " + markerPreamble + "\n" +
		".read '" + s.sources + "'\n" +
		".print " + markerSources + "\n" +
		"LOAD httpserver;\n" +
		fmt.Sprintf("SELECT httpserve_start('%s', %d, '%s');\n", Host, port, s.token)
}

func (s *Server) startProcess(ctx context.Context, port int) (*process, error) {
	// The engine's lifetime is not bound to ctx: ctx only covers the start.
	cmd := s.eng.Command(context.Background(), s.root, Database)
	cmd.Env = withoutForeground(cmd.Env)
	p := &process{
		cmd:    cmd,
		done:   make(chan struct{}),
		stdout: &tail{},
		stderr: &tail{},
	}
	out := &lockedWriter{w: s.opt.Log}
	cmd.Stdout = io.MultiWriter(p.stdout, out)
	cmd.Stderr = io.MultiWriter(p.stderr, out)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	p.stdin = stdin
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start duckdb: %w", err)
	}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
		if p.ready.Load() && !p.expected.Load() && s.opt.OnExit != nil {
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
	p.ready.Store(true)
	return p, nil
}

// waitReady polls the API with a query until it answers, the process exits
// or ctx ends.
func (s *Server) waitReady(ctx context.Context, p *process, port int) error {
	url := "http://" + net.JoinHostPort(Host, strconv.Itoa(port)) + "/"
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
		if ok, err := s.ping(pingCtx, url); ok || err != nil {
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

// ping returns true once the API runs a query with our token. A 401 or
// another status means some other program holds the port, or the engine is
// not ready; the caller keeps polling until our process exits or times out.
func (s *Server) ping(ctx context.Context, url string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("SELECT 1"))
	if err != nil {
		return false, err
	}
	req.Header.Set(APIKeyHeader, s.token)
	req.Header.Set("Content-Type", "text/plain")
	resp, err := s.client.Do(req)
	if err != nil {
		return false, nil
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK, nil
}

// startError explains why the engine exited before its API answered.
func (s *Server) startError(p *process) error {
	stderr := p.stderr.String()
	stdout := p.stdout.String()
	switch {
	case strings.Contains(stderr, "Failed to start HTTP server"):
		return errBind
	case strings.Contains(stdout, markerSources):
		return p.exitError("engine failed to start the httpserver API")
	case strings.Contains(stdout, markerPreamble):
		return p.exitError(s.sources + " failed")
	default:
		return p.exitError("duckdb failed to open " + Database)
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

func withoutForeground(env []string) []string {
	if env == nil {
		env = os.Environ()
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, foregroundEnv+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// process is one duckdb run.
type process struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *tail
	stderr *tail

	done     chan struct{} // closed when Wait returned
	err      error         // Wait's result, valid after done
	ready    atomic.Bool   // the API answered
	expected atomic.Bool   // Stop or Restart ended it
}

func (p *process) exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// stop closes stdin and kills the process if it is still alive after timeout.
func (p *process) stop(timeout time.Duration) {
	p.expected.Store(true)
	_ = p.stdin.Close()
	select {
	case <-p.done:
	case <-time.After(timeout):
		p.kill()
	}
}

// kill ends the process at once and waits for it.
func (p *process) kill() {
	p.expected.Store(true)
	_ = p.cmd.Process.Kill()
	_ = p.stdin.Close()
	<-p.done
}

// exitError is msg plus the exit status and the end of stderr (or stdout,
// when stderr is empty).
func (p *process) exitError(msg string) error {
	if p.exited() && p.err != nil {
		msg += " (" + p.err.Error() + ")"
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
		if line != markerPreamble && line != markerSources {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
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
