package server_test

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/server"
)

// syncBuffer is a log the test reads while the engine may still write.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// metis serve shows the engine log in the terminal: the token must never be
// in it, after a good start, a restart, or a failed httpserve_start.
func TestRealTokenNotLogged(t *testing.T) {
	eng := realEngine(t)
	const token = "tok3n-that-must-not-leak"
	var log syncBuffer
	s, err := server.Start(context.Background(), eng, realWS(t, "SELECT 1 AS from_sources;\n"), server.Options{
		Token: token, Log: &log, StopTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Restart(context.Background()); err != nil {
		t.Fatal(err)
	}
	if body := mustPost(t, s, "SELECT getvariable('metis_api_key') AS v"); strings.Contains(body, token) {
		t.Errorf("token readable through SQL: %s", body)
	}
	if !strings.Contains(log.String(), "HTTP server started") {
		t.Errorf("log lacks the start message:\n%s", log.String())
	}

	s.Stop()

	// A port someone else holds: httpserve_start fails.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var failed syncBuffer
	_, err = server.Start(context.Background(), eng, realWS(t, ""), server.Options{
		Token: token, Port: ln.Addr().(*net.TCPAddr).Port, Log: &failed, StartTimeout: 20 * time.Second,
	})
	if err == nil {
		t.Fatal("engine started on a taken port")
	}
	t.Logf("error: %v", err)
	for name, text := range map[string]string{"log": log.String(), "failed log": failed.String(), "error": err.Error()} {
		if strings.Contains(text, token) {
			t.Errorf("%s holds the token:\n%s", name, text)
		}
	}
}
