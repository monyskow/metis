package server_test

import (
	"context"
	"net/http"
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
			if ev.Kind == server.MemoryOver && ev.RSS <= limit {
				t.Errorf("over with RSS %d <= limit %d", ev.RSS, limit)
			}
			t.Logf("event %d, RSS %d MB", ev.Kind, ev.RSS>>20)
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
}
