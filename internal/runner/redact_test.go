package runner

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestRunHidesSourcesTextInErrors(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"sources.sql": "ATTACH 'host=db password=TOPSECRET' AS db;\n" +
			"-- fake: stderr IO Error: Unable to connect at \"host=db password=TOPSECRET\"\n" +
			"-- fake: sqlerror 4     USER admin, PASSWORD hunter2,\n",
		"scripts/10_a.sql": "SELECT 1;\n",
	})
	var out strings.Builder
	rep := mustRun(t, ws, Options{Out: &out})
	if rep.Status != StatusFailed {
		t.Fatalf("status %s, want failed", rep.Status)
	}
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	report := readFile(t, rep.Path())
	for name, s := range map[string]string{"stdout": out.String(), "log": log, "report": report} {
		for _, secret := range []string{"TOPSECRET", "hunter2", "^^^", "metis: hide"} {
			if strings.Contains(s, secret) {
				t.Errorf("%s shows %q:\n%s", name, secret, s)
			}
		}
	}
	for _, want := range []string{
		"[10_a] Parser Error: syntax error",
		"[10_a] LINE 4: <sources.sql text hidden>\n",
		`[10_a] IO Error: Unable to connect at "<hidden>"`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
}

// TestRunHidesSecretValues gives the engine a secret in its environment, as
// cmd/metis does through engine.Engine.Env, and a script prints it.
func TestRunHidesSecretValues(t *testing.T) {
	t.Parallel()
	const value = "s3cr3t-Válue"
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: getenv ERP_PASS\n-- fake: sqlerror 3 PASSWORD '" + value + "'\n",
	})
	var out strings.Builder
	eng := fakeEngine{env: []string{"ERP_PASS=" + value}}
	rep, err := Run(t.Context(), eng, ws, Options{Out: &out, Hide: []string{value}})
	if err != nil {
		t.Fatal(err)
	}
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	report := readFile(t, rep.Path())
	for name, s := range map[string]string{"stdout": out.String(), "log": log, "report": report} {
		if strings.Contains(s, value) || strings.Contains(s, "s3cr3t") {
			t.Errorf("%s shows the value:\n%s", name, s)
		}
	}
	// The variable reached the engine (stdout and stderr both pass the
	// Writer), and its value is hidden even in a script's own error.
	if strings.Count(log, "[10_a] ERP_PASS=<hidden>\n") != 2 {
		t.Errorf("log lacks ERP_PASS=<hidden> twice:\n%s", log)
	}
	if !strings.Contains(log, "[10_a] LINE 3: PASSWORD '<hidden>'") {
		t.Errorf("log lacks the hidden value in the script error:\n%s", log)
	}
}

func TestRunKeepsScriptTextInErrors(t *testing.T) {
	t.Parallel()
	ws := testWS(t, map[string]string{
		"scripts/10_a.sql": "-- fake: sqlerror 2 SELECT 'host=db password=TOPSECRET' x\n",
	})
	rep := mustRun(t, ws, Options{})
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	// Only sources.sql is hidden; a script's own text is shown as before.
	if !strings.Contains(log, "[10_a] LINE 2: SELECT 'host=db password=TOPSECRET' x") || !strings.Contains(log, "^^^") {
		t.Errorf("script error should be shown in full:\n%s", log)
	}
	if strings.Contains(log, "metis: hide") {
		t.Errorf("markers in the log:\n%s", log)
	}
}

func TestRunReadsSourcesLiteralsPerScript(t *testing.T) {
	t.Parallel()
	// Stage 10 replaces sources.sql; the stage 20 engine reads the new one,
	// so its literals must be hidden too.
	ws := testWS(t, map[string]string{
		"sources.sql": "SELECT 1;\n",
		"next.sql": "ATTACH 'host=db password=NEWSECRET' AS db;\n" +
			"-- fake: stderr IO Error: Unable to connect at \"host=db password=NEWSECRET\"\n" +
			"-- fake: fail 1\n",
		"scripts/10_a.sql": "-- fake: copy next.sql sources.sql\n",
		"scripts/20_b.sql": "SELECT 2;\n",
	})
	rep := mustRun(t, ws, Options{})
	if rep.Status != StatusFailed {
		t.Fatalf("status %s, want failed", rep.Status)
	}
	log := readFile(t, filepath.Join(ws.Root, rep.Log))
	if strings.Contains(log, "NEWSECRET") || !strings.Contains(log, `[20_b] IO Error: Unable to connect at "<hidden>"`) {
		t.Errorf("literal of the changed sources.sql not hidden:\n%s", log)
	}
}
