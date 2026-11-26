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
	for _, secret := range []string{"TOPSECRET", "hunter2", "^^^", "metis: hide"} {
		if strings.Contains(s, secret) {
			t.Errorf("%s shows %q:\n%s", name, secret, s)
		}
	}
	for _, want := range []string{"Parser Error: syntax error", "LINE 4: <sources.sql text hidden>", `IO Error: Unable to connect at "<hidden>"`} {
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
