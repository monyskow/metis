package runner

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

var regexpLog = regexp.MustCompile(`^logs/run-\d{8}-\d{6}(-\d+)?\.log$`)

func TestPrefixWriter(t *testing.T) {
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
			p := &prefixWriter{sink: &sink{w: &buf}, prefix: "[x] "}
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

func TestSinkLogf(t *testing.T) {
	var buf bytes.Buffer
	s := &sink{w: &buf}
	s.logf("stage %d", 10)
	if ok, _ := regexp.MatchString(`^\d\d:\d\d:\d\d metis: stage 10\n$`, buf.String()); !ok {
		t.Errorf("got %q", buf.String())
	}
	if strings.Count(buf.String(), "\n") != 1 {
		t.Errorf("want one line, got %q", buf.String())
	}
}
