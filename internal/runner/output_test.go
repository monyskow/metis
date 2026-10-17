package runner

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/monyskow/metis/internal/lineout"
)

var regexpLog = regexp.MustCompile(`^logs/run-\d{8}-\d{6}(-\d+)?\.log$`)

func TestSinkLogf(t *testing.T) {
	var buf bytes.Buffer
	s := sink{lineout.NewSink(&buf)}
	s.logf("stage %d", 10)
	if ok, _ := regexp.MatchString(`^\d\d:\d\d:\d\d metis: stage 10\n$`, buf.String()); !ok {
		t.Errorf("got %q", buf.String())
	}
	if strings.Count(buf.String(), "\n") != 1 {
		t.Errorf("want one line, got %q", buf.String())
	}
}
