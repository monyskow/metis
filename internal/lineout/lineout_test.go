package lineout

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

func TestPrefixer(t *testing.T) {
	tests := []struct {
		name   string
		writes []string
		want   string
	}{
		{"complete line", []string{"a\n"}, "[x] a\n"},
		{"split across writes", []string{"he", "llo\nwor", "ld\n"}, "[x] hello\n[x] world\n"},
		{"several lines in one write", []string{"a\nb\nc\n"}, "[x] a\n[x] b\n[x] c\n"},
		{"trailing partial flushed", []string{"a\nb"}, "[x] a\n[x] b\n"},
		{"empty line kept", []string{"a\n\nb\n"}, "[x] a\n[x] \n[x] b\n"},
		{"nothing", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			p := NewPrefixer(NewSink(&buf), "[x] ")
			for _, w := range tt.writes {
				n, err := p.Write([]byte(w))
				if err != nil || n != len(w) {
					t.Fatalf("Write = %d, %v", n, err)
				}
			}
			p.Flush()
			if buf.String() != tt.want {
				t.Errorf("got %q, want %q", buf.String(), tt.want)
			}
			p.Flush() // second flush must not repeat output
			if buf.String() != tt.want {
				t.Errorf("second Flush changed output: %q", buf.String())
			}
		})
	}
}

// A partial line from one writer must not get another writer's line in the
// middle of it.
func TestPrefixerDoesNotSplitLines(t *testing.T) {
	var buf bytes.Buffer
	sink := NewSink(&buf)
	p := NewPrefixer(sink, "duckdb: ")
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = p.Write([]byte("hal"))
			_, _ = p.Write([]byte("f line\n"))
		}()
		go func() {
			defer wg.Done()
			_, _ = sink.Write([]byte("metis: own line\n"))
		}()
	}
	wg.Wait()
	for _, line := range strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n") {
		if line != "metis: own line" && !strings.HasPrefix(line, "duckdb: ") {
			t.Fatalf("broken line %q", line)
		}
	}
}
