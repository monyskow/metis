package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// syncBuffer is a Log the test reads while the engine may still write.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

const leakySources = "ATTACH 'host=db password=TOPSECRET' AS db;\n" +
	"-- fake: stderr IO Error: Unable to connect at \"host=db password=TOPSECRET\"\n" +
	"-- fake: sqlerror 4     USER admin, PASSWORD hunter2,\n"

func assertHidden(t *testing.T, name, s string) {
	t.Helper()
	assertHiddenAs(t, name, s, "sources.sql")
}

// assertHiddenAs checks that the text of leakySources, run as the file
// label, is hidden in s.
func assertHiddenAs(t *testing.T, name, s, label string) {
	t.Helper()
	for _, secret := range []string{"TOPSECRET", "hunter2", "^^^", "metis: hide"} {
		if strings.Contains(s, secret) {
			t.Errorf("%s shows %q:\n%s", name, secret, s)
		}
	}
	for _, want := range []string{"Parser Error: syntax error", "LINE 4: <" + label + " text hidden>", `IO Error: Unable to connect at "<hidden>"`} {
		if !strings.Contains(s, want) {
			t.Errorf("%s lacks %q:\n%s", name, want, s)
		}
	}
}

func TestStartHidesSourcesText(t *testing.T) {
	ws := testWS(t, leakySources)
	var log syncBuffer
	_, err := Start(context.Background(), fakeEngine{}, ws, Options{Log: &log})
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.Contains(err.Error(), "sources.sql failed") {
		t.Errorf("error %q does not blame sources.sql", err)
	}
	assertHidden(t, "error", err.Error())
	assertHidden(t, "log", log.String())
}

// A failing -sql file is reported like a failing sources file, with its
// text hidden the same way, at start and at restart.
func TestStartHidesSQLFileText(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	t.Chdir(t.TempDir())
	if err := os.WriteFile("setup.sql", []byte(leakySources), 0o644); err != nil {
		t.Fatal(err)
	}
	var log syncBuffer
	_, err := Start(context.Background(), fakeEngine{}, ws, Options{Log: &log, SQL: []string{"setup.sql"}})
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.HasPrefix(err.Error(), "setup.sql failed") {
		t.Errorf("error %q does not blame setup.sql", err)
	}
	assertHiddenAs(t, "error", err.Error(), "setup.sql")
	assertHiddenAs(t, "log", log.String(), "setup.sql")

	if err := os.WriteFile("setup.sql", []byte("SELECT 1;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var relog syncBuffer
	s := start(t, ws, Options{Log: &relog, SQL: []string{"setup.sql"}})
	if err := os.WriteFile("setup.sql", []byte(leakySources), 0o644); err != nil {
		t.Fatal(err)
	}
	err = s.Restart(context.Background())
	if err == nil || !strings.HasPrefix(err.Error(), "setup.sql failed") {
		t.Fatalf("restart: %v", err)
	}
	assertHiddenAs(t, "restart error", err.Error(), "setup.sql")
	assertHiddenAs(t, "restart log", relog.String(), "setup.sql")
}

// A failing -sql-after file, which runs after httpserve_start, is reported
// and hidden like a -sql file.
func TestStartHidesSQLAfterFileText(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	t.Chdir(t.TempDir())
	if err := os.WriteFile("lock.sql", []byte(leakySources), 0o644); err != nil {
		t.Fatal(err)
	}
	var log syncBuffer
	_, err := Start(context.Background(), fakeEngine{}, ws, Options{Log: &log, SQLAfter: []string{"lock.sql"}})
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.HasPrefix(err.Error(), "lock.sql failed") {
		t.Errorf("error %q does not blame lock.sql", err)
	}
	assertHiddenAs(t, "error", err.Error(), "lock.sql")
	assertHiddenAs(t, "log", log.String(), "lock.sql")
}

func TestRestartHidesSourcesText(t *testing.T) {
	ws := testWS(t, "SELECT 1;\n")
	var log syncBuffer
	s := start(t, ws, Options{Log: &log})
	// Restart reads sources.sql again, also for its literals.
	if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), []byte(leakySources), 0o644); err != nil {
		t.Fatal(err)
	}
	err := s.Restart(context.Background())
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.Contains(err.Error(), "sources.sql failed") {
		t.Errorf("error %q does not blame sources.sql", err)
	}
	assertHidden(t, "error", err.Error())
	assertHidden(t, "log", log.String())
}

// TestStartHidesSecretValues gives the engine secrets in its environment,
// as cmd/metis does through engine.Engine.Env, and sources.sql prints
// them. One value is a word of the step markers ("done"): a failed start
// must still name the step that failed.
func TestStartHidesSecretValues(t *testing.T) {
	ws := testWS(t, "-- fake: getenv ERP_PASS\n-- fake: getenv SHORT\n")
	eng := fakeEngine{env: []string{"ERP_PASS=s3cr3t-value", "SHORT=done"}}
	var log syncBuffer
	s, err := Start(context.Background(), eng, ws, Options{Log: &log, Hide: []string{"s3cr3t-value", "done"}})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatalf("Restart: %v", err)
	}
	s.Stop()
	got := log.String()
	if strings.Contains(got, "s3cr3t") || strings.Contains(got, "=done") {
		t.Errorf("log shows a value:\n%s", got)
	}
	// Both starts, stdout and stderr each.
	if n := strings.Count(got, "ERP_PASS=<hidden>\n"); n != 4 {
		t.Errorf("ERP_PASS=<hidden> %d times, want 4:\n%s", n, got)
	}
	if !strings.Contains(got, "SHORT=<hidden>\n") {
		t.Errorf("log lacks SHORT=<hidden>:\n%s", got)
	}
	if !strings.Contains(got, markerSources+"\n") {
		t.Errorf("a step marker was cut apart:\n%s", got)
	}

	// "metis: sources done" must be seen for the error to blame setup.sql.
	t.Chdir(t.TempDir())
	if err := os.WriteFile("setup.sql", []byte("-- fake: fail 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Start(context.Background(), eng, ws, Options{Hide: []string{"done"}, SQL: []string{"setup.sql"}})
	if err == nil || !strings.HasPrefix(err.Error(), "setup.sql failed") || strings.Contains(err.Error(), "=done") {
		t.Errorf("failed start: %v", err)
	}
}

func TestStartFlushesLastLine(t *testing.T) {
	ws := testWS(t, "SELECT 'TOPSECRET';\n-- fake: partial IO Error: no newline TOPSECRET\n")
	var log syncBuffer
	_, err := Start(context.Background(), fakeEngine{}, ws, Options{Log: &log})
	if err == nil {
		t.Fatal("no error")
	}
	if !strings.Contains(err.Error(), "IO Error: no newline <hidden>") {
		t.Errorf("error lacks the last line: %q", err)
	}
	if strings.Contains(err.Error(), "TOPSECRET") || strings.Contains(log.String(), "TOPSECRET") {
		t.Errorf("literal shown: %q / %q", err, log.String())
	}
}
