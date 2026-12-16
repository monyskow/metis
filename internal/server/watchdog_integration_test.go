package server_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// The watchdog reads the real engine's memory: it reports MemoryOver while
// httpserver builds a result of about 1 GB, and the engine works again
// after a Restart.
func TestRealMemoryWatchdog(t *testing.T) {
	eng := realEngine(t)
	if _, err := server.PhysicalMemory(); err != nil {
		t.Fatalf("PhysicalMemory: %v", err)
	}
	events := make(chan server.MemoryEvent, 10)
	const limit = 400 << 20
	s, err := server.Start(context.Background(), eng, realWS(t, ""), server.Options{
		MaxMemory: limit,
		OnMemory:  func(ev server.MemoryEvent) { events <- ev },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	// About 1 GB of JSON, built in memory before the first byte. The query
	// ends with an error once the engine is restarted.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _, _ = post(ctx, s, s.Token(), "SELECT repeat('x', 1000) AS x FROM range(1000000)") }()

	var kinds []server.MemoryKind
	timeout := time.After(60 * time.Second)
	for len(kinds) == 0 || kinds[len(kinds)-1] != server.MemoryOver {
		select {
		case ev := <-events:
			if ev.Kind == server.MemoryUnreadable {
				t.Fatalf("unreadable: %v", ev.Err)
			}
			if ev.Kind == server.MemoryOver && ev.Used <= limit {
				t.Errorf("over with %d bytes used <= limit %d", ev.Used, limit)
			}
			t.Logf("event %d, used %d MB", ev.Kind, ev.Used>>20)
			kinds = append(kinds, ev.Kind)
		case <-timeout:
			t.Fatalf("no MemoryOver within 60 s, events %v", kinds)
		}
	}
	// No check for a warning first: the result grows by hundreds of MB
	// between two readings, so the 60% line is often skipped.
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, body, err := post(context.Background(), s, s.Token(), "SELECT 42 AS answer"); err != nil || code != http.StatusOK {
		t.Fatalf("after restart: %d %v %s", code, err, body)
	}

	// Halt leaves the engine down, without OnExit, until Restart.
	s.Halt()
	if s.Running() || s.PID() != 0 {
		t.Fatalf("after Halt: running %v, pid %d", s.Running(), s.PID())
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	mustPost(t, s, "SELECT 1 AS back")
}

// Options.MemoryLimit becomes DuckDB's memory_limit on every start, before
// the SQL files: a -sql file can still change it, and a -sql-after file
// can lock the configuration after it.
func TestRealMemoryLimit(t *testing.T) {
	eng := realEngine(t)
	write := func(name, sql string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(sql), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	limit := func(t *testing.T, s *server.Server) string {
		t.Helper()
		return mustPost(t, s, "SELECT current_setting('memory_limit') AS m")
	}
	cases := []struct {
		name string
		opt  server.Options
		want string
	}{
		{"set", server.Options{MemoryLimit: 500 << 20}, `"m":"500.0 MiB"`},
		{"-sql overrides", server.Options{MemoryLimit: 500 << 20, SQL: []string{write("mem.sql", "SET memory_limit = '1GiB';\n")}}, `"m":"1.0 GiB"`},
		{"-sql-after locks", server.Options{MemoryLimit: 500 << 20, SQLAfter: []string{write("lock.sql", "SET lock_configuration = true;\n")}}, `"m":"500.0 MiB"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.opt.StopTimeout = realStopTimeout
			s, err := server.Start(context.Background(), eng, realWS(t, ""), c.opt)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			if got := limit(t, s); !strings.Contains(got, c.want) {
				t.Errorf("memory_limit: %s, want %s", got, c.want)
			}
			if err := s.Restart(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := limit(t, s); !strings.Contains(got, c.want) {
				t.Errorf("after restart: %s, want %s", got, c.want)
			}
		})
	}
}

// The watchdog watches an engine while it starts: startup data over the
// limit kills it and fails the start or restart with ErrOverMemory, and
// OnMemory hears no MemoryOver for it.
func TestRealMemoryOverWhileStarting(t *testing.T) {
	eng := realEngine(t)
	sqlFile := filepath.Join(t.TempDir(), "load.sql")
	if err := os.WriteFile(sqlFile, []byte("SELECT 1 AS small;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var overs atomic.Int32
	s, err := server.Start(context.Background(), eng, realWS(t, ""), server.Options{
		StopTimeout: realStopTimeout,
		SQL:         []string{sqlFile},
		MaxMemory:   400 << 20,
		OnMemory: func(ev server.MemoryEvent) {
			if ev.Kind == server.MemoryOver {
				overs.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Stop()

	// About 2 GB in the in-memory database, loaded on every start.
	big := "CREATE TABLE big AS SELECT repeat('x', 1000) || i AS x FROM range(2000000) t(i);\n"
	if err := os.WriteFile(sqlFile, []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}
	err = s.Restart(context.Background())
	if !errors.Is(err, server.ErrOverMemory) {
		t.Fatalf("restart: %v, want ErrOverMemory", err)
	}
	t.Logf("restart: %v", err)
	if s.Running() {
		t.Error("engine still running")
	}
	if n := overs.Load(); n != 0 {
		t.Errorf("%d MemoryOver events, want none", n)
	}

	_, err = server.Start(context.Background(), eng, realWS(t, ""), server.Options{
		StopTimeout: realStopTimeout,
		SQL:         []string{sqlFile},
		MaxMemory:   400 << 20,
		OnMemory:    func(server.MemoryEvent) {},
	})
	if !errors.Is(err, server.ErrOverMemory) {
		t.Fatalf("start: %v, want ErrOverMemory", err)
	}
}
