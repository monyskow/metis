package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/monyskow/metis/internal/secret"
	"github.com/monyskow/metis/internal/workspace"
	"golang.org/x/term"
)

const secretUsage = `Usage:
  metis secret set NAME [-w dir]   store a value (asked twice on a terminal, else read from stdin)
  metis secret list [-w dir]       list the stored names and whether they can be used
  metis secret rm NAME [-w dir]    remove a value

Values are kept in secrets.json in the workspace, encrypted for the current
user on Windows (DPAPI) and macOS (a key in the login Keychain), without
encryption in a file only you can read elsewhere. metis run and metis serve
give them to DuckDB as environment variables, for getenv() in sources.sql.
A variable of the same name in the environment wins.
`

// secretIn is where secret set reads the value; tests replace it.
var secretIn = os.Stdin

// isTerminal and readPassword read secretIn as a terminal; tests replace
// them.
var (
	isTerminal   = func(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }
	readPassword = func(f *os.File) ([]byte, error) { return term.ReadPassword(int(f.Fd())) }
)

func cmdSecret(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, secretUsage)
		return exitUsage
	}
	sub, args := args[0], args[1:]
	switch sub {
	case "set", "rm", "list":
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, secretUsage)
		return exitOK
	default:
		fmt.Fprintf(stderr, "metis: unknown secret command %q\n\n%s", sub, secretUsage)
		return exitUsage
	}
	fs := flag.NewFlagSet("secret "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("w", ".", "workspace `dir`")
	fs.Usage = func() {
		fmt.Fprint(stderr, secretUsage)
		fs.PrintDefaults()
	}
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		return parseExit(err)
	}
	want := 1
	if sub == "list" {
		want = 0
	}
	if len(pos) != want {
		fs.Usage()
		return exitUsage
	}
	ws, err := workspace.Open(*dir)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return workspaceExit(err)
	}
	switch sub {
	case "set":
		return secretSet(ws.Root, pos[0], stdout, stderr)
	case "rm":
		return secretRm(ws.Root, pos[0], stdout, stderr)
	}
	return secretList(ws.Root, stdout, stderr)
}

func secretSet(root, name string, stdout, stderr io.Writer) int {
	if err := secret.ValidName(name); err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}
	st, err := secret.Load(root)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return secretsExit(err)
	}
	value, err := readSecret(name, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitUsage
	}
	if err := secret.ValidValue(value); err != nil {
		fmt.Fprintf(stderr, "metis: secret %s: %v, nothing stored\n", name, err)
		return exitUsage
	}
	// The value is fine: an error now comes from the system's store, for
	// example a locked Keychain.
	dropped, err := st.Set(name, value)
	if err != nil {
		fmt.Fprintf(stderr, "metis: secret %s: %v\n", name, err)
		return exitFailed
	}
	if err := st.Save(); err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	if len(dropped) > 0 {
		fmt.Fprintf(stderr, "metis: warning: %s came from another system and its values cannot be decrypted here; removed %s, set them again\n",
			secret.FileName, strings.Join(dropped, ", "))
	}
	fmt.Fprintf(stdout, "stored %s in %s, %s\n", name, secret.FileName, secret.Describe())
	if secret.InEnv(os.Environ(), name) {
		fmt.Fprintf(stderr, "metis: warning: %s is also set in the environment, which wins over %s\n", name, secret.FileName)
	}
	return exitOK
}

// readSecret reads the value of name: twice without echo on a terminal,
// otherwise all of stdin without one trailing line break.
func readSecret(name string, stderr io.Writer) (string, error) {
	if isTerminal(secretIn) {
		fmt.Fprintf(stderr, "value for %s: ", name)
		a, err := readPassword(secretIn)
		fmt.Fprintln(stderr)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(stderr, "again: ")
		b, err := readPassword(secretIn)
		fmt.Fprintln(stderr)
		if err != nil {
			return "", err
		}
		if !bytes.Equal(a, b) {
			return "", errors.New("the two values differ, nothing stored")
		}
		return string(a), nil
	}
	b, err := io.ReadAll(io.LimitReader(secretIn, secret.MaxValue+3))
	if err != nil {
		return "", fmt.Errorf("read the value from stdin: %w", err)
	}
	s := string(b)
	if t, ok := strings.CutSuffix(s, "\r\n"); ok {
		s = t
	} else {
		s = strings.TrimSuffix(s, "\n")
	}
	return s, nil
}

func secretRm(root, name string, stdout, stderr io.Writer) int {
	st, err := secret.Load(root)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return secretsExit(err)
	}
	if !st.Remove(name) {
		fmt.Fprintf(stderr, "metis: no secret %s in %s\n", name, secret.FileName)
		return exitUsage
	}
	if err := st.Save(); err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return exitFailed
	}
	fmt.Fprintf(stdout, "removed %s\n", name)
	return exitOK
}

func secretList(root string, stdout, stderr io.Writer) int {
	st, err := secret.Load(root)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return secretsExit(err)
	}
	if st.Len() == 0 {
		fmt.Fprintf(stdout, "no secrets in %s\n", secret.Path(root))
		return exitOK
	}
	for _, s := range secretStatus(st) {
		fmt.Fprintf(stdout, "%-24s %s\n", s.name, s.status)
	}
	return exitOK
}

// nameStatus says whether a stored name can be used.
type nameStatus struct {
	name, status string
	ok           bool
}

// secretStatus checks every stored name: ok, set in the environment (which
// wins), or cannot be decrypted. Values are never part of it.
func secretStatus(st *secret.Store) []nameStatus {
	_, probs := st.Decrypt(nil)
	failed := map[string]string{}
	for _, p := range probs {
		failed[p.Name] = p.Reason
	}
	env := os.Environ()
	var out []nameStatus
	for _, n := range st.Names() {
		reason, bad := failed[n]
		switch {
		case secret.InEnv(env, n) && bad:
			out = append(out, nameStatus{n, "environment (the stored value cannot be decrypted and is not used)", true})
		case secret.InEnv(env, n):
			out = append(out, nameStatus{n, "environment (the variable wins over the stored value)", true})
		case bad:
			out = append(out, nameStatus{n, "CANNOT DECRYPT: " + reason, false})
		default:
			out = append(out, nameStatus{n, "ok", true})
		}
	}
	return out
}

// engineSecrets decrypts the workspace's secrets for the engine: env holds
// the NAME=value entries the environment does not set already, hide every
// value the engine may print (also those of the environment, for the
// stored names). A file that cannot be read or a value that cannot be
// decrypted is printed on stderr, and code is the exit code.
func engineSecrets(root string, stderr io.Writer) (env, hide []string, code int) {
	st, err := secret.Load(root)
	if err != nil {
		fmt.Fprintf(stderr, "metis: %v\n", err)
		return nil, nil, secretsExit(err)
	}
	if st.Len() == 0 {
		return nil, nil, exitOK
	}
	base := os.Environ()
	vals, probs := st.Decrypt(func(n string) bool { return secret.InEnv(base, n) })
	if len(probs) > 0 {
		for _, p := range probs {
			fmt.Fprintf(stderr, "metis: %v\n", p)
		}
		return nil, nil, exitUsage
	}
	for _, v := range vals {
		hide = append(hide, v)
	}
	for _, n := range st.Names() {
		if v := os.Getenv(n); v != "" && secret.InEnv(base, n) {
			hide = append(hide, v)
		}
	}
	return secret.Environ(base, vals), hide, exitOK
}

// secretsExit maps an error from secret.Load to an exit code: a file that
// cannot be read is a failure, one that makes no sense a problem of the
// workspace's files, like a bad argument.
func secretsExit(err error) int {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return exitFailed
	}
	return exitUsage
}
