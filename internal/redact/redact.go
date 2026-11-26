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
package redact

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	beginPrefix = "metis: hide begin "
	endMarker   = "metis: hide end"
)

// Hidden replaces a string literal of a hidden file in the output.
const Hidden = "<hidden>"

// MinLiteral is the shortest string literal that is hidden. Shorter ones
// (empty strings, single letters, short codes) would garble unrelated text.
const MinLiteral = 4

// File is a file whose text must not show in engine output. Label names it
// in the placeholder, for example "sources.sql"; Path is where it is read
// from, to find its string literals.
type File struct {
	Label string
	Path  string
}

// Wrap returns stdin, the engine input that runs a file (usually a .read
// line), between the marker lines for label. Each marker goes to stdout and
// to stderr; the output is left on stdout afterwards, so a file that changes
// .output does not keep it past its own end.
func Wrap(label, stdin string) string {
	begin := beginPrefix + clean(label)
	return printBoth(begin) + stdin + printBoth(endMarker)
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
// literals. It is read once; make a new one when the files may have changed
// (serve does on every engine start).
type Hider struct {
	literals map[string][]string // label -> literals, longest first
}

// New reads files. A file that cannot be read still gets its LINE text
// hidden; only its literals are unknown.
func New(files ...File) *Hider {
	h := &Hider{literals: map[string][]string{}}
	for _, f := range files {
		var lits []string
		if b, err := os.ReadFile(f.Path); err == nil {
			lits = Literals(string(b))
		}
		h.literals[clean(f.Label)] = lits
	}
	return h
}

// Literals returns the contents of the quoted strings in sql: '...' literals
// and "..." identifiers (DuckDB takes both as secret values), each line of a
// multi-line one on its own, at least MinLiteral bytes long, longest first.
// Comments are skipped, so an apostrophe in one does not throw off the scan.
func Literals(sql string) []string {
	seen := map[string]bool{}
	add := func(s string) {
		for _, l := range strings.Split(s, "\n") {
			l = strings.TrimSuffix(l, "\r")
			if len(l) >= MinLiteral {
				seen[l] = true
			}
		}
	}
	for i := 0; i < len(sql); i++ {
		switch c := sql[i]; {
		case c == '-' && strings.HasPrefix(sql[i:], "--"):
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				i = len(sql)
			} else {
				i += j
			}
		case c == '/' && strings.HasPrefix(sql[i:], "/*"):
			j := strings.Index(sql[i+2:], "*/")
			if j < 0 {
				i = len(sql)
			} else {
				i += 2 + j + 1
			}
		case c == '\'' || c == '"':
			// A doubled quote inside is an escaped quote.
			var sb strings.Builder
			j := i + 1
			for ; j < len(sql); j++ {
				if sql[j] == c {
					if j+1 < len(sql) && sql[j+1] == c {
						sb.WriteByte(c)
						j++
						continue
					}
					break
				}
				sb.WriteByte(sql[j])
			}
			add(sb.String())
			// DuckDB prints a literal with its quotes doubled, as in the
			// file, in some errors.
			add(strings.ReplaceAll(sb.String(), string(c), string(c)+string(c)))
			i = j
		}
	}
	out := make([]string, 0, len(seen))
	for l := range seen {
		out = append(out, l)
	}
	sort.Slice(out, func(a, b int) bool {
		if len(out[a]) != len(out[b]) {
			return len(out[a]) > len(out[b])
		}
		return out[a] < out[b]
	})
	return out
}

// Writer passes engine output on to w line by line. Between the markers of
// a file (see Wrap) it replaces the source text DuckDB quotes in errors
// ("LINE n: ..." and the caret line under it) with a placeholder that keeps
// the line number, and the file's string literals with Hidden. It drops the
// marker lines. Every other line passes unchanged. Call Flush when the
// engine has exited, for a last line without a newline.
type Writer struct {
	h *Hider
	w io.Writer

	mu     sync.Mutex
	buf    []byte
	active bool   // between a begin and an end marker
	label  string // of the active file
	caret  bool   // the previous line was a hidden LINE line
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
	return len(b), nil
}

// Flush writes a last line without a newline, if any.
func (r *Writer) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.buf) > 0 {
		r.line(r.buf)
		r.buf = nil
	}
}

var lineRE = regexp.MustCompile(`^LINE (\d+):`)

// line handles one line, with its line ending if it has one.
func (r *Writer) line(b []byte) {
	text := string(b)
	eol := ""
	switch {
	case strings.HasSuffix(text, "\r\n"):
		text, eol = text[:len(text)-2], "\r\n"
	case strings.HasSuffix(text, "\n"):
		text, eol = text[:len(text)-1], "\n"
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
	case !r.active:
		r.write(b)
		return
	case caret && isCaret(text):
		return
	}
	if m := lineRE.FindStringSubmatch(text); m != nil {
		r.caret = true
		r.write([]byte("LINE " + m[1] + ": <" + r.label + " text hidden>" + eol))
		return
	}
	for _, l := range r.h.literals[r.label] {
		text = strings.ReplaceAll(text, l, Hidden)
	}
	r.write([]byte(text + eol))
}

func (r *Writer) write(b []byte) { _, _ = r.w.Write(b) }

// isCaret reports whether s is the line DuckDB prints under a quoted
// statement line: spaces and at least one '^'.
func isCaret(s string) bool {
	return strings.Contains(s, "^") && strings.Trim(s, " ^\t") == ""
}
