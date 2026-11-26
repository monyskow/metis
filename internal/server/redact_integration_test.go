package server_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/monyskow/metis/internal/server"
)

type syncLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestRealServeHidesSourcesText starts the real engine on a broken
// sources.sql, first and on a restart, and checks the secret is in neither
// the engine log nor the error.
func TestRealServeHidesSourcesText(t *testing.T) {
	eng := realEngine(t)
	cases := []struct {
		name, sources, secret string
		want                  []string
	}{
		{
			name:    "line",
			sources: "CREATE SECRET s1 (\n    TYPE postgres,\n    USER admin, PASSWORD PW-bare-4242,\n    HOST 'localhost'\n);\n",
			secret:  "PW-bare",
			want:    []string{"Binder Error: Secret Parameter cannot contain column names", "LINE 3: <sources.sql text hidden>"},
		},
		{
			name:    "attach",
			sources: "ATTACH 'host=127.0.0.1 port=1 user=admin password=PW_conn_4242 dbname=x' AS pg (TYPE postgres);\n",
			secret:  "PW_conn_4242",
			want:    []string{`IO Error: Unable to connect to Postgres at "<hidden>"`},
		},
	}
	check := func(t *testing.T, secret string, want []string, log string, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("no error")
		}
		if !strings.Contains(err.Error(), "sources.sql failed") {
			t.Errorf("error does not blame sources.sql: %v", err)
		}
		for name, s := range map[string]string{"log": log, "error": err.Error()} {
			if strings.Contains(s, secret) || strings.Contains(s, "metis: hide") || strings.Contains(s, "^^^") {
				t.Errorf("%s shows the secret, a marker or a caret:\n%s", name, s)
			}
			for _, w := range want {
				if !strings.Contains(s, w) {
					t.Errorf("%s lacks %q:\n%s", name, w, s)
				}
			}
		}
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			ws := realWS(t, tt.sources)
			var log syncLog
			opt := server.Options{Log: &log, StartTimeout: time.Minute}
			_, err := server.Start(context.Background(), eng, ws, opt)
			check(t, tt.secret, tt.want, log.String(), err)

			// A restart reads sources.sql again.
			if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), []byte("SELECT 1;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			var log2 syncLog
			opt.Log = &log2
			s, err := server.Start(context.Background(), eng, ws, opt)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Stop()
			if err := os.WriteFile(filepath.Join(ws.Root, "sources.sql"), []byte(tt.sources), 0o644); err != nil {
				t.Fatal(err)
			}
			err = s.Restart(context.Background())
			check(t, tt.secret, tt.want, log2.String(), err)
		})
	}
}
