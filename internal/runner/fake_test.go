package runner

import (
	"bufio"
	"context"
	"encoding/binary"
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
// directives inside the last script. A .read before ".echo on" is the
// sources file, which a workspace may not have. .print writes to stdout, or
// to stderr after ".output stderr" (".output" goes back), in stdin order.
// In the sources file only fail, stderr and sqlerror run, when its .read
// comes by:
//
//	-- fake: sleep 200ms
//	-- fake: echo hello world        (stdout line)
//	-- fake: stderr oops             (stderr line)
//	-- fake: partial no newline      (stdout without trailing newline)
//	-- fake: spam 100 tag            (100 lines, each written in two writes)
//	-- fake: write data/raw/x.parquet       (a file with a Parquet footer)
//	-- fake: writetext data/raw/x.parquet   (a file without one)
//	-- fake: remove data/raw/x.parquet
//	-- fake: copy <src> <dst>        (copy a file, e.g. over sources.sql)
//	-- fake: samesize data/raw/x.parquet (rewrite, same size and mtime)
//	-- fake: dumpstdin <file>        (copy the received stdin to <file>)
//	-- fake: getenv NAME             ("NAME=<value>" on stdout and on stderr)
//	-- fake: record <file>           (append "name startNs endNs" at exit)
//	-- fake: fail 3                  (exit with code 3)
//	-- fake: sqlerror 4 <text>       (stderr: a DuckDB error quoting LINE 4: <text>, exit 1)
const fakeEnv = "METIS_FAKE_DUCKDB"

// fakeEngine adds env to the environment of the processes it starts, as
// engine.Engine does with its Env.
type fakeEngine struct{ env []string }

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

// fakeSources runs the directives of the sources file that the fake knows
// there. exit reports that the engine stops, with code.
func fakeSources(path string) (code int, exit bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake:", err)
		return 97, true
	}
	for _, line := range strings.Split(string(b), "\n") {
		d, ok := strings.CutPrefix(strings.TrimSpace(line), "-- fake: ")
		if !ok {
			continue
		}
		verb, arg, _ := strings.Cut(d, " ")
		switch verb {
		case "stderr":
			fmt.Fprintln(os.Stderr, arg)
		case "sqlerror":
			fakeSQLError(arg)
			return 1, true
		case "fail":
			code, _ := strconv.Atoi(arg)
			return code, true
		}
	}
	return 0, false
}

// fakeSQLError prints an error the way DuckDB does when it quotes a
// statement: arg is "<line number> <text>".
func fakeSQLError(arg string) {
	n, text, _ := strings.Cut(arg, " ")
	prefix := "LINE " + n + ": "
	fmt.Fprintf(os.Stderr, "Parser Error: syntax error at or near \",\"\n\n%s%s\n%s^^^\n",
		prefix, text, strings.Repeat(" ", len(prefix)+len(text)/2))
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
	var out io.Writer = os.Stdout
	sc := bufio.NewScanner(strings.NewReader(string(in)))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == ".echo on":
			echo = true
		case line == ".output stderr":
			out = os.Stderr
		case line == ".output":
			out = os.Stdout
		case strings.HasPrefix(line, ".print "):
			fmt.Fprintln(out, strings.TrimPrefix(line, ".print "))
		case strings.HasPrefix(line, ".read '"):
			path := strings.TrimSuffix(strings.TrimPrefix(line, ".read '"), "'")
			if !echo {
				if code, exit := fakeSources(path); exit {
					return code
				}
				continue
			}
			reads = append(reads, path)
			// Like duckdb: what is read after .echo on is echoed.
			if b, err := os.ReadFile(path); err == nil {
				fmt.Print(string(b))
			}
		}
	}
	if len(reads) != 1 {
		fmt.Fprintln(os.Stderr, "fake: expected one script .read after .echo on, got", reads)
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
			_ = os.WriteFile(arg, fakeParquet("data:"+script), 0o644)
		case "writetext":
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
		case "copy":
			src, dst, _ := strings.Cut(arg, " ")
			if b, err := os.ReadFile(src); err == nil {
				_ = os.WriteFile(dst, b, 0o644)
			}
		case "getenv":
			fmt.Printf("%s=%s\n", arg, os.Getenv(arg))
			fmt.Fprintf(os.Stderr, "%s=%s\n", arg, os.Getenv(arg))
		case "dumpstdin":
			_ = os.WriteFile(arg, in, 0o644)
		case "record":
			recordFile = arg
		case "fail":
			code, _ = strconv.Atoi(arg)
			return finish()
		case "sqlerror":
			fakeSQLError(arg)
			code = 1
			return finish()
		}
	}
	return finish()
}

// fakeParquet returns body framed as a Parquet file: magic, body, a footer
// with version 1, no schema, no rows and no row groups, its length and the
// magic again. It is enough for metis to add key-value metadata.
func fakeParquet(body string) []byte {
	footer := []byte{
		0x15, 0x02, // field 1, i32: version 1
		0x19, 0x0c, // field 2, list: schema, empty
		0x16, 0x00, // field 3, i64: num_rows 0
		0x19, 0x0c, // field 4, list: row_groups, empty
		0x00, // stop
	}
	out := append([]byte("PAR1"+body), footer...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(footer)))
	return append(out, "PAR1"...)
}
