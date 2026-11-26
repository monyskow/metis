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

func TestWriterUnreadableFile(t *testing.T) {
	h := New(File{Label: "sources.sql", Path: filepath.Join(t.TempDir(), "missing.sql")})
	in := "metis: hide begin sources.sql\nLINE 1: secret\n       ^\n"
	if got := feed(h, in, 100); got != "LINE 1: <sources.sql text hidden>\n" {
		t.Errorf("got %q", got)
	}
}

func TestLiterals(t *testing.T) {
	sql := "-- don't trip on this\n" +
		"/* nor 'this one' */\n" +
		"ATTACH 'host=db password=it''s' AS a;\n" +
		"CREATE SECRET s (PASSWORD \"dq_secret\", USER 'abc', X '');\n" +
		"SELECT 'line one\nline two';\n"
	got := Literals(sql)
	want := []string{"host=db password=it''s", "host=db password=it's", "dq_secret", "line one", "line two"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q\nwant %q", got, want)
	}
}

func TestWrap(t *testing.T) {
	got := Wrap("sources.my env.sql", ".read 'x'\n")
	want := ".print metis: hide begin sources.my_env.sql\n" +
		".output stderr\n" +
		".print metis: hide begin sources.my_env.sql\n" +
		".output\n" +
		".read 'x'\n" +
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
