package runner

import (
	"bytes"
	"fmt"
	"io"
	"sync"
	"time"
)

// sink serializes whole lines from concurrent scripts onto one writer.
type sink struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *sink) line(b []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.w.Write(b)
}

// logf writes a metis line with a timestamp.
func (s *sink) logf(format string, args ...any) {
	s.line([]byte(time.Now().Format("15:04:05") + " metis: " + fmt.Sprintf(format, args...) + "\n"))
}

// prefixWriter buffers a process's output and hands complete lines, each with
// a prefix, to the sink, so lines from parallel scripts never interleave.
type prefixWriter struct {
	sink   *sink
	prefix string
	buf    []byte
}

func (p *prefixWriter) Write(b []byte) (int, error) {
	p.buf = append(p.buf, b...)
	for {
		i := bytes.IndexByte(p.buf, '\n')
		if i < 0 {
			break
		}
		p.emit(p.buf[:i+1])
		p.buf = p.buf[i+1:]
	}
	return len(b), nil
}

// Flush writes a trailing partial line, if any.
func (p *prefixWriter) Flush() {
	if len(p.buf) > 0 {
		p.emit(append(p.buf, '\n'))
		p.buf = nil
	}
}

func (p *prefixWriter) emit(line []byte) {
	out := make([]byte, 0, len(p.prefix)+len(line))
	out = append(out, p.prefix...)
	out = append(out, line...)
	p.sink.line(out)
}
