// Package lineout writes output from several processes and goroutines onto
// one writer, whole lines at a time, so lines never interleave.
package lineout

import (
	"bytes"
	"io"
	"sync"
)

// Sink serializes writes onto w. Each Write reaches w in one piece, so a
// caller that writes whole lines gets whole lines out.
type Sink struct {
	mu sync.Mutex
	w  io.Writer
}

// NewSink returns a Sink writing to w.
func NewSink(w io.Writer) *Sink { return &Sink{w: w} }

// Write writes b to the underlying writer under the lock. Errors are
// dropped: a broken terminal must not stop a run.
func (s *Sink) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _ = s.w.Write(b)
	return len(b), nil
}

// Prefixer buffers a process's output and hands complete lines, each with
// a prefix, to a Sink. It is safe for concurrent use.
type Prefixer struct {
	sink   *Sink
	prefix string
	mu     sync.Mutex
	buf    []byte
}

// NewPrefixer returns a Prefixer writing to sink.
func NewPrefixer(sink *Sink, prefix string) *Prefixer {
	return &Prefixer{sink: sink, prefix: prefix}
}

func (p *Prefixer) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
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
func (p *Prefixer) Flush() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.buf) > 0 {
		p.emit(append(p.buf, '\n'))
		p.buf = nil
	}
}

func (p *Prefixer) emit(line []byte) {
	out := make([]byte, 0, len(p.prefix)+len(line))
	out = append(out, p.prefix...)
	out = append(out, line...)
	_, _ = p.sink.Write(out)
}
