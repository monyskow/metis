package server

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The fake DuckDB is this test binary re-executed with fakeEnv set. It reads
// stdin line by line like the CLI, keeps running until stdin closes, and
// interprets directives in the files it .reads. .print writes to stdout, or
// to stderr after ".output stderr" (".output" goes back):
//
//	-- fake: fail 3                (stderr "Catalog Error: boom", exit 3)
//	-- fake: stderr <text>         (a stderr line)
//	-- fake: sqlerror 4 <text>     (stderr: a DuckDB error quoting LINE 4: <text>, exit 1)
//	-- fake: partial <text>        (stdout and stderr without a newline, exit 1)
//	-- fake: sleep 200ms           (while reading the file)
//	-- fake: bindfail <file>       (first start only: httpserve_start fails)
//	-- fake: bindfailtimes N <file> (httpserve_start fails while <file> has < N bytes)
//	-- fake: print N               (N lines of stdout noise)
//	-- fake: exitafterfirst        (exit 3 right after the first answered query)
//	-- fake: exitafter 100ms       (exit 3 that long after the API is up)
//	-- fake: hang                  (ignore end of stdin; only a kill ends it)
//	-- fake: pids <file>           (append the pid)
//	-- fake: dumpstdin <file>      (append every stdin line)
//	-- fake: getenv NAME           ("NAME=<value>" on stdout and on stderr)
//
// It must be started with fakeFlag (from Repositories) as its last
// argument and no database file on the command line, and stdin must start
// with fakeFirst. "ATTACH '<file>' AS metis" fails like a locked file when
// the file holds "fake: locked"; with that file attached, USE metis fails
// when it holds "fake: nouse" and DETACH memory when it holds
// "fake: nodetach". ATTACH ':memory:' always works. LOAD httpserver comes
// before sources.sql, so it fails when fakeNoLoadEnv is set in the test's
// environment.
//
// The API answers POST with 200 when X-API-Key matches, 401 otherwise. A
// "SELECT '<x>' AS metis_ready" query gets <x> back, like DuckDB would.
const fakeEnv = "METIS_FAKE_DUCKDB"

const (
	fakeFlag      = "-fake-unsigned"
	fakeFirst     = "SET fake_repositories = true;"
	fakeNoLoadEnv = "METIS_FAKE_NOLOAD"
	// The SET allow_extension_repositories line fails when this is set.
	fakeNoForbidEnv = "METIS_FAKE_NOFORBID"
)

// fakeEngine adds env to the environment of the processes it starts, as
// engine.Engine does with its Env.
type fakeEngine struct{ env []string }

func (fakeEngine) Repositories() (flag, sql string) { return fakeFlag, fakeFirst + "\n" }

func (f fakeEngine) Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestHelperProcess$"}, args...)...)
	cmd.Env = append(append(os.Environ(), fakeEnv+"=1"), f.env...)
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (fakeEngine) Preamble(tempDir string) string {
	return "SET temp_directory = '" + filepath.ToSlash(tempDir) + "';\n"
}

var (
	setToken   = regexp.MustCompile(`^SET VARIABLE metis_api_key = '([^']*)';$`)
	serveCall  = regexp.MustCompile(`httpserve_start\('([^']*)', (\d+), getvariable\('metis_api_key'\)\)`)
	readyQuery = regexp.MustCompile(`^SELECT '([^']*)' AS metis_ready$`)
	attachDB   = regexp.MustCompile(`^ATTACH '([^']*)' AS ` + DatabaseName + `;$`)
)

func runFake() int {
	if _, ok := os.LookupEnv(foregroundEnv); ok {
		fmt.Fprintln(os.Stderr, "fake:", foregroundEnv, "must not reach the engine")
		return 95
	}
	if os.Args[len(os.Args)-1] != fakeFlag {
		fmt.Fprintln(os.Stderr, "fake: expected", fakeFlag, "as the last argument and no database, got", os.Args)
		return 93
	}
	var (
		dump, bindfail, token, db string
		bindfailN                 int
		hang, first               bool
		exitAfter                 time.Duration
	)
	dbHolds := func(s string) bool {
		if db == "" {
			return false
		}
		b, _ := os.ReadFile(db)
		return strings.Contains(string(b), s)
	}
	_, noload := os.LookupEnv(fakeNoLoadEnv)
	var out io.Writer = os.Stdout
	in := bufio.NewScanner(os.Stdin)
	if !in.Scan() || in.Text() != fakeFirst {
		fmt.Fprintln(os.Stderr, "fake: stdin must start with", fakeFirst)
		return 92
	}
	for in.Scan() {
		line := in.Text()
		if dump != "" {
			appendFile(dump, line+"\n")
		}
		switch {
		case line == ".output stderr":
			out = os.Stderr
		case line == ".output":
			out = os.Stdout
		case strings.HasPrefix(line, ".print "):
			fmt.Fprintln(out, strings.TrimPrefix(line, ".print "))
		case strings.HasPrefix(line, ".read '"):
			path := strings.TrimSuffix(strings.TrimPrefix(line, ".read '"), "'")
			body, err := os.ReadFile(path)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake:", err)
				return 1
			}
			for _, l := range strings.Split(string(body), "\n") {
				d, ok := strings.CutPrefix(strings.TrimSpace(l), "-- fake: ")
				if !ok {
					continue
				}
				verb, arg, _ := strings.Cut(d, " ")
				switch verb {
				case "fail":
					fmt.Fprintln(os.Stderr, "Catalog Error: boom")
					code, _ := strconv.Atoi(arg)
					return code
				case "getenv":
					fmt.Printf("%s=%s\n", arg, os.Getenv(arg))
					fmt.Fprintf(os.Stderr, "%s=%s\n", arg, os.Getenv(arg))
				case "stderr":
					fmt.Fprintln(os.Stderr, arg)
				case "sqlerror":
					n, text, _ := strings.Cut(arg, " ")
					prefix := "LINE " + n + ": "
					fmt.Fprintf(os.Stderr, "Parser Error: syntax error at or near \",\"\n\n%s%s\n%s^^^\n",
						prefix, text, strings.Repeat(" ", len(prefix)+len(text)/2))
					return 1
				case "partial":
					fmt.Print(arg)
					fmt.Fprint(os.Stderr, arg)
					return 1
				case "sleep":
					dur, _ := time.ParseDuration(arg)
					time.Sleep(dur)
				case "bindfail":
					bindfail, bindfailN = arg, 1
				case "bindfailtimes":
					n, file, _ := strings.Cut(arg, " ")
					bindfailN, _ = strconv.Atoi(n)
					bindfail = file
				case "print":
					n, _ := strconv.Atoi(arg)
					for i := range n {
						fmt.Printf("noise line %d %s\n", i, strings.Repeat("x", 100))
					}
				case "exitafterfirst":
					first = true
				case "exitafter":
					exitAfter, _ = time.ParseDuration(arg)
				case "hang":
					hang = true
				case "pids":
					appendFile(arg, strconv.Itoa(os.Getpid())+"\n")
				case "dumpstdin":
					dump = arg
					appendFile(dump, "-- start\n")
				}
			}
		case line == "DETACH "+startupDBName+";":
			if dbHolds("fake: nodetach") {
				fmt.Fprintln(os.Stderr, "Binder Error: cannot detach")
				return 1
			}
		case line == "USE "+DatabaseName+";":
			if dbHolds("fake: nouse") {
				fmt.Fprintln(os.Stderr, "Catalog Error: cannot use")
				return 1
			}
		case attachDB.MatchString(line):
			if path := attachDB.FindStringSubmatch(line)[1]; path != ":memory:" {
				db = path
			}
			if dbHolds("fake: locked") {
				fmt.Fprintln(os.Stderr, "IO Error: Could not set lock on file: Conflicting lock is held in fake")
				return 1
			}
		case line == "SET allow_extension_repositories = 'forbidden';":
			if _, ok := os.LookupEnv(fakeNoForbidEnv); ok {
				fmt.Fprintln(os.Stderr, "Invalid Input Error: cannot forbid")
				return 1
			}
		case line == "LOAD httpserver FROM query_farm;":
			if noload {
				fmt.Fprintln(os.Stderr, "IO Error: Extension httpserver not found")
				return 1
			}
		case setToken.MatchString(line):
			token = setToken.FindStringSubmatch(line)[1]
		case serveCall.MatchString(line):
			m := serveCall.FindStringSubmatch(line)
			if bindfail != "" {
				if b, _ := os.ReadFile(bindfail); len(b) < bindfailN {
					appendFile(bindfail, "x")
					fmt.Fprintln(os.Stderr, `{"exception_message":"Failed to start HTTP server on `+m[1]+":"+m[2]+`"}`)
					return 134
				}
			}
			l, err := net.Listen("tcp", net.JoinHostPort(m[1], m[2]))
			if err != nil {
				fmt.Fprintln(os.Stderr, "Failed to start HTTP server on", m[1]+":"+m[2])
				return 134
			}
			go func() {
				_ = http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Header.Get(APIKeyHeader) != token {
						http.Error(w, "Unauthorized", http.StatusUnauthorized)
						return
					}
					body, _ := io.ReadAll(r.Body)
					if m := readyQuery.FindStringSubmatch(string(body)); m != nil {
						fmt.Fprintf(w, "{\"metis_ready\":\"%s\"}\n", m[1])
					} else {
						fmt.Fprintln(w, `{"1":1}`)
					}
					if first {
						w.(http.Flusher).Flush()
						os.Exit(3)
					}
				}))
			}()
			if exitAfter > 0 {
				go func() {
					time.Sleep(exitAfter)
					fmt.Fprintln(os.Stderr, "fake: crashed")
					os.Exit(3)
				}()
			}
		}
	}
	if hang {
		select {}
	}
	return 0
}

func appendFile(path, s string) {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString(s)
	_ = f.Close()
}
