// Package redact keeps the text of SQL files that may hold credentials, such
// as sources.sql, out of the engine's output.
//
// DuckDB quotes the failing line of a statement in its errors ("LINE 4: ...",
// with a caret line under it), and some errors repeat a string literal, such
// as a connection string an ATTACH could not use. The engine's stdin wraps
// the .read of such a file in marker lines (Wrap), and a Writer in front of
// the engine's stdout and stderr hides that text while the file runs.
//
// The markers are printed on stdout and on stderr, so each stream knows on
// its own where the file starts and ends, even when the two are read by
// separate goroutines. With -bail, a failing file ends the engine before the
// end marker, so the rest of the output stays hidden too.
//
// The values of secrets the engine gets in its environment (see
// internal/secret) are hidden everywhere, with or without markers.
package redact

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
)

const (
	beginPrefix = "metis: hide begin "
	endMarker   = "metis: hide end"
)

// Hidden replaces a string literal of a hidden file in the output.
const Hidden = "<hidden>"

// MaxLine is how much of a line without a newline a Writer holds back, past
// the longest literal it looks for. Beyond that it passes the line on in
// pieces, still hidden.
const MaxLine = 8 << 10

// File is a file whose text must not show in engine output. Label names it
// in the placeholder, for example "sources.sql"; Path is where it is read
// from, to find its string literals.
type File struct {
	Label string
	Path  string
}

// Wrap returns stdin, the engine input that runs a file (usually a .read
// line), between the marker lines for label. Each marker goes to stdout and
// to stderr. Output is set back to stdout before the end marker, so that a
// file which leaves .output or .once pointing at a file cannot swallow the
// marker, and after it, so the setting does not outlast the file.
func Wrap(label, stdin string) string {
	begin := beginPrefix + clean(label)
	return printBoth(begin) + stdin + ".output\n" + printBoth(endMarker)
}

func printBoth(marker string) string {
	return ".print " + marker + "\n" +
		".output stderr\n" +
		".print " + marker + "\n" +
		".output\n"
}

// clean keeps a label printable by .print as one word.
func clean(label string) string {
	b := []byte(label)
	for i, c := range b {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-'
		if !ok {
			b[i] = '_'
		}
	}
	if len(b) == 0 {
		return "file"
	}
	return string(b)
}

// Hider holds what to hide for a set of files: their labels and string
// literals. It reads the files once; make a new one right before each
// engine starts, as the files may have changed.
type Hider struct {
	literals map[string][]string // label -> literals, longest first
	values   []pattern           // WithValues, longest first
	keep     map[string]bool     // Keep
}

// Keep makes lines equal to one of lines pass unchanged outside the
// markers, even when a value of WithValues is part of them: a caller's
// own marker lines, fixed text that a short value must not cut apart. It
// returns h.
func (h *Hider) Keep(lines ...string) *Hider {
	if h.keep == nil {
		h.keep = map[string]bool{}
	}
	for _, l := range lines {
		h.keep[l] = true
	}
	return h
}

// pattern is a string to hide. A word pattern is hidden only as a whole
// word (see Writer).
type pattern struct {
	s    string
	word bool
}

// MinValue is the shortest line of a WithValues value that is hidden, in
// bytes. Hidden inside words and on every line, a shorter one ("x", "1")
// would cut all output apart.
const MinValue = 4

// valueLines returns the lines of v that WithValues hides, and whether v
// has a line that is not blank but shorter than MinValue, which is shown.
// A line of spaces and tabs only is never hidden.
func valueLines(v string) (lines []string, short bool) {
	for l := range strings.SplitSeq(v, "\n") {
		l = strings.TrimSuffix(l, "\r")
		switch {
		case strings.TrimSpace(l) == "":
		case len(l) < MinValue:
			short = true
		default:
			lines = append(lines, l)
		}
	}
	return lines, short
}

// ShortValue reports whether some of v would show in output: a line that
// is not blank but shorter than MinValue bytes.
func ShortValue(v string) bool {
	_, short := valueLines(v)
	return short
}

// WithValues adds values hidden everywhere in the output, also outside the
// markers and inside words: the values of secrets, which the engine gets
// in its environment and a script may print. Each line of a value is
// hidden on its own, when it is MinValue bytes or longer and not blank.
// It returns h.
func (h *Hider) WithValues(values ...string) *Hider {
	seen := map[string]bool{}
	for _, p := range h.values {
		seen[p.s] = true
	}
	for _, v := range values {
		lines, _ := valueLines(v)
		for _, l := range lines {
			seen[l] = true
		}
	}
	h.values = h.values[:0]
	for _, s := range sorted(seen) {
		h.values = append(h.values, pattern{s: s})
	}
	return h
}

// patterns returns what to hide while label runs ("" outside the
// markers): the values, and the label's literals, longest first.
func (h *Hider) patterns(label string, active bool) []pattern {
	if !active {
		return h.values
	}
	lits := h.literals[label]
	out := make([]pattern, 0, len(h.values)+len(lits))
	out = append(out, h.values...)
	for _, l := range lits {
		out = append(out, pattern{s: l, word: isWord(l)})
	}
	slices.SortStableFunc(out, func(a, b pattern) int { return len(b.s) - len(a.s) })
	return out
}

// New reads files. A file that cannot be read still gets its LINE text
// hidden; only its literals are unknown. Files whose labels are the same
// once made printable (see Wrap) share their literals, so each one's are
// hidden while either runs.
func New(files ...File) *Hider {
	h := &Hider{literals: map[string][]string{}}
	seen := map[string]map[string]bool{}
	for _, f := range files {
		label := clean(f.Label)
		if seen[label] == nil {
			seen[label] = map[string]bool{}
		}
		if b, err := os.ReadFile(f.Path); err == nil {
			for _, l := range Literals(string(b)) {
				seen[label][l] = true
			}
		}
	}
	for label, lits := range seen {
		h.literals[label] = sorted(lits)
	}
	return h
}

// With adds the literals and values of o to h, so text is hidden when
// either would hide it: for files read at two moments, which may have
// changed in between. It returns h.
func (h *Hider) With(o *Hider) *Hider {
	for label, lits := range o.literals {
		seen := map[string]bool{}
		for _, l := range h.literals[label] {
			seen[l] = true
		}
		for _, l := range lits {
			seen[l] = true
		}
		h.literals[label] = sorted(seen)
	}
	values := make([]string, 0, len(o.values))
	for _, p := range o.values {
		values = append(values, p.s)
	}
	return h.WithValues(values...)
}

// Text returns s with the values of WithValues and the string literals of
// every file of New replaced by Hidden, wherever they are: no markers are
// involved. It is for text that leaves the workspace in another form, such
// as a script copied into a Parquet file.
func (h *Hider) Text(s string) string {
	seen := map[string]bool{}
	var pats []pattern
	for _, lits := range h.literals {
		for _, l := range lits {
			if !seen[l] {
				seen[l] = true
				pats = append(pats, pattern{s: l, word: isWord(l)})
			}
		}
	}
	pats = append(pats, h.values...)
	slices.SortStableFunc(pats, func(a, b pattern) int { return len(b.s) - len(a.s) })
	out, _ := hide(s, pats, 0, true)
	return string(out)
}

// Writer passes engine output on to w line by line. Between the markers of
// a file (see Wrap) it replaces the source text DuckDB quotes in errors
// ("LINE n: ..." and the caret line under it) with a placeholder that keeps
// the line number, and the file's string literals with Hidden. A literal
// that is a single word is hidden only as a whole word: 'admin' stays in
// "administrator", but not in "user=admin;". A literal with any other byte
// ('host=db password=x', 'pw:!') is hidden wherever it shows. It drops the marker
// lines. The values given to WithValues are hidden on every line, in and
// outside the markers. Every other line passes unchanged. Call Flush when
// the engine has exited, for a last line without a newline.
type Writer struct {
	h *Hider
	w io.Writer

	mu     sync.Mutex
	buf    []byte
	active bool   // between a begin and an end marker
	label  string // of the active file
	caret  bool   // the previous line was a hidden LINE line
	mid    bool   // part of the current line has been passed on
	drop   bool   // the rest of the current line is hidden
	prev   byte   // last byte passed on of the current line, when mid

	cache       []pattern // pats for cacheLabel and cacheActive
	cacheLabel  string
	cacheActive bool
}

// Writer returns a Writer writing to w. Use one per stream: it keeps state
// between lines.
func (h *Hider) Writer(w io.Writer) *Writer { return &Writer{h: h, w: w} }

func (r *Writer) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, b...)
	for {
		i := bytes.IndexByte(r.buf, '\n')
		if i < 0 {
			break
		}
		r.line(r.buf[:i+1])
		r.buf = r.buf[i+1:]
	}
	r.partial()
	return len(b), nil
}

// Flush writes a last line without a newline, if any.
func (r *Writer) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) > 0 {
		r.line(r.buf)
	}
	r.buf = nil
}

var lineRE = regexp.MustCompile(`^LINE (\d+):`)

// pats returns what to hide now: the values, and while a file runs its
// literals too.
func (r *Writer) pats() []pattern {
	if r.cache == nil || r.cacheLabel != r.label || r.cacheActive != r.active {
		r.cache, r.cacheLabel, r.cacheActive = r.h.patterns(r.label, r.active), r.label, r.active
	}
	return r.cache
}

// line handles the end of a line, with its line ending if it has one.
func (r *Writer) line(b []byte) {
	text, eol := splitEOL(b)
	if r.mid {
		// The rest of a line partial already passed on in part.
		drop, prev := r.drop, r.prev
		r.mid, r.drop, r.prev = false, false, 0
		if drop {
			r.write([]byte(eol))
			r.caret = true // a hidden LINE line: its caret line follows
			return
		}
		out, _ := hide(text, r.pats(), prev, true)
		r.write(append(out, eol...))
		return
	}
	caret := r.caret
	r.caret = false
	switch {
	case text == endMarker:
		r.active, r.label = false, ""
		return
	case strings.HasPrefix(text, beginPrefix):
		r.active, r.label = true, strings.TrimPrefix(text, beginPrefix)
		return
	case !r.active && r.h.keep[text]:
		r.write(b)
		return
	case !r.active:
		out, _ := hide(text, r.pats(), 0, true)
		r.write(append(out, eol...))
		return
	case caret && isCaret(text):
		return
	}
	if m := lineRE.FindStringSubmatch(text); m != nil {
		r.caret = true
		r.write([]byte(r.placeholder(m[1]) + eol))
		return
	}
	out, _ := hide(text, r.pats(), 0, true)
	r.write(append(out, eol...))
}

// partial passes on the start of a line that has grown past MaxLine without
// a newline, keeping back enough to recognise a literal or value that goes
// on in the next write.
func (r *Writer) partial() {
	keep := 1
	if p := r.pats(); len(p) > 0 {
		keep = len(p[0].s) + 1 // longest, and the byte after it
	}
	if len(r.buf) <= MaxLine+keep {
		return
	}
	if !r.mid {
		// The start of the line: it is no marker or caret line, that long.
		r.caret = false
		if r.active {
			if m := lineRE.FindSubmatch(r.buf); m != nil {
				r.write([]byte(r.placeholder(string(m[1]))))
				r.mid, r.drop, r.buf = true, true, r.buf[:0]
				return
			}
		}
	}
	switch {
	case r.drop:
		r.buf = r.buf[:0]
	case len(r.pats()) == 0:
		r.write(r.buf)
		r.prev = r.buf[len(r.buf)-1]
		r.buf = r.buf[:0]
	default:
		out, n := hide(string(r.buf), r.pats(), r.prev, false)
		r.write(out)
		if n > 0 {
			r.prev = r.buf[n-1]
		}
		r.buf = append(r.buf[:0], r.buf[n:]...)
	}
	r.mid = true
}

func (r *Writer) placeholder(n string) string {
	return "LINE " + n + ": <" + r.label + " text hidden>"
}

// hide replaces the patterns in text, leftmost and longest first (see
// match). prev is the byte before text
// (0 at the start of a line). With final, text ends the line; without, it
// stops before the last len(longest pattern)+1 bytes, which may still
// become part of a match, and returns how many bytes of text it used.
func hide(text string, pats []pattern, prev byte, final bool) ([]byte, int) {
	if final && len(pats) == 0 {
		return []byte(text), len(text)
	}
	limit := len(text)
	if !final {
		keep := 1
		if len(pats) > 0 {
			keep = len(pats[0].s) + 1
		}
		limit = max(len(text)-keep, 0)
	}
	out := make([]byte, 0, len(text))
	i := 0
	for i < limit {
		before := prev
		if i > 0 {
			before = text[i-1]
		}
		n := match(text, i, pats, before)
		if n > 0 {
			out = append(out, Hidden...)
			i += n
			continue
		}
		out = append(out, text[i])
		i++
	}
	return out, i
}

// match returns the length of the longest pattern at text[i], or 0. A word
// pattern must not continue a longer word on either side; any other
// pattern matches anywhere.
func match(text string, i int, pats []pattern, before byte) int {
	for _, p := range pats {
		if !strings.HasPrefix(text[i:], p.s) {
			continue
		}
		if p.word {
			if before != 0 && wordByte(before) {
				continue
			}
			if end := i + len(p.s); end < len(text) && wordByte(text[end]) {
				continue
			}
		}
		return len(p.s)
	}
	return 0
}

// isWord reports whether s has only word bytes.
func isWord(s string) bool {
	for i := 0; i < len(s); i++ {
		if !wordByte(s[i]) {
			return false
		}
	}
	return true
}

func splitEOL(b []byte) (text, eol string) {
	s := string(b)
	switch {
	case strings.HasSuffix(s, "\r\n"):
		return s[:len(s)-2], "\r\n"
	case strings.HasSuffix(s, "\n"):
		return s[:len(s)-1], "\n"
	}
	return s, ""
}

func (r *Writer) write(b []byte) { _, _ = r.w.Write(b) }

// isCaret reports whether s is the line DuckDB prints under a quoted
// statement line: spaces and at least one '^'.
func isCaret(s string) bool {
	return strings.Contains(s, "^") && strings.Trim(s, " ^\t") == ""
}
