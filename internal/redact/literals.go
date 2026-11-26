package redact

import (
	"sort"
	"strconv"
	"strings"
)

// MinLiteral is the shortest string literal that is hidden, in bytes.
// Shorter ones (empty strings, single letters, short codes) would garble
// unrelated text.
const MinLiteral = 4

// Literals returns the string values written in sql, the way DuckDB may
// print them back: the contents of '...' strings (with ” as a quote),
// E'...' strings (raw and with the backslash escapes resolved), $$...$$
// and $tag$...$tag$ strings, and "..." identifiers, which DuckDB also takes
// as secret values. Each line of a multi-line value is a value of its own.
// Values shorter than MinLiteral bytes are left out; the rest come longest
// first. Line and block comments (nested, as DuckDB allows) are skipped, so
// a quote in a comment does not throw off the pairing. An unterminated
// string or comment runs to the end of sql.
func Literals(sql string) []string {
	seen := map[string]bool{}
	add := func(s string) {
		for l := range strings.SplitSeq(s, "\n") {
			l = strings.TrimSuffix(l, "\r")
			if len(l) >= MinLiteral {
				seen[l] = true
			}
		}
	}
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				return sorted(seen)
			}
			i += j + 1
		case strings.HasPrefix(sql[i:], "/*"):
			i = skipBlockComment(sql, i)
		case (c == 'E' || c == 'e') && i+1 < len(sql) && sql[i+1] == '\'' && !identBefore(sql, i):
			raw, val, end := escapeString(sql, i+2)
			add(raw)
			add(val)
			i = end
		case c == '\'' || c == '"':
			raw, end := quoted(sql, i+1, c)
			// Errors print the value with single quotes, or the token as
			// written, with its quotes doubled.
			add(strings.ReplaceAll(raw, string(c)+string(c), string(c)))
			add(raw)
			i = end
		case c == '$' && !identBefore(sql, i):
			if tag, ok := dollarTag(sql, i); ok {
				body := sql[i+len(tag):]
				j := strings.Index(body, tag)
				if j < 0 {
					add(body)
					return sorted(seen)
				}
				add(body[:j])
				i += 2*len(tag) + j
				continue
			}
			i++
		default:
			i++
		}
	}
	return sorted(seen)
}

func sorted(seen map[string]bool) []string {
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

// skipBlockComment returns the index after the comment that starts at i.
func skipBlockComment(sql string, i int) int {
	depth := 0
	for i < len(sql) {
		switch {
		case strings.HasPrefix(sql[i:], "/*"):
			depth++
			i += 2
		case strings.HasPrefix(sql[i:], "*/"):
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

// quoted reads a string quoted with q whose contents start at i, with a
// doubled q standing for one. It returns the contents as written and the
// index after the closing quote.
func quoted(sql string, i int, q byte) (raw string, end int) {
	start := i
	for i < len(sql) {
		if sql[i] == q {
			if i+1 < len(sql) && sql[i+1] == q {
				i += 2
				continue
			}
			return sql[start:i], i + 1
		}
		i++
	}
	return sql[start:], i
}

// escapeString reads an E'...' string whose contents start at i. It returns
// the contents as written, the value with the escapes resolved, and the
// index after the closing quote.
func escapeString(sql string, i int) (raw, val string, end int) {
	start := i
	var b strings.Builder
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'' && i+1 < len(sql) && sql[i+1] == '\'':
			b.WriteByte('\'')
			i += 2
		case c == '\'':
			return sql[start:i], b.String(), i + 1
		case c == '\\' && i+1 < len(sql):
			n := unescape(&b, sql[i+1:])
			i += 1 + n
		default:
			b.WriteByte(c)
			i++
		}
	}
	return sql[start:], b.String(), i
}

// unescape writes the value of the escape whose text (after the backslash)
// starts s and returns how many bytes of s it used. The escapes are those
// DuckDB 2.0.1 resolves: \b \f \n \r \t, \ooo octal, \xHH, \uXXXX,
// \UXXXXXXXX; any other character stands for itself.
func unescape(b *strings.Builder, s string) int {
	simple := map[byte]byte{'b': '\b', 'f': '\f', 'n': '\n', 'r': '\r', 't': '\t'}
	if v, ok := simple[s[0]]; ok {
		b.WriteByte(v)
		return 1
	}
	digits := func(max int, ok func(byte) bool) string {
		n := 0
		for n < max && n < len(s)-1 && ok(s[1+n]) {
			n++
		}
		return s[1 : 1+n]
	}
	isHex := func(c byte) bool { return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }
	switch s[0] {
	case 'x', 'u', 'U':
		max := map[byte]int{'x': 2, 'u': 4, 'U': 8}[s[0]]
		if h := digits(max, isHex); h != "" {
			v, _ := strconv.ParseUint(h, 16, 32)
			if s[0] == 'x' {
				b.WriteByte(byte(v))
			} else {
				b.WriteRune(rune(v))
			}
			return 1 + len(h)
		}
	}
	if s[0] >= '0' && s[0] <= '7' {
		n := 1
		for n < 3 && n < len(s) && s[n] >= '0' && s[n] <= '7' {
			n++
		}
		v, _ := strconv.ParseUint(s[:n], 8, 32)
		b.WriteByte(byte(v))
		return n
	}
	b.WriteByte(s[0])
	return 1
}

// dollarTag returns the opening tag ($$ or $name$) of a dollar-quoted
// string at i.
func dollarTag(sql string, i int) (string, bool) {
	j := i + 1
	for j < len(sql) && sql[j] != '$' {
		c := sql[j]
		ok := c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80 ||
			(j > i+1 && c >= '0' && c <= '9')
		if !ok {
			return "", false
		}
		j++
	}
	if j >= len(sql) {
		return "", false
	}
	return sql[i : j+1], true
}

// identBefore reports whether the byte before i belongs to an identifier
// or number, so that sql[i] continues it (a$b$, 1e'...' is not E'...').
func identBefore(sql string, i int) bool {
	return i > 0 && (wordByte(sql[i-1]) || sql[i-1] == '$')
}

// wordByte reports whether c can be part of a word: ASCII letters, digits,
// '_', and every byte of a non-ASCII UTF-8 character.
func wordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}
