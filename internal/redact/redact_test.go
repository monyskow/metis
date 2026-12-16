package redact

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func hider(t *testing.T, label, sql string) *Hider {
	t.Helper()
	p := filepath.Join(t.TempDir(), "f.sql")
	if err := os.WriteFile(p, []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}
	return New(File{Label: label, Path: p})
}

// feed writes s to a Writer in small pieces, like a pipe would.
func feed(h *Hider, s string, chunk int) string {
	var out strings.Builder
	w := h.Writer(&out)
	for len(s) > 0 {
		n := min(chunk, len(s))
		_, _ = w.Write([]byte(s[:n]))
		s = s[n:]
	}
	w.Flush()
	return out.String()
}

func TestWriterHidesLineAndCaret(t *testing.T) {
	h := hider(t, "sources.sql", "CREATE SECRET s (TYPE postgres, USER admin, PASSWORD hunter2);\n")
	in := "before\n" +
		"metis: hide begin sources.sql\n" +
		"Binder Error: Secret Parameter cannot contain column names\n" +
		"\n" +
		"LINE 4:     USER admin, PASSWORD hunter2,\n" +
		"                                 ^^^^^^^\n" +
		"next\n"
	want := "before\n" +
		"Binder Error: Secret Parameter cannot contain column names\n" +
		"\n" +
		"LINE 4: <sources.sql text hidden>\n" +
		"next\n"
	for _, chunk := range []int{1, 3, 1000} {
		if got := feed(h, in, chunk); got != want {
			t.Errorf("chunk %d:\n got %q\nwant %q", chunk, got, want)
		}
	}
}

func TestWriterOnlyBetweenMarkers(t *testing.T) {
	h := hider(t, "sources.sql", "ATTACH 'host=db password=TOPSECRET' AS db;\n")
	in := "LINE 1: SELECT 'host=db password=TOPSECRET'\n" +
		"               ^\n" +
		"metis: hide begin sources.sql\n" +
		"metis: hide begin sources.sql\n" +
		"IO Error: Unable to connect to Postgres at \"host=db password=TOPSECRET\": refused\n" +
		"metis: hide end\n" +
		"metis: hide end\n" +
		"LINE 2: SELECT x\n" +
		"               ^\n"
	want := "LINE 1: SELECT 'host=db password=TOPSECRET'\n" +
		"               ^\n" +
		"IO Error: Unable to connect to Postgres at \"<hidden>\": refused\n" +
		"LINE 2: SELECT x\n" +
		"               ^\n"
	if got := feed(h, in, 7); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestWriterCRLFAndPartialLine(t *testing.T) {
	h := hider(t, "sources.dev.sql", "SET VARIABLE k = 'longsecret';")
	in := "metis: hide begin sources.dev.sql\r\n" +
		"LINE 3: SET VARIABLE k = 'longsecret' x;\r\n" +
		"                                      ^\r\n" +
		"Conversion Error: 'longsecret'"
	want := "LINE 3: <sources.dev.sql text hidden>\r\n" +
		"Conversion Error: '<hidden>'"
	if got := feed(h, in, 5); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestWriterKeepsNonCaretLineAfterLine(t *testing.T) {
	h := hider(t, "s", "")
	in := "metis: hide begin s\nLINE 1: x\nDid you mean \"y\"?\n"
	want := "LINE 1: <s text hidden>\nDid you mean \"y\"?\n"
	if got := feed(h, in, 100); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

// Two files whose labels clean to the same word ("a b.sql" and "a_b.sql")
// keep both sets of literals; a later one must not drop the first's. Each
// other file keeps its own.
func TestNewSharedLabelAndSeveralFiles(t *testing.T) {
	dir := t.TempDir()
	write := func(name, sql string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(sql), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	h := New(
		File{Label: "sources.sql", Path: write("sources.sql", "SET VARIABLE a = 'firstsecret';\n")},
		File{Label: "a b.sql", Path: write("a b.sql", "SET VARIABLE b = 'secondsecret';\n")},
		File{Label: "a_b.sql", Path: write("a_b.sql", "SET VARIABLE c = 'thirdsecret';\n")},
	)
	in := "metis: hide begin a_b.sql\n" +
		"Error: 'secondsecret' 'thirdsecret' 'firstsecret'\n" +
		"LINE 2: x\n" +
		"metis: hide end\n"
	want := "Error: '<hidden>' '<hidden>' 'firstsecret'\n" +
		"LINE 2: <a_b.sql text hidden>\n"
	if got := feed(h, in, 4); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestWriterUnreadableFile(t *testing.T) {
	h := New(File{Label: "sources.sql", Path: filepath.Join(t.TempDir(), "missing.sql")})
	in := "metis: hide begin sources.sql\nLINE 1: secret\n       ^\n"
	if got := feed(h, in, 100); got != "LINE 1: <sources.sql text hidden>\n" {
		t.Errorf("got %q", got)
	}
}

func TestLiterals(t *testing.T) {
	tests := []struct {
		name, sql string
		want      []string
	}{
		{"plain and doubled quotes", "ATTACH 'host=db password=it''s' AS a;",
			[]string{"host=db password=it''s", "host=db password=it's"}},
		{"identifier", `CREATE SECRET s (PASSWORD "dq_secret", USER 'abc', X '');`, []string{"dq_secret"}},
		{"multi-line", "SELECT 'line one\nline two';", []string{"line one", "line two"}},
		{"line comment", "-- don't trip on this\nSELECT 'after_comment';", []string{"after_comment"}},
		{"block comment", "/* it's */ SELECT 'after_block';", []string{"after_block"}},
		{"nested block comment", "/* a /* it's */ still ' */ SELECT 'after_nested';", []string{"after_nested"}},
		{"comment marks in a string", "SELECT '-- not /* a comment', 'next_one';",
			[]string{"-- not /* a comment", "next_one"}},
		{"escape string", `SELECT E'it\'s PW_e', 'host=db password=TOPSECRET';`,
			[]string{"host=db password=TOPSECRET", `it\'s PW_e`, "it's PW_e"}},
		{"escape string lower case and escapes", `SELECT e'a\x41\u0042\103\\d\zq';`,
			[]string{`a\x41\u0042\103\\d\zq`, `aABC\dzq`}},
		{"escape string with newline", `SELECT E'one_line\ntwo_line';`,
			[]string{`one_line\ntwo_line`, "one_line", "two_line"}},
		{"dollar", "SELECT $$it's PW_dollar$$, 'after_dollar';", []string{"it's PW_dollar", "after_dollar"}},
		{"dollar tag", "SELECT $tag$ x $$ PW_tag $tag$, 'after_tag';", []string{" x $$ PW_tag ", "after_tag"}},
		{"not a dollar quote", "SELECT $1, a$b$ FROM t WHERE x = 'after_param';", []string{"after_param"}},
		{"identifier ending in e", "SELECT name'it_is_quoted';", []string{"it_is_quoted"}},
		{"unterminated", "SELECT 'never closed", []string{"never closed"}},
		{"short", "SELECT 'abc', $$xy$$;", []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Literals(tt.sql); !slices.Equal(got, tt.want) {
				t.Errorf("got %q\nwant %q", got, tt.want)
			}
		})
	}
}

func TestWriterBoundaries(t *testing.T) {
	h := hider(t, "s", "CREATE SECRET x (TYPE 'postgres', USER 'admin', PASSWORD 'pw:!');")
	in := "metis: hide begin s\n" +
		"user admin is not an administrator; user=admin;\n" +
		"Secret type \"postgres\" with provider config\n" +
		"password 'pw:!' and xpw:!x\n"
	// A one-word literal is hidden as a whole word only, even a harmless
	// one like 'postgres'; one with other bytes everywhere.
	want := "user <hidden> is not an administrator; user=<hidden>;\n" +
		"Secret type \"<hidden>\" with provider config\n" +
		"password '<hidden>' and x<hidden>x\n"
	if got := feed(h, in, 4); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestWriterLongLine(t *testing.T) {
	secret := "host=db password=TOPSECRET"
	h := hider(t, "s", "ATTACH '"+secret+"';")
	long := strings.Repeat("x ", MaxLine)
	// The literal lands on every offset around the points where the
	// Writer passes on part of the line.
	var in, want strings.Builder
	in.WriteString("metis: hide begin s\n")
	for k := range 40 {
		pad := strings.Repeat(" ", k)
		in.WriteString(long + pad + secret + " " + long + "\n")
		want.WriteString(long + pad + Hidden + " " + long + "\n")
	}
	in.WriteString("LINE 7: " + long + secret + long + "\n" + "  ^\n")
	want.WriteString("LINE 7: <s text hidden>\n")
	in.WriteString("metis: hide end\n" + long + secret + "\n")
	want.WriteString(long + secret + "\n")
	for _, chunk := range []int{1000, 4096, 9000} {
		var out strings.Builder
		w := h.Writer(&out)
		s := in.String()
		for len(s) > 0 {
			n := min(chunk, len(s))
			_, _ = w.Write([]byte(s[:n]))
			s = s[n:]
			// Nothing is held back much beyond MaxLine.
			if held := len(w.buf); held > MaxLine+len(secret)+1+chunk {
				t.Fatalf("chunk %d: %d bytes held back", chunk, held)
			}
		}
		w.Flush()
		if got, w := out.String(), want.String(); got != w {
			i := 0
			for i < min(len(got), len(w)) && got[i] == w[i] {
				i++
			}
			t.Errorf("chunk %d: output differs at %d: got %q want %q", chunk, i, got[i:min(i+60, len(got))], w[i:min(i+60, len(w))])
		}
	}
}

func TestWriterValues(t *testing.T) {
	h := hider(t, "sources.sql", "ATTACH 'admin';").WithValues("pw12", "Top$ecret", "twoo\r\nlines", "")
	in := "pw12 outside the markers, also inside xpw12x\n" +
		"getenv: Top$ecret\r\n" +
		"metis: hide begin sources.sql\n" +
		"user admin, password Top$ecret, administrator\n" +
		"LINE 2: PASSWORD 'Top$ecret'\n" +
		"         ^\n" +
		"metis: hide end\n" +
		"first twoo then lines\n" +
		"no newline Top$ecr"
	want := "<hidden> outside the markers, also inside x<hidden>x\n" +
		"getenv: <hidden>\r\n" +
		"user <hidden>, password <hidden>, administrator\n" +
		"LINE 2: <sources.sql text hidden>\n" +
		"first <hidden> then <hidden>\n" +
		"no newline Top$ecr"
	for _, chunk := range []int{1, 3, 1000} {
		if got := feed(h, in, chunk); got != want {
			t.Errorf("chunk %d:\n got %q\nwant %q", chunk, got, want)
		}
	}
	// No file at all: values only.
	if got := feed(New().WithValues("s3cr3t"), "a s3cr3t b\n", 2); got != "a <hidden> b\n" {
		t.Errorf("values only: got %q", got)
	}
	// Markers still work when a value is part of them.
	if got := feed(New().WithValues("hide"), "metis: hide begin x\nhide\nmetis: hide end\n", 5); got != "<hidden>\n" {
		t.Errorf("value in a marker: got %q", got)
	}
}

// Short and blank lines of a value are not hidden: they would cut every
// line apart.
func TestWriterShortValues(t *testing.T) {
	h := New().WithValues("x", "1\n \n\t\nlong-enough", "  ")
	in := "LINE 12: x y 1\nlong-enough\n"
	want := "LINE 12: x y 1\n<hidden>\n"
	if got := feed(h, in, 2); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	for v, want := range map[string]bool{"x": true, "abc": true, "abcd": false, "long\n1": true, "long\n \n": false, "long\r\n": false} {
		if got := ShortValue(v); got != want {
			t.Errorf("ShortValue(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestWriterKeep(t *testing.T) {
	h := New().WithValues("done").Keep("metis: sources done")
	in := "metis: sources done\nmetis: sources done!\nmetis: hide begin x\nmetis: sources done\nmetis: hide end\n"
	want := "metis: sources done\nmetis: sources <hidden>!\nmetis: sources <hidden>\n"
	if got := feed(h, in, 3); got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestWriterLongLineValue(t *testing.T) {
	secret := "TOPSECRET-VALUE"
	h := New().WithValues(secret)
	long := strings.Repeat("x ", MaxLine)
	var in, want strings.Builder
	for k := range 40 {
		pad := strings.Repeat(" ", k)
		in.WriteString(long + pad + secret + " " + long + "\n")
		want.WriteString(long + pad + Hidden + " " + long + "\n")
	}
	for _, chunk := range []int{1000, 4096, 9000} {
		if got := feed(h, in.String(), chunk); got != want.String() {
			t.Errorf("chunk %d: value not hidden in a long line", chunk)
		}
	}
}

func TestWrap(t *testing.T) {
	got := Wrap("sources.my env.sql", ".read 'x'\n")
	want := ".print metis: hide begin sources.my_env.sql\n" +
		".output stderr\n" +
		".print metis: hide begin sources.my_env.sql\n" +
		".output\n" +
		".read 'x'\n" +
		".output\n" +
		".print metis: hide end\n" +
		".output stderr\n" +
		".print metis: hide end\n" +
		".output\n"
	if got != want {
		t.Errorf("got %q\nwant %q", got, want)
	}
	// The label in the markers matches the one the Writer knows.
	h := hider(t, "sources.my env.sql", "SELECT 'TOPSECRET';")
	out := feed(h, ".x\nmetis: hide begin sources.my_env.sql\nE: TOPSECRET\n", 100)
	if out != ".x\nE: <hidden>\n" {
		t.Errorf("got %q", out)
	}
}

func TestTextHidesLiteralsAndValuesEverywhere(t *testing.T) {
	h := hider(t, "sources.sql",
		"ATTACH 'host=db password=PW_conn_4242' AS erp (TYPE postgres);\nSET VARIABLE u = 'admin';\n").
		WithValues("tok-SECRET-99")
	in := "-- connect again: 'host=db password=PW_conn_4242'\n" +
		"SELECT getenv('X') = 'tok-SECRET-99', 'admin', 'administrator';\n"
	want := "-- connect again: '<hidden>'\n" +
		"SELECT getenv('X') = '<hidden>', '<hidden>', 'administrator';\n"
	if got := h.Text(in); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}

func TestTextWithoutPatterns(t *testing.T) {
	in := "COPY (FROM t) TO 'data/raw/t.parquet';\n"
	if got := New().Text(in); got != in {
		t.Fatalf("got %q", got)
	}
}
