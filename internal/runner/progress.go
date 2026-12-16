package runner

import (
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/monyskow/metis/internal/workspace"
)

// defaultProgressEvery is how often the progress line is redrawn, and how
// long a stage runs before the first one appears.
const defaultProgressEvery = 2 * time.Second

// progress draws one line about the running stage on a terminal: the bytes
// written under data/ since the stage started and the elapsed time.
//
// DuckDB cannot report rows written while a COPY runs, and metis does not
// parse SQL, so the line is measured from outside: by walking data/.
//
// The line ends without a newline and is redrawn in place with "\r". Normal
// output goes through clearingWriter, which wipes the line first, so a line
// of script output never starts in the middle of the progress text.
type progress struct {
	mu    sync.Mutex
	w     io.Writer
	every time.Duration
	shown int // width of the line on screen; 0 when none is shown
}

// newProgress returns the progress line for a run, or nil when
// opt.Progress is nil.
func newProgress(opt Options) *progress {
	if opt.Progress == nil {
		return nil
	}
	every := opt.progressEvery
	if every <= 0 {
		every = defaultProgressEvery
	}
	return &progress{w: opt.Progress, every: every}
}

// wrap returns out behind a clearingWriter, or out itself when there is no
// progress line.
func (p *progress) wrap(out io.Writer) io.Writer {
	if p == nil {
		return out
	}
	return clearingWriter{p: p, out: out}
}

// draw replaces the line on screen with text. Spaces pad it to the width of
// the previous line, so no characters of a longer line are left over.
//
// Write errors are dropped, as in lineout.Sink: a broken terminal must not
// stop a run.
func (p *progress) draw(text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pad := max(p.shown-len(text), 0)
	_, _ = io.WriteString(p.w, "\r"+text+strings.Repeat(" ", pad))
	p.shown = len(text)
}

// clear wipes the line, if one is shown.
func (p *progress) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clearLocked()
}

// clearLocked overwrites the line with spaces instead of an ANSI erase code,
// which a Windows console without VT mode would print as text.
func (p *progress) clearLocked() {
	if p.shown == 0 {
		return
	}
	_, _ = io.WriteString(p.w, "\r"+strings.Repeat(" ", p.shown)+"\r")
	p.shown = 0
}

// watch redraws the line for stage every p.every until the returned stop is
// called. stop waits for the goroutine and clears the line. baseline is the
// snapshot of data/ at the start of the stage; nil means it is taken now.
func (p *progress) watch(stage int, start time.Time, baseline workspace.Snapshot,
	walk func() (workspace.Snapshot, error)) (stop func()) {
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var baselineErr error
		if baseline == nil {
			baseline, baselineErr = walk()
		}
		ticker := time.NewTicker(p.every)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case now := <-ticker.C:
				p.draw(progressText(stage, now.Sub(start), baseline, baselineErr, walk))
			}
		}
	}()
	return func() {
		close(done)
		wg.Wait()
		p.clear()
	}
}

// progressText is the line for stage after elapsed time. A failed walk of
// data/ is shown on the line: the bytes are then unknown, not zero.
func progressText(stage int, elapsed time.Duration, baseline workspace.Snapshot,
	baselineErr error, walk func() (workspace.Snapshot, error)) string {
	prefix := fmt.Sprintf("stage %d: ", stage)
	suffix := ", " + formatElapsed(elapsed) + " elapsed"
	if baselineErr != nil {
		return prefix + "data/ not readable" + suffix
	}
	now, err := walk()
	if err != nil {
		return prefix + "data/ not readable" + suffix
	}
	return prefix + formatBytes(bytesWritten(baseline, now)) + " written" + suffix
}

// bytesWritten is how many bytes the files under data/ that were written
// between before and after hold. A new file, or one whose size or mtime
// changed, counts with its full current size: a daily rerun that overwrites
// last night's files must not show 0 B. Counting only growth would. A file
// left alone or removed counts zero. A database file in data/ that gets a
// small insert counts in full too; a walk sees sizes, not which bytes
// changed.
func bytesWritten(before, after workspace.Snapshot) int64 {
	var total int64
	for path, fi := range after {
		if old, ok := before[path]; ok && old == fi {
			continue
		}
		total += fi.Size
	}
	return total
}

// formatBytes shows n like the -max-memory flag of metis serve: KB, MB and
// GB count in 1000s.
func formatBytes(n int64) string {
	units := []struct {
		name string
		size float64
	}{{"TB", 1e12}, {"GB", 1e9}, {"MB", 1e6}, {"KB", 1e3}}
	for _, u := range units {
		if float64(n) >= u.size {
			return fmt.Sprintf("%.1f %s", float64(n)/u.size, u.name)
		}
	}
	return fmt.Sprintf("%d B", n)
}

// formatElapsed shows d as m:ss, or h:mm:ss from one hour on.
func formatElapsed(d time.Duration) string {
	secs := int64(d / time.Second)
	h, m, s := secs/3600, secs/60%60, secs%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// clearingWriter writes normal output to out after wiping the progress
// line. It holds the progress lock while writing, so a redraw cannot land
// in the middle of the output.
type clearingWriter struct {
	p   *progress
	out io.Writer
}

func (c clearingWriter) Write(b []byte) (int, error) {
	c.p.mu.Lock()
	defer c.p.mu.Unlock()
	c.p.clearLocked()
	return c.out.Write(b)
}
