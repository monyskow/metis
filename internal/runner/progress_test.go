package runner

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

// terminal stands in for a terminal that shows both stdout and stderr, so
// the test sees progress lines and normal output in the order they came.
type terminal struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (t *terminal) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.Write(b)
}

func (t *terminal) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}

var (
	// progressDraw is one redraw: "\r", the text, padding spaces.
	progressDraw = regexp.MustCompile(`\rstage \d+: [^\r\n]* elapsed *`)
	// progressClear wipes the line: "\r", spaces, "\r".
	progressClear = regexp.MustCompile(`\r +\r`)
)

func TestProgressOnTerminal(t *testing.T) {
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: echo before\n-- fake: writetext data/raw/x.csv\n" +
			"-- fake: sleep 400ms\n-- fake: echo after\n",
	})
	var term terminal
	rep := mustRun(t, ws, Options{Out: &term, Progress: &term, progressEvery: 50 * time.Millisecond})
	if rep.Status != StatusOK {
		t.Fatalf("status %s", rep.Status)
	}
	got := term.String()

	if !regexp.MustCompile(`\rstage 10: [1-9]\d* B written, 0:00 elapsed`).MatchString(got) {
		t.Fatalf("no progress line with bytes written in:\n%q", got)
	}
	// Every redraw must be followed by another redraw or a clear before any
	// normal output, or that output would start inside the progress text.
	for _, loc := range progressDraw.FindAllStringIndex(got, -1) {
		if rest := got[loc[1]:]; !strings.HasPrefix(rest, "\r") {
			t.Fatalf("progress line not cleared before %q", firstLine(rest))
		}
	}
	plain := progressClear.ReplaceAllString(progressDraw.ReplaceAllString(got, ""), "")
	if strings.Contains(plain, "\r") {
		t.Errorf("stray carriage return in normal output:\n%q", plain)
	}
	for _, want := range []string{"[10_a] before\n", "[10_a] after\n", "metis: stage 10 ok in "} {
		if !strings.Contains(plain, want) {
			t.Errorf("normal output lacks %q:\n%s", want, plain)
		}
	}

	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	if strings.Contains(log, "elapsed") || strings.Contains(log, "\r") {
		t.Errorf("progress reached the log:\n%q", log)
	}
	report := readFile(t, rep.Path())
	if strings.Contains(report, "elapsed") {
		t.Errorf("progress reached the report:\n%s", report)
	}
}

// A stage shorter than the redraw interval prints no progress at all.
func TestProgressSilentForShortStage(t *testing.T) {
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: echo hi\n"})
	var out, progress bytes.Buffer
	mustRun(t, ws, Options{Out: &out, Progress: &progress, progressEvery: time.Hour})
	if progress.Len() != 0 {
		t.Errorf("progress output for a short stage: %q", progress.String())
	}
}

// Without Options.Progress (stderr not a terminal) a long stage prints the
// same output as before: nothing extra on any writer.
func TestNoProgressWithoutWriter(t *testing.T) {
	ws := testWS(t, map[string]string{"scripts/10_a.sql": "-- fake: sleep 200ms\n-- fake: echo hi\n"})
	var out bytes.Buffer
	mustRun(t, ws, Options{Out: &out, progressEvery: 20 * time.Millisecond})
	if strings.Contains(out.String(), "elapsed") || strings.Contains(out.String(), "\r") {
		t.Errorf("progress without a Progress writer:\n%q", out.String())
	}
}

func TestProgressWalkError(t *testing.T) {
	p := &progress{w: &bytes.Buffer{}, every: 10 * time.Millisecond}
	failing := func() (workspace.Snapshot, error) { return nil, os.ErrPermission }
	got := progressText(20, 65*time.Second, workspace.Snapshot{}, nil, failing)
	if got != "stage 20: data/ not readable, 1:05 elapsed" {
		t.Errorf("got %q", got)
	}
	// A baseline that cannot be taken must not show bytes either.
	stop := p.watch(20, time.Now(), nil, failing)
	time.Sleep(50 * time.Millisecond)
	stop()
	if out := p.w.(*bytes.Buffer).String(); !strings.Contains(out, "data/ not readable") || strings.Contains(out, "written") {
		t.Errorf("progress with an unreadable data/: %q", out)
	}
}

func TestProgressDrawPadsAndClears(t *testing.T) {
	var buf bytes.Buffer
	p := &progress{w: &buf}
	p.draw("stage 10: 12.0 MB written")
	p.draw("stage 10: 1 B")
	p.clear()
	p.clear() // nothing shown: no output
	want := "\rstage 10: 12.0 MB written" + "\rstage 10: 1 B" + strings.Repeat(" ", 12) +
		"\r" + strings.Repeat(" ", 13) + "\r"
	if buf.String() != want {
		t.Errorf("got  %q\nwant %q", buf.String(), want)
	}
}

func TestBytesWritten(t *testing.T) {
	before := workspace.Snapshot{
		"data/grown":   {Size: 100},
		"data/shrunk":  {Size: 100},
		"data/removed": {Size: 100},
		"data/same":    {Size: 100},
	}
	after := workspace.Snapshot{
		"data/grown":  {Size: 150},
		"data/shrunk": {Size: 10},
		"data/same":   {Size: 100},
		"data/new":    {Size: 1000},
	}
	if got := bytesWritten(before, after); got != 1050 {
		t.Errorf("bytesWritten = %d, want 1050", got)
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0:             "0 B",
		999:           "999 B",
		1000:          "1.0 KB",
		1_234_567:     "1.2 MB",
		1_200_000_000: "1.2 GB",
		3e12:          "3.0 TB",
	} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFormatElapsed(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                          "0:00",
		42*time.Second + 900*1e6:   "0:42",
		61 * time.Second:           "1:01",
		time.Hour + 2*time.Minute:  "1:02:00",
		25*time.Hour + time.Second: "25:00:01",
	} {
		if got := formatElapsed(d); got != want {
			t.Errorf("formatElapsed(%v) = %q, want %q", d, got, want)
		}
	}
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
