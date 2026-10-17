package runner

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// The fake DuckDB is this test binary re-executed with fakeEnv set. It reads
// the stdin the runner builds, follows the .read lines and interprets
// directives inside the last script (the first .read is the sources file):
//
//	-- fake: sleep 200ms
//	-- fake: echo hello world        (stdout line)
//	-- fake: stderr oops             (stderr line)
//	-- fake: partial no newline      (stdout without trailing newline)
//	-- fake: spam 100 tag            (100 lines, each written in two writes)
//	-- fake: write data/raw/x.parquet
//	-- fake: remove data/raw/x.parquet
//	-- fake: samesize data/raw/x.parquet (rewrite, same size and mtime)
//	-- fake: dumpstdin <file>        (copy the received stdin to <file>)
//	-- fake: record <file>           (append "name startNs endNs" at exit)
//	-- fake: fail 3                  (exit with code 3)
const fakeEnv = "METIS_FAKE_DUCKDB"

type fakeEngine struct{}

func (fakeEngine) Command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestHelperProcess$"}, args...)...)
	cmd.Env = append(os.Environ(), fakeEnv+"=1")
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func (fakeEngine) Preamble(tempDir string) string {
	return "SET temp_directory = '" + filepath.ToSlash(tempDir) + "';\n"
}

// runFake is the body of the fake duckdb process. It returns the exit code.
func runFake() int {
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake: read stdin:", err)
		return 99
	}
	var reads []string
	echo := false
	sc := bufio.NewScanner(strings.NewReader(string(in)))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == ".echo on":
			echo = true
		case strings.HasPrefix(line, ".read '"):
			path := strings.TrimSuffix(strings.TrimPrefix(line, ".read '"), "'")
			reads = append(reads, path)
			if echo { // like duckdb: only what is read after .echo on is echoed
				if b, err := os.ReadFile(path); err == nil {
					fmt.Print(string(b))
				}
			}
		}
	}
	if len(reads) < 2 {
		fmt.Fprintln(os.Stderr, "fake: expected sources and script .read lines, got", reads)
		return 98
	}
	script := reads[len(reads)-1]
	body, err := os.ReadFile(script)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake:", err)
		return 97
	}

	start := time.Now()
	var recordFile string
	code := 0
	finish := func() int {
		if recordFile != "" {
			f, err := os.OpenFile(recordFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err == nil {
				fmt.Fprintf(f, "%s %d %d\n", filepath.Base(script), start.UnixNano(), time.Now().UnixNano())
				_ = f.Close()
			}
		}
		return code
	}

	for _, line := range strings.Split(string(body), "\n") {
		d, ok := strings.CutPrefix(strings.TrimSpace(line), "-- fake: ")
		if !ok {
			continue
		}
		verb, arg, _ := strings.Cut(d, " ")
		switch verb {
		case "sleep":
			dur, err := time.ParseDuration(arg)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake: bad sleep:", err)
				return 96
			}
			time.Sleep(dur)
		case "echo":
			fmt.Println(arg)
		case "stderr":
			fmt.Fprintln(os.Stderr, arg)
		case "partial":
			fmt.Print(arg)
		case "spam":
			ns, tag, _ := strings.Cut(arg, " ")
			n, _ := strconv.Atoi(ns)
			for i := range n {
				fmt.Print(tag + "-part1-")
				time.Sleep(50 * time.Microsecond)
				fmt.Printf("part2-%d\n", i)
			}
		case "write":
			_ = os.MkdirAll(filepath.Dir(arg), 0o755)
			_ = os.WriteFile(arg, []byte("data:"+script), 0o644)
		case "samesize":
			st, err := os.Stat(arg)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake: samesize:", err)
				return 95
			}
			b, err := os.ReadFile(arg)
			if err != nil {
				fmt.Fprintln(os.Stderr, "fake: samesize:", err)
				return 95
			}
			slices.Reverse(b)
			if err := os.WriteFile(arg, b, 0o644); err != nil {
				fmt.Fprintln(os.Stderr, "fake: samesize:", err)
				return 95
			}
			if err := os.Chtimes(arg, st.ModTime(), st.ModTime()); err != nil {
				fmt.Fprintln(os.Stderr, "fake: samesize:", err)
				return 95
			}
		case "remove":
			_ = os.Remove(arg)
		case "dumpstdin":
			_ = os.WriteFile(arg, in, 0o644)
		case "record":
			recordFile = arg
		case "fail":
			code, _ = strconv.Atoi(arg)
			return finish()
		}
	}
	return finish()
}
